"""SIMULATED sale openings: the extra visitors around the start of a ticket sale.

No open data on ticket sale openings was found, so `simulate` invents them. Everything learned
here describes the simulator, not real buyers, and is never mixed with the results on real traffic.

The forecast is a rule: seats x (requests per second per seat, a quantile of past openings) x (the
average shape over time). `study` compares it with a fixed peak and with a regression.
"""

import datetime as dt

import numpy as np
import pandas as pd

from . import registry
from .scores import pinball

QUANTILES = (0.5, 0.9)
MINUTES = np.arange(-15, 61)  # relative to the start of the sale
# How often the real peak has to stay below the forecast p90.
COVERAGE_RANGE = (0.82, 0.96)

# Assumptions of the simulator. It has no CDN and no waiting room: every request counts.
SEATS = (200, 20_000)
VISITORS_PER_SEAT = 2.0  # typical; how popular an artist is stays unknown to the forecast
POPULARITY_SPREAD = 0.8  # standard deviation of the log
REQUESTS_PER_VISITOR = 6
EARLY_SHARE = 0.35  # come before the opening and reload the page
EARLY_MINUTES, LATE_MINUTES = 3.0, 6.0  # how fast visits build up and fade away


def simulate(count, seed, seat_effect=-0.2, price_effect=-0.3, evening_effect=0.2):
    """Invented openings in order of time: (known facts, extra requests per second by minute).

    The effects are exponents on visitors per seat. With all three at 0, visitors are
    proportional to seats and there is nothing for a regression to find.
    """
    rng = np.random.default_rng(seed)
    hour = rng.choice([10, 12, 18, 20], count)
    known = pd.DataFrame(
        {
            "seats": np.exp(rng.uniform(*np.log(SEATS), count)).round(),
            "price_cents": np.exp(rng.normal(np.log(3000), 0.7, count)).round(),
            "evening": (hour >= 17).astype(float),
        }
    )
    visitors = (
        known.seats
        * VISITORS_PER_SEAT
        * (known.seats / 2000) ** seat_effect
        * (known.price_cents / 3000) ** price_effect
        * np.exp(evening_effect * (known.evening - 0.5) + rng.normal(0, POPULARITY_SPREAD, count))
    )
    early = np.where(MINUTES < 0, np.exp(MINUTES / EARLY_MINUTES), 0.0)
    late = np.where(MINUTES >= 0, np.exp(-MINUTES / LATE_MINUTES), 0.0)
    shape = EARLY_SHARE * early / early.sum() + (1 - EARLY_SHARE) * late / late.sum()
    expected = np.outer(visitors * REQUESTS_PER_VISITOR, shape)
    uneven = np.exp(rng.normal(0, 0.15, expected.shape))
    return known, rng.poisson(expected * uneven) / 60


def fit(known, rates):
    """The rule that is served."""
    peak = rates.max(axis=1)
    shape = (rates / peak[:, None]).mean(axis=0)
    return {
        "per_seat": np.quantile(peak / known.seats.to_numpy(), QUANTILES),
        # The minute of the peak varies, so the average never reaches 1. Scale it up to that.
        "shape": shape / shape.max(),
    }


def extra_rate(model, seats, minutes):
    """Extra requests per second, minutes x quantiles, for one opening."""
    share = np.interp(minutes, MINUTES, model["shape"], left=0.0, right=0.0)
    return share[:, None] * seats * model["per_seat"]


def compare(known, rates, test_known, test_rates):
    """Score forecasts of the highest rate on openings that were not used for fitting."""
    from sklearn.linear_model import QuantileRegressor  # not needed by the service

    def inputs(facts):
        return np.column_stack(
            [np.log(facts.seats / 2000), np.log(facts.price_cents / 3000), facts.evening]
        )

    peak, y = rates.max(axis=1), np.log(test_rates.max(axis=1))
    seats, test_seats = known.seats.to_numpy(), test_known.seats.to_numpy()
    lines = [
        QuantileRegressor(quantile=q, alpha=0).fit(inputs(known), np.log(peak / seats))
        for q in QUANTILES
    ]
    ones = np.ones((len(y), 1))
    forecasts = {
        "fixed_peak": np.log(np.quantile(peak, QUANTILES)) * ones,
        "per_seat": np.log(test_seats[:, None] * fit(known, rates)["per_seat"]),
        "regression": np.log(test_seats)[:, None]
        + np.column_stack([line.predict(inputs(test_known)) for line in lines]),
    }
    return {
        name: {
            "pinball": round(pinball(y, f, QUANTILES), 4),
            "below_p90": round(float((y <= f[:, 1]).mean()), 3),
        }
        for name, f in forecasts.items()
    }


def gate(scores):
    """Reasons not to serve the rule; empty when it is good enough."""
    reasons = []
    rule = scores["per_seat"]
    if not rule["pinball"] < scores["fixed_peak"]["pinball"]:
        reasons.append("the seat rule is not better than a fixed peak")
    low, high = COVERAGE_RANGE
    if not low <= rule["below_p90"] <= high:
        reasons.append(f"{rule['below_p90']} of the peaks were below p90, outside {low}-{high}")
    return reasons


def train(root, seed=0, count=200):
    """Fit on simulated openings, test on as many later ones, store and maybe promote."""
    known, rates = simulate(2 * count, seed)
    scores = compare(known[:count], rates[:count], known[count:], rates[count:])
    created = dt.datetime.now(dt.UTC)
    metadata = {
        "version": f"{created:%Y%m%dT%H%M%SZ}-simulated",
        "created": created.isoformat(timespec="seconds"),
        "data": f"simulated, seed {seed}, {count} openings",
        "metrics": scores,
        "gate_failures": gate(scores),
    }
    registry.save(root, fit(known[:count], rates[:count]), metadata)
    if not metadata["gate_failures"]:
        registry.promote(root, metadata["version"])
    return metadata


def study(repeats=20, tested=1000):
    """How many past openings does a regression need to beat the rule?"""
    worlds = {
        "visitors also depend on price and time": {},
        "visitors depend on seats only": {
            "seat_effect": 0,
            "price_effect": 0,
            "evening_effect": 0,
        },
    }
    print("SIMULATED openings, average pinball loss of the highest rate (log scale)")
    for world, effects in worlds.items():
        print(
            f"\n{world}\n{'past openings':>14}{'fixed peak':>12}{'per seat':>10}{'regression':>12}"
        )
        for count in (20, 50, 200, 1000):
            runs = []
            for seed in range(repeats):
                known, rates = simulate(count + tested, seed, **effects)
                runs.append(compare(known[:count], rates[:count], known[count:], rates[count:]))
            mean = [np.mean([run[name]["pinball"] for run in runs]) for name in runs[0]]
            print(f"{count:>14}{mean[0]:>12.3f}{mean[1]:>10.3f}{mean[2]:>12.3f}")


if __name__ == "__main__":
    study()
