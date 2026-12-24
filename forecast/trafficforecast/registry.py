"""Versioned models on disk, separately for each site and for sale openings.

models/<name>/<version>/  model.npz, metadata.json
models/<name>/current     name of the promoted version
"""

import hashlib
import io
import json
import platform
from importlib.metadata import version as installed
from pathlib import Path

import numpy as np

LIBRARIES = ("scikit-learn", "numpy", "pandas")


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def save(root, model, metadata):
    """`model` is a dict of arrays, or of dicts of arrays."""
    flat = {}
    for key, value in model.items():
        if isinstance(value, dict):
            flat |= {f"{key}/{name}": array for name, array in value.items()}
        else:
            flat[key] = value
    folder = Path(root) / metadata["version"]
    folder.mkdir(parents=True)
    np.savez_compressed(folder / "model.npz", **flat)
    metadata = metadata | {
        "libraries": {"python": platform.python_version()}
        | {name: installed(name) for name in LIBRARIES},
        "model_sha256": sha256((folder / "model.npz").read_bytes()),
    }
    (folder / "metadata.json").write_text(json.dumps(metadata, indent=2, allow_nan=False) + "\n")


def load(root, version):
    """Returns (model, metadata) if the version is complete, undamaged and good enough to serve."""
    if version in ("", "..") or Path(version).name != version:
        raise ValueError(f"{version!r} is not the name of a directory in {root}")
    folder = Path(root) / version
    metadata = json.loads((folder / "metadata.json").read_text())
    if metadata["gate_failures"]:
        raise ValueError(f"{version} did not pass the quality gate: {metadata['gate_failures']}")
    data = (folder / "model.npz").read_bytes()
    if sha256(data) != metadata["model_sha256"]:
        raise ValueError(f"{folder}: model.npz does not match the checksum in metadata.json")
    model = {}
    # Without pickle a file can hold only numbers and text, never code.
    with np.load(io.BytesIO(data), allow_pickle=False) as arrays:
        for key in arrays.files:
            group, _, name = key.partition("/")
            if name:
                model.setdefault(group, {})[name] = arrays[key]
            else:
                model[key] = arrays[key]
    return model, metadata


def promote(root, version):
    load(root, version)
    temporary = Path(root) / "current.tmp"
    temporary.write_text(version + "\n")
    temporary.replace(Path(root) / "current")  # Atomic: a reader sees the old or the new version.


def current(root):
    return (Path(root) / "current").read_text().strip()
