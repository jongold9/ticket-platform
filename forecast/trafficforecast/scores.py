"""How good a forecast is. All values are logs."""

import numpy as np

QUANTILES = (0.1, 0.5, 0.9)


def pinball(y, predicted, quantiles=QUANTILES):
    """Average loss over all quantiles; lower is better."""
    error = np.asarray(y)[:, None] - predicted
    q = np.array(quantiles)
    return float(np.maximum(q * error, (q - 1) * error).mean())


def mape(y, predicted):
    """Mean absolute percentage error."""
    return float(np.abs(np.expm1(predicted - y)).mean())


def score(y, predicted):
    inside = (y >= predicted[:, 0]) & (y <= predicted[:, 2])
    return {
        "pinball": round(pinball(y, predicted), 5),
        "mape": round(mape(y, predicted[:, 1]), 4),
        "coverage": round(float(inside.mean()), 4),
    }
