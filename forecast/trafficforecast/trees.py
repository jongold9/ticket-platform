"""Gradient boosted trees as plain arrays.

Training needs scikit-learn, serving does not: the service image stays small, and a model file
holds only numbers, so loading one cannot run code.
"""

import numpy as np

FIELDS = {
    "feature": "feature_idx",
    "threshold": "num_threshold",
    "missing_left": "missing_go_to_left",
    "left": "left",
    "right": "right",
    "leaf": "is_leaf",
    "value": "value",
}


def export(regressor):
    """Arrays of all nodes of a fitted HistGradientBoostingRegressor without categories."""
    trees = [stage[0].nodes for stage in regressor._predictors]
    starts = np.cumsum([0, *(len(tree) for tree in trees[:-1])])
    arrays = {ours: np.concatenate([t[theirs] for t in trees]) for ours, theirs in FIELDS.items()}
    for side in ("left", "right"):  # from positions in one tree to positions in the whole array
        arrays[side] = np.concatenate(
            [tree[side].astype(np.int64) + start for tree, start in zip(trees, starts, strict=True)]
        )
    return arrays | {"roots": starts, "base": np.asarray(regressor._baseline_prediction).ravel()}


def predict(arrays, x):
    x = np.asarray(x, dtype=float)
    rows = np.arange(len(x))[:, None]
    node = np.repeat(arrays["roots"][None, :], len(x), axis=0)
    leaf = arrays["leaf"].astype(bool)
    while not leaf[node].all():
        values = x[rows, arrays["feature"][node]]
        go_left = np.where(
            np.isnan(values), arrays["missing_left"][node] == 1, values <= arrays["threshold"][node]
        )
        following = np.where(go_left, arrays["left"][node], arrays["right"][node])
        node = np.where(leaf[node], node, following)
    return arrays["base"][0] + arrays["value"][node].sum(axis=1)
