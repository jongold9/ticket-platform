"""The scheduled job: fetch new traffic, forecast the next 24 hours, expose Prometheus metrics.

The job walks through the stored snapshot. With --live it asks the API for new data.
"""

import argparse
import datetime as dt
import logging
import math
import signal
import threading
from pathlib import Path

import numpy as np
import pandas as pd
from prometheus_client import CollectorRegistry, Counter, Gauge, start_http_server

from . import collect, registry
from .capacity import replicas
from .features import baselines, read_series, rows_for, target_hours, truth
from .model import forecast
from .scores import QUANTILES, mape
from .sites import SITES

HOUR = pd.Timedelta(hours=1)
WEEK = 24 * 7
MARGIN = 0.2  # How far past the edge of the range an hour counts as unusual.
log = logging.getLogger("exporter")


class Metrics:
    def __init__(self):
        self.registry = CollectorRegistry()

        def gauge(name, text, *labels):
            return Gauge(name, text, ["site", *labels], registry=self.registry)

        self.views = gauge("traffic_views", "Page views in the last known hour")
        self.forecast = gauge(
            "traffic_forecast_views", "Forecast for that hour, made a day earlier", "quantile"
        )
        self.peak = gauge(
            "traffic_forecast_peak_views", "Highest hour of the next 24 hours", "quantile"
        )
        self.replicas = gauge(
            "traffic_recommended_replicas", "Replicas for the p90 of this hour and the next"
        )
        self.unusual = gauge(
            "traffic_unusual_hours",
            f"Consecutive hours more than {MARGIN:.0%} outside the forecast range",
            "direction",
        )
        self.error = gauge(
            "traffic_forecast_error_ratio_7d",
            "Mean absolute percentage error of day-ahead forecasts over 7 days",
            "forecast",
        )
        self.model = gauge("traffic_model_info", "Model in use", "version")
        self.model_age = gauge("traffic_model_age_seconds", "Time since the last training hour")
        self.data_age = gauge("traffic_data_age_seconds", "Time since the last known hour ended")
        self.failures = Counter(
            "traffic_job_failures_total", "Failed runs", ["site"], registry=self.registry
        )


def trailing(flags):
    """How many True values the sequence ends with."""
    flags = np.asarray(flags)
    return len(flags) if flags.all() else int(flags[::-1].argmin())


