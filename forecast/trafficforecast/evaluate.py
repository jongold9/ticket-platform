"""Walk-forward evaluation against simple forecasts, and the promotion gate."""

import math

import numpy as np
import pandas as pd

from .capacity import replicas
from .features import baselines, rows_for, target_hours, truth
from .fit import fit
from .model import forecast
from .scores import QUANTILES, score

MONTHS = 6
MIN_IMPROVEMENT = 0.05
COVERAGE_RANGE = (0.70, 0.90)  # for a range that promises 0.80
HOUR = pd.Timedelta(hours=1)


def with_range(past, past_truth, future):
    """Give a simple forecast a range from its own past errors, so the comparison is fair."""
    errors = (past_truth - past)[np.isfinite(past_truth - past)]
    low, high = np.quantile(errors, [QUANTILES[0], QUANTILES[2]])
    return np.column_stack([future + low, future, future + high])


def forecast_month(series, month, timezone):
    """Train on the hours before `month`, forecast from every hour in it.

    Returns (rows, truth, {name: log forecast}); all forecasts cover the same rows.
    """
    past = series[series.index < month]
    end = month + pd.offsets.MonthBegin(1)
    # The first forecast is made when the last hour before the month is known.
    origins = pd.date_range(month - HOUR, end - HOUR, freq="h", inclusive="left")
    rows = rows_for(origins)
    simple, y = baselines(series, rows), truth(series, rows)
    usable = np.isfinite(y) & np.isfinite(simple).all(axis=1).to_numpy()
    rows, simple, y = rows[usable].reset_index(drop=True), simple[usable], y[usable]
    if not len(rows):
        raise ValueError(f"no complete data in {month:%Y-%m}")

    past_rows = rows_for(past.index[::25])
    past_simple, past_truth = baselines(past, past_rows), truth(past, past_rows)
    forecasts = {"model": forecast(fit(past, timezone), series, rows, timezone)}
    for name in simple:
        forecasts[name] = with_range(
            past_simple[name].to_numpy(), past_truth, simple[name].to_numpy()
        )
    return rows, y, forecasts


def capacity(series, rows, y, predicted, replica_capacity):
    """Replica hours and overload when scaling by p90 a day ahead, against a fixed fleet."""
    target = target_hours(rows)
    views = np.exp(y)
    scaled = replicas(np.exp(predicted[:, 2]), replica_capacity)
    # The fixed fleet fits the highest hour of the 28 days before the forecast was made.
    peak = series.rolling(24 * 28, min_periods=1).max().reindex(target - 24 * HOUR).to_numpy()
    fixed = replicas(peak, replica_capacity)
    return {
        "replica_hours_saved": round(float(1 - scaled.sum() / fixed.sum()), 4),
        "hours_overloaded": int((views > scaled * replica_capacity).sum()),
        "hours_overloaded_fixed": int((views > fixed * replica_capacity).sum()),
        "hours": len(rows),
    }


def evaluate(series, site, months=MONTHS):
    """Test on the last full calendar months, retraining before each one."""
    last = (series.index[-1] + HOUR).to_period("M").to_timestamp()
    starts = [last - pd.DateOffset(months=k) for k in range(months, 0, -1)]
    results = [forecast_month(series, month, site.timezone) for month in starts]
    rows = pd.concat([r for r, _, _ in results], ignore_index=True)
    y = np.concatenate([t for _, t, _ in results])
    names = results[0][2]
    forecasts = {n: np.concatenate([f[n] for _, _, f in results]) for n in names}
    # One forecast per hour, the one made a day ahead: what the alerts and the scaling see.
    day_ahead = (rows.horizon == 24).to_numpy()
    return {
        "months": [f"{month:%Y-%m}" for month in starts],
        "forecasts": len(rows),
        "overall": {n: score(y, f) for n, f in forecasts.items()},
        "day_ahead": {n: score(y[day_ahead], f[day_ahead]) for n, f in forecasts.items()},
        "by_month": {
            f"{month:%Y-%m}": {n: score(t, f) for n, f in part.items()}
            for month, (_, t, part) in zip(starts, results, strict=True)
        },
        "capacity": capacity(
            series,
            rows[day_ahead],
            y[day_ahead],
            forecasts["model"][day_ahead],
            site.replica_capacity,
        ),
    }


def gate(metrics):
    """Reasons not to promote the model; empty when it is good enough."""
    scores = metrics["overall"]
    model = scores["model"]
    losses = {name: s["pinball"] for name, s in scores.items() if name != "model"}
    if not all(math.isfinite(loss) for loss in (model["pinball"], *losses.values())):
        return ["a pinball loss is not a number"]
    reasons = []
    name = min(losses, key=losses.get)
    if not model["pinball"] <= losses[name] * (1 - MIN_IMPROVEMENT):
        reasons.append(
            f"pinball loss {model['pinball']} is not {MIN_IMPROVEMENT:.0%} better than "
            f"'{name}' ({losses[name]})"
        )
    low, high = COVERAGE_RANGE
    if not low <= model["coverage"] <= high:  # also catches NaN
        reasons.append(f"range coverage {model['coverage']} is outside {low}-{high}")
    return reasons
