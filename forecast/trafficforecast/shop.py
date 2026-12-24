"""Forecast the request rate of a ticket shop, for an autoscaler that acts before the peak.

    rate = ordinary traffic (learned from real page views, scaled to the shop)
         + every sale opening (rule fitted on SIMULATED openings, from the shop's /events)

The forecast is published only while it can be trusted. Otherwise the metrics are absent, never
guessed, and scaling falls back to the load that is really there.
"""

import argparse
import datetime as dt
import json
import logging
import os
import signal
import threading
import time
import urllib.request
from http.client import HTTPException
from pathlib import Path

import numpy as np
import pandas as pd
from prometheus_client import start_http_server
from prometheus_client.core import GaugeMetricFamily

from . import collect, openings, registry
from .exporter import HOUR, Metrics, SiteJob, run_once
from .features import read_series
from .sites import SITES

MAX_MODEL_AGE = pd.Timedelta(days=45)
MAX_RESPONSE = 5_000_000
RETRY_SECONDS = 60
log = logging.getLogger("shop")


def utc(text):
    """RFC 3339 -> UTC time without a zone, as used everywhere else here."""
    time_ = dt.datetime.fromisoformat(text)
    if time_.tzinfo is None:
        raise ValueError(f"no time zone in {text!r}")
    return pd.Timestamp(time_.astimezone(dt.UTC).replace(tzinfo=None))


def fetch_events(url):
    """{id: (sale start, seats)}. Without `seats`, the seats that are still free have to do."""
    with urllib.request.urlopen(url, timeout=5) as response:
        body = response.read(MAX_RESPONSE + 1)
    if len(body) > MAX_RESPONSE:
        raise ValueError(f"{url} returned more than {MAX_RESPONSE} bytes")
    events = {}
    for event in json.loads(body):
        seats = event["seats"] if "seats" in event else event["free_seats"]
        if type(seats) is not int or seats < 0:
            raise ValueError(f"unexpected number of seats: {seats!r}")
        events[event["id"]] = (utc(event["sale_starts_at"]), seats)
    return events


class ShopForecast:
    """Combines both parts. `now` is real time; `job` may run on a shifted clock in a replay."""

    def __init__(self, job, openings_root, scale, opening_scale, lead, max_age, replay=False):
        self.job, self.openings_root = job, openings_root
        self.scale, self.opening_scale = scale, opening_scale
        self.lead, self.max_age = lead, max_age
        self.events, self.events_at = {}, None
        self.opening_version = self.opening_model = None
        self.replay = replay
        self.result = None  # (time made, {quantile: requests per second})
        self.problem = "no forecast yet"

    def set_events(self, events, now):
        for key, (_, seats) in events.items():
            if key not in self.events and seats > openings.SEATS[1]:
                log.warning(
                    "event %s has %d seats, the opening rule was fitted on up to %d",
                    key,
                    seats,
                    openings.SEATS[1],
                )
        # A shop without the field `seats` reports free seats, which fall during the sale. The
        # size of the rush depends on the seats at the start, so remember the highest number.
        self.events = {
            key: (start, max(seats, self.events.get(key, (None, 0))[1]))
            for key, (start, seats) in events.items()
        }
        self.events_at = now

    def reload(self):
        version = registry.current(self.openings_root)
        if version != self.opening_version:
            self.opening_model, _ = registry.load(self.openings_root, version)
            self.opening_version = version

    def compute(self, now):
        """{quantile: highest rate from now until now + lead}. Raises when it cannot be trusted."""
        job = self.job
        # A replaced or rejected version must not live on in memory.
        if job.model is None or registry.current(job.root) != job.version:
            raise RuntimeError("no approved traffic model")
        self.reload()
        if self.events_at is None or now - self.events_at > self.max_age:
            raise RuntimeError("the list of events is too old")
        clock = job.clock()
        if clock - job.trained_until > MAX_MODEL_AGE:
            raise RuntimeError("the traffic model is stale")
        minutes = np.arange(0, self.lead + 1)
        hours = [(clock + pd.Timedelta(minutes=int(m))).floor("h") for m in minutes]
        if job.next_day is None or not set(hours) <= set(job.next_day.index):
            raise RuntimeError("traffic data is too old to cover the next minutes")
        views = job.next_day.loc[hours, list(openings.QUANTILES)].to_numpy()
        total = views / 3600 * self.scale
        for start, seats in self.events.values():
            passed = (now - start).total_seconds() / 60
            extra = openings.extra_rate(self.opening_model, seats, minutes + passed)
            total = total + extra * self.opening_scale
        # Adding the p90 of every part overstates the p90 of the sum. That errs on the safe side.
        highest = total.max(axis=0)
        if not np.isfinite(highest).all():
            raise RuntimeError("the forecast is not a number")
        return dict(zip(openings.QUANTILES, highest, strict=True))

    def update(self, now):
        try:
            self.result, problem = (now, self.compute(now)), None
        except Exception as error:  # noqa: BLE001 - whatever went wrong, do not publish
            self.result, problem = None, f"{type(error).__name__}: {error}"
        if problem != self.problem:
            log.warning("forecast withdrawn: %s", problem) if problem else log.info(
                "forecast ready"
            )
        self.problem = problem

    def collect(self):
        """Called by Prometheus for every scrape."""
        result = self.result
        now = pd.Timestamp(collect.utc_now())
        # If the loop hangs, its last result must not stay visible.
        ready = result is not None and now - result[0] <= self.max_age
        yield GaugeMetricFamily(
            "ticket_forecast_replay",
            "1 if ordinary traffic is the stored snapshot moved to today, 0 if it is live data",
            value=float(self.replay),
        )
        yield GaugeMetricFamily(
            "ticket_forecast_ready", "1 while the forecast is published", value=float(ready)
        )
        if not ready:
            return
        made, rates = result
        family = GaugeMetricFamily(
            "ticket_forecast_requests_per_second",
            "Highest expected request rate within the lead time",
            labels=["quantile"],
        )
        for quantile, rate in rates.items():
            family.add_metric([str(quantile)], rate)
        yield family
        yield GaugeMetricFamily(
            "ticket_forecast_generated_timestamp_seconds",
            "When the forecast was made",
            value=made.tz_localize("UTC").timestamp(),
        )


