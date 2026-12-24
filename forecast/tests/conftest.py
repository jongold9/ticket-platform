import numpy as np
import pandas as pd
import pytest

from trafficforecast import train
from trafficforecast.sites import Site

SITE = Site("Europe/Berlin", 1000)


def invented_traffic(days=330, noise=0.03, seed=0):
    """Daily and weekly rhythm plus a level that wanders; a model can learn how it wanders."""
    rng = np.random.default_rng(seed)
    hours = pd.date_range("2025-02-01", periods=24 * days, freq="h", name="hour")
    level = np.zeros(len(hours))
    for i in range(1, len(hours)):
        level[i] = 0.97 * level[i - 1] + rng.normal(0, noise)
    rhythm = 0.5 * np.sin(2 * np.pi * hours.hour / 24) - 0.2 * (hours.day_of_week >= 5)
    return pd.Series(np.exp(9 + rhythm + level).round(), index=hours, name="views")


@pytest.fixture(scope="session")
def series():
    return invented_traffic()


@pytest.fixture(scope="session")
def trained(series, tmp_path_factory):
    root = tmp_path_factory.mktemp("models") / "de.wikipedia.org"
    return root, train.train(series[series.index < "2025-12-01"], SITE, root)
