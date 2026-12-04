#!/usr/bin/env python3
"""Merge Go coverage profiles and enforce aggregate coverage thresholds."""

import argparse
import sys
from collections import defaultdict


def merge_profiles(paths):
    blocks = {}
    for path in paths:
        with open(path, "r", encoding="utf-8") as source:
            for raw in source:
                line = raw.strip()
                if not line or line.startswith("mode:"):
                    continue
                location, statements, count = line.rsplit(" ", 2)
                candidate = (int(statements), int(count))
                current = blocks.get(location)
                if current is None or candidate[1] > current[1]:
                    blocks[location] = candidate
    return blocks


def package_name(location):
    filename = location.rsplit(":", 1)[0]
    return filename.rsplit("/", 1)[0]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("profiles", nargs="+")
    parser.add_argument("--aggregate", type=float, default=64.0)
    parser.add_argument("--exclude", action="append", default=[], help="package prefix to exclude, repeatable")
    parser.add_argument("--output")
    args = parser.parse_args()

    blocks = merge_profiles(args.profiles)
    package_totals = defaultdict(int)
    package_covered = defaultdict(int)
    total = 0
    covered = 0

    for location, (statements, count) in blocks.items():
        package = package_name(location)
        if any(package == prefix or package.startswith(prefix + "/") for prefix in args.exclude):
            continue
        total += statements
        package_totals[package] += statements
        if count > 0:
            covered += statements
            package_covered[package] += statements

    percent = (covered * 100.0 / total) if total else 0.0
    print(f"aggregate coverage: {percent:.1f}% ({covered}/{total} statements)")

    if args.output:
        with open(args.output, "w", encoding="utf-8") as output:
            output.write("mode: set\n")
            for location, (statements, count) in sorted(blocks.items(), key=lambda item: item[0]):
                package = package_name(location)
                if any(package == prefix or package.startswith(prefix + "/") for prefix in args.exclude):
                    continue
                output.write(f"{location} {statements} {count}\n")

    package_rows = []
    for package in sorted(package_totals):
        package_percent = package_covered[package] * 100.0 / package_totals[package]
        package_rows.append((package, package_percent))
    for package, package_percent in package_rows:
        print(f"{package_percent:5.1f}%  {package}")

    if percent + 1e-9 < args.aggregate:
        print(f"coverage gate failed: need {args.aggregate:.1f}%", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
