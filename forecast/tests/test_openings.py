import numpy as np
import pytest

from trafficforecast import openings, registry


def test_extra_rate_follows_seats_and_time():
    known, rates = openings.simulate(300, seed=1)
    model = openings.fit(known, rates)
    one = openings.extra_rate(model, 1000, openings.MINUTES)
    assert one.max(axis=0) == pytest.approx(1000 * model["per_seat"])
    assert abs(openings.MINUTES[one[:, 1].argmax()]) <= 2  # the rush is at the opening
    np.testing.assert_allclose(openings.extra_rate(model, 2000, openings.MINUTES), 2 * one)
    assert openings.extra_rate(model, 1000, np.array([-60, 500])).max() == 0


def test_rule_is_stored_as_simulated(tmp_path):
    metadata = openings.train(tmp_path)
    assert metadata["gate_failures"] == []
    assert metadata["version"].endswith("-simulated")
    assert "simulated" in metadata["data"]
    model, _ = registry.load(tmp_path, registry.current(tmp_path))
    assert set(model) == {"per_seat", "shape"}


@pytest.mark.parametrize(
    ("rule", "below", "failures"),
    [(0.2, 0.9, 0), (0.5, 0.9, 1), (0.2, 0.7, 1), (0.2, 1.0, 1), (float("nan"), 0.9, 1)],
)
def test_gate(rule, below, failures):
    scores = {
        "fixed_peak": {"pinball": 0.4, "below_p90": 0.9},
        "per_seat": {"pinball": rule, "below_p90": below},
    }
    assert len(openings.gate(scores)) == failures
