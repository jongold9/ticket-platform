import numpy as np
import pandas as pd
import pytest
from conftest import SITE, invented_traffic

from trafficforecast import evaluate, model, scores
from trafficforecast.capacity import replicas
from trafficforecast.features import baselines, features, read_series, rows_for, target_hours


def test_features_and_baselines_ignore_everything_after_the_origin(series):
    """Rewriting the future must not change a single input."""
    origin = pd.Timestamp("2025-06-15T13:00")
    rows = rows_for([origin])
    changed = series.copy()
    changed[changed.index > origin] *= 7
    for function in (
        lambda s: features(s, rows, SITE.timezone),
        lambda s: baselines(s, rows),
    ):
        pd.testing.assert_frame_equal(function(series), function(changed))


def test_training_ends_before_the_tested_month(series, monkeypatch):
    seen = []
    real = evaluate.fit
    monkeypatch.setattr(evaluate, "fit", lambda s, tz: seen.append(s.index[-1]) or real(s, tz))
    month = pd.Timestamp("2025-10-01")
    rows, y, forecasts = evaluate.forecast_month(series, month, SITE.timezone)
    assert seen == [month - pd.Timedelta(hours=1)]
    assert rows.origin.min() == month - pd.Timedelta(hours=1)
    assert target_hours(rows).min() == month
    assert set(rows.horizon) == set(range(1, 25))
    assert {len(f) for f in forecasts.values()} == {len(y)}


def test_baselines_match_hand_calculation():
    hours = pd.date_range("2025-01-01", periods=24 * 15, freq="h")
    series = pd.Series(100.0, index=hours)
    series.iloc[-24:] = 200.0  # the last day doubled
    simple = np.exp(baselines(series, rows_for([hours[-1]])))
    assert simple.yesterday.to_numpy() == pytest.approx(200)
    assert simple.last_week.to_numpy() == pytest.approx(100)
    assert simple.last_week_scaled.to_numpy() == pytest.approx(200)


def test_hour_of_day_follows_local_time(series):
    rows = rows_for([pd.Timestamp("2025-03-29T23:00")])  # clocks change on March 30
    hours = features(series, rows, "Europe/Berlin").hour
    assert hours.tolist()[:4] == [1, 3, 4, 5]


def test_gap_in_the_history_still_gives_a_forecast(series):
    fitted = evaluate.fit(series[:"2025-10-31"], SITE.timezone)
    origin = pd.Timestamp("2025-11-10T05:00")
    broken = series.copy()
    broken[origin - pd.Timedelta(hours=160) : origin - pd.Timedelta(hours=150)] = np.nan
    forecast = model.forecast(fitted, broken, rows_for([origin]), SITE.timezone)
    assert np.isfinite(forecast).all()
    assert (np.diff(forecast, axis=1) >= 0).all()


def test_file_with_gap_and_zero(tmp_path):
    path = tmp_path / "x.csv"
    path.write_text("hour,views\n2025-01-01T00:00,5\n2025-01-01T01:00,0\n2025-01-01T03:00,7\n")
    series = read_series(path)
    assert len(series) == 4
    assert series.isna().tolist() == [False, True, True, False]


def test_scores_match_hand_calculation():
    predicted = np.array([[-1.0, 0.0, 1.0], [-1.0, 0.0, 1.0]])
    result = scores.score(np.array([0.5, 2.0]), predicted)
    # Row 1: 0.1*1.5, 0.5*0.5, 0.1*0.5. Row 2: 0.1*3, 0.5*2, 0.9*1.
    assert result["pinball"] == pytest.approx((0.15 + 0.25 + 0.05 + 0.3 + 1.0 + 0.9) / 6, abs=1e-5)
    assert result["coverage"] == 0.5
    assert result["mape"] == pytest.approx((1 - np.exp(-0.5) + 1 - np.exp(-2)) / 2, abs=1e-4)


def test_replica_formula():
    assert replicas([0, 700, 701, 7000], 100).tolist() == [2, 10, 11, 100]


def metrics(model=0.05, coverage=0.8, yesterday=0.06, last_week=0.07):
    return {
        "overall": {
            "model": {"pinball": model, "coverage": coverage},
            "yesterday": {"pinball": yesterday},
            "last_week": {"pinball": last_week},
        }
    }


@pytest.mark.parametrize(
    ("scores", "failures"),
    [
        (metrics(), 0),
        (metrics(model=0.058), 1),  # better, but by less than 5%
        (metrics(last_week=0.04), 1),  # must beat the best simple forecast, not just one
        (metrics(coverage=0.5), 1),
        (metrics(coverage=0.99), 1),
        (metrics(coverage=float("nan")), 1),
        (metrics(model=float("nan")), 1),
        (metrics(yesterday=float("nan")), 1),
    ],
)
def test_gate(scores, failures):
    assert len(evaluate.gate(scores)) == failures


def test_gate_rejects_a_model_when_nothing_can_be_learned():
    """Last week repeats exactly, apart from noise that nobody can forecast."""
    rng = np.random.default_rng(1)
    noise = invented_traffic(noise=0)
    noise *= np.exp(rng.normal(0, 0.001, len(noise)))
    noise[noise.index >= "2025-11-01"] *= np.exp(
        rng.normal(0, 0.3, (noise.index >= "2025-11-01").sum())
    )
    result = evaluate.evaluate(noise[noise.index < "2025-12-01"], SITE, months=1)
    assert evaluate.gate(result)
