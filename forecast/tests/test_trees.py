import numpy as np
import pytest
from sklearn.ensemble import HistGradientBoostingRegressor

from trafficforecast import trees


@pytest.mark.parametrize("quantile", [0.1, 0.5, 0.9])
def test_arrays_give_the_same_forecast_as_scikit_learn(quantile):
    rng = np.random.default_rng(0)
    x = rng.normal(size=(4000, 4))
    x[rng.random(x.shape) < 0.1] = np.nan
    y = np.nan_to_num(x[:, 0]) * 2 + np.isnan(x[:, 1]) + rng.normal(size=4000)
    model = HistGradientBoostingRegressor(loss="quantile", quantile=quantile, max_iter=40)
    model.fit(x[:3000], y[:3000])
    np.testing.assert_allclose(trees.predict(trees.export(model), x), model.predict(x), rtol=1e-12)
