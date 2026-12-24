import json
import shutil

import numpy as np
import pytest
from conftest import SITE

from trafficforecast import fit, model, registry
from trafficforecast.features import rows_for


@pytest.fixture
def models(trained, tmp_path):
    """A private copy, so that a test may damage it."""
    root, metadata = trained
    shutil.copytree(root, tmp_path / "models")
    return tmp_path / "models", metadata["version"]


def edit_metadata(folder, **changes):
    path = folder / "metadata.json"
    path.write_text(json.dumps(json.loads(path.read_text()) | changes))


def test_model_is_promoted_and_survives_storage(trained, series):
    root, metadata = trained
    assert metadata["gate_failures"] == []
    assert registry.current(root) == metadata["version"]
    assert metadata["data_end"] == "2025-11-30T23:00:00"
    loaded, _ = registry.load(root, metadata["version"])
    rows = rows_for([series.index[-1]])
    fresh = fit.fit(series[series.index < "2025-12-01"], SITE.timezone)
    np.testing.assert_allclose(
        model.forecast(loaded, series, rows, SITE.timezone),
        model.forecast(fresh, series, rows, SITE.timezone),
    )


def test_rejected_or_damaged_version_cannot_be_promoted(models):
    root, version = models
    shutil.copytree(root / version, root / "rejected")
    edit_metadata(root / "rejected", gate_failures=["too weak"])
    shutil.copytree(root / version, root / "damaged")
    with (root / "damaged" / "model.npz").open("ab") as file:
        file.write(b"x")
    for name, reason in [("rejected", "quality gate"), ("damaged", "checksum")]:
        with pytest.raises(ValueError, match=reason):
            registry.promote(root, name)
    for name in ("", "..", "../models/" + version):
        with pytest.raises(ValueError, match="not the name"):
            registry.promote(root, name)
    assert registry.current(root) == version


class Payload:
    """Unpickling this would create a file."""

    def __init__(self, path):
        self.path = path

    def __reduce__(self):
        return (open, (str(self.path), "w"))


def test_file_with_code_is_refused_even_with_a_valid_checksum(models, tmp_path):
    root, version = models
    path, trap = root / version / "model.npz", tmp_path / "trap"
    np.savez(path, offsets=np.array([Payload(trap)], dtype=object))
    edit_metadata(root / version, model_sha256=registry.sha256(path.read_bytes()))
    with pytest.raises(ValueError, match="pickle"):
        registry.load(root, version)
    assert not trap.exists()
