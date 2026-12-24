"""Forecast with quantile models that correct the best simple guess."""

import numpy as np

from . import trees
from .features import anchor_for, baselines, features
from .scores import QUANTILES


def forecast(model, series, rows, timezone):
    """Log views, rows x quantiles. Sorted, because separate quantile models can cross."""
    x = features(series, rows, timezone)
    correction = np.column_stack([trees.predict(model[str(q)], x) for q in QUANTILES])
    correction = np.sort(correction + model["offsets"], axis=1)
    return correction + anchor_for(baselines(series, rows))[:, None]