def run(shop, args, stop):
    path = args.data / f"{args.site}.csv"
    client = collect.Client() if args.live else None

    def series():
        if not args.live:
            stored = read_series(path)
            return stored[stored.index + HOUR <= shop.job.clock()]
        since = collect.utc_now() - dt.timedelta(days=60)
        collect.update(client, path, since, collect.utc_now())
        return read_series(path)

    next_traffic, clock = 0.0, shop.job.clock()
    while not stop.is_set():
        # A new model needs a new forecast at once; new traffic arrives only every hour.
        try:
            changed = registry.current(shop.job.root) != shop.job.version
        except OSError:
            changed = False
        # A replay jumps back by a week when its data ends: the forecast for the next day is then void.
        previous, clock = clock, shop.job.clock()
        if changed or clock < previous or time.monotonic() >= next_traffic:
            worked = run_once(shop.job, series)
            next_traffic = time.monotonic() + (args.traffic_interval if worked else RETRY_SECONDS)
        now = pd.Timestamp(collect.utc_now())
        try:
            shop.set_events(fetch_events(args.events_url), now)
        except (OSError, HTTPException, ValueError, KeyError, TypeError) as error:
            log.warning("cannot read events: %s", error)
        shop.update(now)
        stop.wait(args.interval)


def replay_clock(last):
    """Move stored data forward by whole weeks, so that hour and weekday still match.

    The shift is computed for every call: it grows by a week whenever the data would run out."""

    def clock():
        now = pd.Timestamp(collect.utc_now())
        weeks = int(np.ceil((now - last - HOUR) / pd.Timedelta(days=7))) + 1
        return now - pd.Timedelta(days=7) * max(weeks, 0)

    return clock


def main():
    env = os.environ.get
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--data", type=Path, default=Path("data"))
    parser.add_argument("--models", type=Path, default=Path("models"))
    parser.add_argument("--port", type=int, default=8000)
    parser.add_argument("--events-url", default=env("EVENTS_URL", "http://localhost:8080/events"))
    parser.add_argument("--site", choices=SITES, default=env("SITE", "uk.wikipedia.org"))
    parser.add_argument(
        "--scale",
        type=float,
        default=env("REQUESTS_PER_VIEW", "1"),
        help="shop requests for every page view of the site the model was trained on",
    )
    parser.add_argument(
        "--opening-scale",
        type=float,
        default=env("OPENING_SCALE", "1"),
        help="part of the simulated opening requests that reaches the shop",
    )
    parser.add_argument("--lead", type=int, default=env("LEAD_MINUTES", "10"), help="minutes")
    parser.add_argument("--interval", type=float, default=env("INTERVAL_SECONDS", "15"))
    parser.add_argument("--traffic-interval", type=float, default=900)
    parser.add_argument(
        "--max-age", type=float, default=env("MAX_AGE_SECONDS", "300"), help="seconds"
    )
    parser.add_argument("--live", action="store_true", help="ask the API; needs USER_AGENT")
    args = parser.parse_args()
    if not (args.scale > 0 and args.opening_scale > 0 and 0 < args.lead <= 180):
        parser.error("both scales must be above 0 and --lead from 1 to 180 minutes")
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    stop = threading.Event()
    for name in (signal.SIGTERM, signal.SIGINT):
        signal.signal(name, lambda *_: stop.set())
    clock = lambda: pd.Timestamp(collect.utc_now())
    if not args.live:
        # The snapshot never gets too old this way, so its age must not look like fresh data.
        last = read_series(args.data / f"{args.site}.csv").index[-1]
        clock = replay_clock(last)
        log.warning("REPLAY: ordinary traffic is stored data up to %s, moved to today", last)
    metrics = Metrics()
    shop = ShopForecast(
        SiteJob(args.site, args.models, metrics, clock),
        args.models / "openings",
        args.scale,
        args.opening_scale,
        args.lead,
        pd.Timedelta(seconds=args.max_age),
        replay=not args.live,
    )
    metrics.registry.register(shop)
    start_http_server(args.port, registry=metrics.registry)
    run(shop, args, stop)


if __name__ == "__main__":
    main()
