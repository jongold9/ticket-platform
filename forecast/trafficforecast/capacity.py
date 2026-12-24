"""From forecast traffic to a replica count."""

import numpy as np

TARGET_UTILISATION = 0.7  # The rest is for peaks within the hour and for a lost replica.
MIN_REPLICAS = 2


def replicas(views_per_hour, replica_capacity):
    """max(MIN_REPLICAS, ceil(views / (capacity * utilisation)))"""
    needed = np.ceil(np.asarray(views_per_hour) / (replica_capacity * TARGET_UTILISATION))
    return np.maximum(needed, MIN_REPLICAS)
