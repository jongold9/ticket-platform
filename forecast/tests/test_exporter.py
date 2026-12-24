import shutil

import numpy as np
import pandas as pd
import pytest

from trafficforecast import exporter, registry

NAME = "de.wikipedia.org"
HOUR = pd.Timedelta(hours=1)


class Setup:
    def __init__(self, models, series):
        self.models, self.series = models, series
        self.now = pd.Timestamp("2025-12-12T10:00")
        self.metrics = exporter.Metrics()
        self.job = exporter.SiteJob(NAME, models, self.metrics, lambda: self.now)

    def run(self, series=None, delay=0):
        """`delay`: how many hours late the data is."""
        series = self.series if series is None else series
        known = series[series.index < self.now - delay * HOUR]
        exporter.run_once(self.job, lambda: known)

    def value(self, name, **labels):
        return self.metrics.registry.get_sample_value(name, {"site": NAME, **labels})


@pytest.fixture
def setup(trained, series, tmp_path):
    shutil.copytree(trained[0], tmp_path / NAME)
    return Setup(tmp_path, series)


def test_normal_run(setup, trained):
    setup.run()
    assert setup.value("traffic_job_failures_total") == 0
    assert setup.value("traffic_views") == setup.series["2025-12-12T09:00"]
    low, mid, high = (
        setup.value("traffic_forecast_views", quantile=q) for q in ("0.1", "0.5", "0.9")
    )
    assert 0 < low <= mid <= high
    assert setup.value("traffic_model_info", version=trained[1]["version"]) == 1
    assert setup.value("traffic_model_age_seconds") == (11 * 24 + 10) * 3600
    assert setup.value("traffic_data_age_seconds") == 0
    assert 0 < setup.value("traffic_forecast_error_ratio_7d", forecast="model") < 0.5
    assert setup.value("traffic_recommended_replicas") >= 2


def test_replicas_follow_the_clock_not_the_late_data(setup, monkeypatch):
    """With data 5 hours late, "this hour and the next" are the forecast's hours 6 and 7."""
    ramp = np.log(np.outer(np.arange(1, 25) * 105_000, [0.5, 0.8, 1.0]))
    real = exporter.forecast
    monkeypatch.setattr(
        exporter,
        "forecast",
        lambda m, s, rows, tz: ramp if len(rows) == 24 else real(m, s, rows, tz),
    )
    setup.run(delay=5)
    assert setup.value("traffic_recommended_replicas") in (7, 8)  # rounding of 7.0
    setup.now += 30 * HOUR  # no forecast covers now: use the busiest hour
    setup.run(delay=35)
    assert setup.value("traffic_recommended_replicas") in (24, 25)


@pytest.mark.parametrize(("factor", "direction"), [(5, "above"), (0.1, "below")])
def test_unusual_hours_are_counted(setup, factor, direction):
    broken = setup.series.copy()
    broken[setup.now - 3 * HOUR : setup.now] *= factor
    setup.run(broken)
    other = {"above": "below", "below": "above"}[direction]
    assert setup.value("traffic_unusual_hours", direction=direction) == 3
    assert setup.value("traffic_unusual_hours", direction=other) == 0


def test_training_hours_are_not_scored(setup):
    setup.now = pd.Timestamp("2025-12-04T00:00")
    setup.run()
    assert np.isnan(setup.value("traffic_forecast_error_ratio_7d", forecast="model"))
    assert setup.value("traffic_forecast_views", quantile="0.5") > 0


def test_failed_run_is_counted_and_ages_keep_growing(setup):
    setup.run()
    before = setup.value("traffic_views")

    def broken():
        raise OSError("API is down")

    setup.now += 5 * HOUR
    assert exporter.run_once(setup.job, broken) is False
    assert setup.value("traffic_job_failures_total") == 1
    assert setup.value("traffic_views") == before
    assert setup.value("traffic_data_age_seconds") == 5 * 3600


def test_rollback_needs_no_restart(setup, trained):
    setup.run()
    old, root = trained[1]["version"], setup.models / NAME
    shutil.copytree(root / old, root / "other")
    registry.promote(root, "other")
    setup.run()
    assert setup.value("traffic_model_info", version="other") == 1
    assert setup.value("traffic_model_info", version=old) is None
    registry.promote(root, old)
    setup.run()
    assert setup.value("traffic_model_info", version=old) == 1
    # A broken pointer keeps the working model and shows up as a failure.
    (root / "current").write_text("missing\n")
    setup.run()
    assert setup.value("traffic_model_info", version=old) == 1
    assert setup.value("traffic_job_failures_total") == 1


def test_trailing():
    assert exporter.trailing([True, False, True, True]) == 2
    assert exporter.trailing([True, True]) == 2
    assert exporter.trailing([True, False]) == 0
