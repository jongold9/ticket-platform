"""Train the quantile models. The only module that needs scikit-learn."""

import numpy as np
import pandas as pd
from sklearn.ensemble import HistGradientBoostingRegressor

from . import trees
from .features import HISTORY_HOURS, anchor_for, baselines, features, rows_for, target_hours, truth
from .scores import QUANTILES

# A prime step: over time every horizon meets every hour of the day, without 24 nearly equal
# rows for each target hour.
ORIGIN_STEP = 7
CALIBRATION = pd.Timedelta(days=28)


def fit(series, timezone):
    """Train on everything in `series`. The last weeks are kept back to calibrate the range."""
    rows = rows_for(series.index[HISTORY_HOURS::ORIGIN_STEP])
    y = truth(series, rows) - anchor_for(baselines(series, rows))
    known = np.isfinite(y)
    rows, y = rows[known].reset_index(drop=True), y[known]
    held_back = np.asarray(target_hours(rows) > series.index[-1] - CALIBRATION)
    if held_back.all() or not held_back.any():
        raise ValueError(f"not enough history: {len(series)} hours")
    x = features(series, rows, timezone)
    models = {
        str(q): trees.export(
            HistGradientBoostingRegressor(
                loss="quantile",
                quantile=q,
                learning_rate=0.05,
                max_iter=200,
                max_leaf_nodes=15,
                min_samples_leaf=300,
                early_stopping=False,
                random_state=0,
            ).fit(x[~held_back].to_numpy(), y[~held_back])
        )
        for q in QUANTILES
    }
    # Quantile trees are too sure of themselves on new data. Move the edges outwards until they
    # hold on the weeks the trees have not seen, and never inwards.
    raw = np.column_stack([trees.predict(models[str(q)], x[held_back]) for q in QUANTILES])
    below = np.quantile(y[held_back] - raw[:, 0], QUANTILES[0])
    above = np.quantile(y[held_back] - raw[:, 2], QUANTILES[2])
    return models | {"offsets": np.array([min(below, 0.0), 0.0, max(above, 0.0)])}
