"""Evaluate, train, store and, if it is good enough, promote a model for every site."""

import argparse
import datetime as dt
import hashlib
import sys
from pathlib import Path

import pandas as pd

from . import openings, registry
from .evaluate import evaluate, gate
from .features import read_series
from .fit import fit
from .sites import SITES

OPENINGS = "openings"
GATE_FAILED = 3  # Not 1, so that callers can tell a rejected model from a crash.


def train(series, site, root):
    """Returns the metadata of the new version, promoted or not."""
    metrics = evaluate(series, site)
    data = f"{series.index[0]} ".encode() + series.to_numpy(dtype="<f8").tobytes()
    data_hash = hashlib.sha256(data).hexdigest()
    created = dt.datetime.now(dt.UTC)
    metadata = {
        "version": f"{created:%Y%m%dT%H%M%SZ}-{data_hash[:8]}",
        "created": created.isoformat(timespec="seconds"),
        "data_sha256": data_hash,
        "data_start": series.index[0].isoformat(),
        "data_end": series.index[-1].isoformat(),
        "metrics": metrics,
        "gate_failures": gate(metrics),
    }
    # The months above measured the recipe; the stored model uses all the data.
    registry.save(root, fit(series, site.timezone), metadata)
    if not metadata["gate_failures"]:
        registry.promote(root, metadata["version"])
    return metadata


def report(name, metadata):
    metrics = metadata["metrics"]
    print(f"\n{name}, tested on {metrics['months'][0]} to {metrics['months'][-1]}")
    print(f"  {'':18}{'pinball':>9}{'MAPE':>8}{'coverage':>10}")
    for forecast, s in metrics["overall"].items():
        print(f"  {forecast:18}{s['pinball']:>9.4f}{s['mape']:>8.1%}{s['coverage']:>10.1%}")
    c = metrics["capacity"]
    print(
        f"  replica hours saved {c['replica_hours_saved']:.0%}, overloaded "
        f"{c['hours_overloaded']} of {c['hours']} hours (fixed fleet: {c['hours_overloaded_fixed']})"
    )
    report_state(metadata)


def report_openings(metadata):
    print(f"\nSale openings, {metadata['data']}\n  {'':18}{'pinball':>9}{'below p90':>11}")
    for forecast, s in metadata["metrics"].items():
        print(f"  {forecast:18}{s['pinball']:>9.4f}{s['below_p90']:>11.1%}")
    report_state(metadata)


def report_state(metadata):
    for reason in metadata["gate_failures"]:
        print(f"  REJECTED: {reason}")
    state = "stored, not promoted" if metadata["gate_failures"] else "promoted"
    print(f"  {metadata['version']}: {state}", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data", type=Path, default=Path("data"))
    parser.add_argument("--models", type=Path, default=Path("models"))
    parser.add_argument("--site", choices=[*SITES, OPENINGS], help="only this one")
    parser.add_argument("--until", type=pd.Timestamp, help="ignore data from this time on")
    parser.add_argument("--promote", metavar="VERSION", help="switch --site to a stored version")
    args = parser.parse_args()
    if args.promote is not None:
        if not args.site:
            parser.error("--promote needs --site")
        registry.promote(args.models / args.site, args.promote)
        print(f"{args.site}: now {args.promote}")
        return
    rejected = False
    for name in [args.site] if args.site else [*SITES, OPENINGS]:
        if name == OPENINGS:
            metadata = openings.train(args.models / name)
            report_openings(metadata)
            rejected |= bool(metadata["gate_failures"])
            continue
        series = read_series(args.data / f"{name}.csv")
        if args.until:
            series = series[series.index < args.until]
        metadata = train(series, SITES[name], args.models / name)
        report(name, metadata)
        rejected |= bool(metadata["gate_failures"])
    if rejected:
        sys.exit(GATE_FAILED)


if __name__ == "__main__":
    main()
