#!/usr/bin/env python3
"""Print the packages one CI shard of the integration tests runs.

Every package `go list -tags=integration ./...` names lands in exactly one
shard, so a new package is tested without anyone listing it here. The weights
below only balance the shards: they are seconds each package took in CI, and a
package missing from them counts as DEFAULT_WEIGHT. Refresh them from a CI log
(`ok <package> <seconds>`) when one shard starts finishing well after the rest.

    scripts/integration_shard.py --shards 4 --index 0
"""

import argparse
import subprocess
import sys

MODULE = "github.com/spj/sindri/"
DEFAULT_WEIGHT = 5.0

# Seconds in CI, measured 2026-12-06 with -race and coverage.
WEIGHTS = {
    "internal/resolve": 139,
    "cmd/sindri": 129,
    "internal/proto/npm": 125,
    "internal/ui": 100,
    "internal/proto/huggingface": 84,
    "internal/testsupport": 80,
    "internal/registry": 75,
    "internal/api": 67,
    "internal/scan": 62,
    "internal/storage": 57,
    "internal/proto/oci": 57,
    "internal/proto/pypi": 53,
    "internal/reconcile": 51,
    "internal/db": 44,
    "internal/gc": 37,
    "internal/remote": 20,
    "internal/notify": 18,
    "internal/cas": 16,
    "internal/worker": 13,
    "internal/queue": 12,
}


def shard(packages, shards):
    """Longest first, each into the lightest shard: deterministic and close to even."""
    def weight(pkg):
        return WEIGHTS.get(pkg.removeprefix(MODULE), DEFAULT_WEIGHT)

    bins = [[0.0, []] for _ in range(shards)]
    for pkg in sorted(packages, key=lambda p: (-weight(p), p)):
        lightest = min(range(shards), key=lambda i: (bins[i][0], i))
        bins[lightest][0] += weight(pkg)
        bins[lightest][1].append(pkg)
    return bins


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--shards", type=int, required=True)
    parser.add_argument("--index", type=int, required=True)
    args = parser.parse_args()
    if not 0 <= args.index < args.shards:
        parser.error(f"--index must be in [0, {args.shards})")

    listed = subprocess.run(
        ["go", "list", "-tags=integration", "./..."],
        check=True, capture_output=True, text=True,
    ).stdout.split()
    bins = shard(listed, args.shards)

    # Every package exactly once, or a shard would silently drop tests.
    assigned = [pkg for _, pkgs in bins for pkg in pkgs]
    if sorted(assigned) != sorted(listed):
        print("sharding lost or duplicated a package", file=sys.stderr)
        return 1

    for i, (total, pkgs) in enumerate(bins):
        print(f"shard {i}: {len(pkgs)} packages, ~{total:.0f}s", file=sys.stderr)
    print(" ".join(sorted(bins[args.index][1])))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