class SiteJob:
    """State of one site. `clock` gives the current time, which a replay simulates."""

    def __init__(self, name, models, metrics, clock):
        self.name, self.root, self.metrics, self.clock = name, models / name, metrics, clock
        self.site = SITES[name]
        self.version = self.model = self.trained_until = self.last = self.next_day = None
        metrics.failures.labels(name)  # so that the series starts at 0
        # Computed on every scrape, so they keep growing when the job itself hangs.
        metrics.model_age.labels(name).set_function(lambda: self._age(self.trained_until))
        metrics.data_age.labels(name).set_function(lambda: self._age(self.last))

    def _age(self, hour):
        return math.nan if hour is None else (self.clock() - hour - HOUR).total_seconds()

    def reload(self):
        """Follow models/<site>/current, so that a promotion or rollback needs no restart."""
        version = registry.current(self.root)
        if version == self.version:
            return
        model, metadata = registry.load(self.root, version)
        if self.version:
            self.metrics.model.remove(self.name, self.version)
        self.metrics.model.labels(self.name, version).set(1)
        self.version, self.model = version, model
        self.trained_until = pd.Timestamp(metadata["data_end"])
        log.info("%s: using model %s", self.name, version)

    def refresh(self, series):
        last = series.last_valid_index()
        if last is None:
            raise ValueError("no data")
        self.last = last
        self._next_day(series, last)
        self._past_week(series, last)

    def _next_day(self, series, last):
        rows = rows_for([last])
        views = np.exp(forecast(self.model, series, rows, self.site.timezone))
        if not np.isfinite(views).any():
            raise ValueError("too many gaps to forecast")
        self.next_day = pd.DataFrame(views, index=target_hours(rows), columns=QUANTILES)
        for q, peak in zip(QUANTILES, np.nanmax(views, axis=0), strict=True):
            self.metrics.peak.labels(self.name, q).set(peak)
        # Data arrives hours late, so "now" is already part of the way into the forecast.
        now = pd.Timestamp(self.clock()).floor("h")
        soon = views[target_hours(rows).isin([now, now + HOUR]), 2]
        # Without a forecast for now, provision for the busiest hour instead of guessing low.
        needed = np.nanmax(soon if np.isfinite(soon).any() else views[:, 2])
        self.metrics.replicas.labels(self.name).set(replicas(needed, self.site.replica_capacity))

    def _past_week(self, series, last):
        """Compare the past week with the forecasts made 24 hours before each hour."""
        rows = pd.DataFrame({"origin": pd.date_range(end=last, periods=WEEK, freq="h") - 24 * HOUR})
        rows["horizon"] = 24
        # Hours the model was trained on would make it look better than it is.
        rows = rows[target_hours(rows) > self.trained_until].reset_index(drop=True)
        metrics, name = self.metrics, self.name
        metrics.views.labels(name).set(series[last])
        if not len(rows):
            return
        y = truth(series, rows)
        predicted = forecast(self.model, series, rows, self.site.timezone)
        for q, value in zip(QUANTILES, np.exp(predicted[-1]), strict=True):
            metrics.forecast.labels(name, q).set(value)
        above = y > predicted[:, 2] + np.log(1 + MARGIN)
        below = y < predicted[:, 0] + np.log(1 - MARGIN)
        metrics.unusual.labels(name, "above").set(trailing(above))
        metrics.unusual.labels(name, "below").set(trailing(below))
        errors = baselines(series, rows).assign(model=predicted[:, 1])
        usable = np.isfinite(y) & np.isfinite(errors).all(axis=1).to_numpy()
        # Less than a full week would compare noise.
        full = len(rows) == WEEK and usable.any()
        for column in errors:
            value = mape(y[usable], errors[column].to_numpy()[usable]) if full else math.nan
            metrics.error.labels(name, column).set(value)


def run_once(job, get_series):
    """One site's failure must not stop the others, and old values stay visible with their age.

    Returns whether it worked.
    """
    try:
        job.reload()
        job.refresh(get_series())
        return True
    except Exception:
        log.exception("%s: run failed", job.name)
        job.metrics.failures.labels(job.name).inc()
        return False


def live(args, metrics, stop):
    client = collect.Client()
    clock = lambda: pd.Timestamp(collect.utc_now())
    jobs = [SiteJob(name, args.models, metrics, clock) for name in SITES]

    def fetch(path):
        since = collect.utc_now() - dt.timedelta(days=60)
        collect.update(client, path, since, collect.utc_now())
        return read_series(path)

    while not stop.is_set():
        for job in jobs:
            path = args.data / f"{job.name}.csv"
            run_once(job, lambda path=path: fetch(path))
        stop.wait(args.interval)


def replay(args, metrics, stop):
    """One stored hour every --interval seconds, starting a week after the training data ends."""
    data = {name: read_series(args.data / f"{name}.csv") for name in SITES}
    now = {}
    jobs = [SiteJob(name, args.models, metrics, lambda n=name: now[n]) for name in SITES]
    for job in jobs:
        job.reload()
        now[job.name] = job.trained_until + 8 * 24 * HOUR
    while not stop.is_set():
        for job in jobs:
            series = data[job.name]
            run_once(job, lambda s=series, n=job.name: s[s.index < now[n]])
            now[job.name] = min(now[job.name] + HOUR, series.index[-1] + HOUR)
        stop.wait(args.interval)


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--data", type=Path, default=Path("data"))
    parser.add_argument("--models", type=Path, default=Path("models"))
    parser.add_argument("--port", type=int, default=8000)
    parser.add_argument("--interval", type=float, default=900, help="seconds between runs")
    parser.add_argument("--live", action="store_true", help="ask the API; needs USER_AGENT")
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    stop = threading.Event()
    for name in (signal.SIGTERM, signal.SIGINT):
        signal.signal(name, lambda *_: stop.set())
    metrics = Metrics()
    start_http_server(args.port, registry=metrics.registry)
    (live if args.live else replay)(args, metrics, stop)


if __name__ == "__main__":
    main()
