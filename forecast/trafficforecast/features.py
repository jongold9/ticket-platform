"""Features for a forecast of the 24 hours after an origin, the last hour with known traffic.

A row is one (origin, horizon) pair. Training, evaluation and the exporter all call `features`,
so they cannot drift apart.
"""

from pathlib import Path

import numpy as np
import pandas as pd

HORIZONS = np.arange(1, 25)
HISTORY_HOURS = 24 * 28  # what the oldest feature needs


def read_series(path):
    """Hourly views with a gap as NaN, so that positions are always one hour apart."""
    views = pd.read_csv(path, parse_dates=["hour"], index_col="hour").views.astype(float)
    if views.index.has_duplicates:
        raise ValueError(f"{Path(path).name}: duplicate hours")
    # Zero views on a site this size is a fault in the data, and has no logarithm.
    return views.where(views > 0).asfreq("h")


def rows_for(origins):
    """All (origin, horizon) pairs, in order."""
    return pd.DataFrame(
        {
            "origin": np.repeat(pd.DatetimeIndex(origins), len(HORIZONS)),
            "horizon": np.tile(HORIZONS, len(origins)),
        }
    )


def target_hours(rows):
    return pd.DatetimeIndex(rows.origin + pd.to_timedelta(rows.horizon, unit="h"))


def baselines(series, rows):
    """Forecasts of log views that need no model. Missing history gives NaN."""
    log = np.log(series)
    target = target_hours(rows)

    def lag(hours):
        return log.reindex(target - pd.Timedelta(hours=hours)).to_numpy()

    def level(hours_before):
        """Mean of the 24 hours that end `hours_before` the origin."""
        mean = log.rolling(24, min_periods=18).mean()
        return mean.reindex(rows.origin - pd.Timedelta(hours=hours_before)).to_numpy()

    return pd.DataFrame(
        {
            "yesterday": lag(24),
            "last_week": lag(168),
            # The shape of last week, moved to the level of the last 24 hours.
            "last_week_scaled": lag(168) + level(0) - level(168),
        }
    )


def anchor_for(simple):
    """What the model corrects. A gap last week falls back to yesterday."""
    return simple.last_week_scaled.fillna(simple.yesterday).to_numpy()


def features(series, rows, timezone):
    """Only uses hours up to each row's origin. Values are relative to the scaled last week."""
    log = np.log(series)
    target = target_hours(rows)
    local = target.tz_localize("UTC").tz_convert(timezone)
    simple = baselines(series, rows)
    anchor = anchor_for(simple)
    change = log - log.shift(168)  # against the same hour a week earlier

    def at_origin(values):
        return values.reindex(rows.origin).to_numpy()

    def lag(hours):
        return log.reindex(target - pd.Timedelta(hours=hours)).to_numpy()

    weeks = pd.DataFrame({hours: lag(hours) for hours in (168, 336, 504, 672)})
    day_change = at_origin(change.rolling(24, min_periods=18).mean())
    return pd.DataFrame(
        {
            "horizon": rows.horizon.to_numpy(dtype=float),
            "hour": local.hour.astype(float),
            "weekday": local.day_of_week.astype(float),
            "yesterday": simple.yesterday - anchor,
            "last_week": simple.last_week - anchor,
            "two_weeks": lag(336) - anchor,
            "four_weeks": weeks.mean(axis=1) - anchor,
            "change_1h": at_origin(change) - day_change,
            "change_3h": at_origin(change.rolling(3, min_periods=2).mean()) - day_change,
            "change_same_hour": lag(24) - lag(192) - day_change,
        }
    )


def truth(series, rows):
    return np.log(series).reindex(target_hours(rows)).to_numpy()
