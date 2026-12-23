#!/usr/bin/env python3
"""Summarize stream-wire Go benchmark output without discarding its spread.

The XHTTP test logger writes to stdout as well as the Go testing harness, so a
benchmark's name and its metric can be separated by log lines.  Keep the name
and collect the raw samples; this is deliberately a small parser, not a
benchmark framework.
"""

import argparse
import json
import re
import statistics
from pathlib import Path


NAME = re.compile(r"(Benchmark[A-Za-z0-9_]+/[^\s]+?)(?:-\d+)?(?:\s|$)")
METRIC = re.compile(
    r"(\d+)\s+([0-9.]+) ns/op\s+([0-9.]+) MB/s"
    r"\s+(\d+) B/op\s+(\d+) allocs/op"
)


def read_samples(paths):
    samples = {}
    for path in paths:
        current = None
        for line in Path(path).read_text(encoding="utf-8", errors="replace").splitlines():
            named = NAME.search(line)
            if named:
                current = named.group(1)
            metric = METRIC.search(line)
            if metric:
                if current is None:
                    raise ValueError(f"{path}: metric without a benchmark name")
                samples.setdefault(current, []).append(tuple(map(float, metric.groups())))
    return samples


def summarize(samples):
    result = {}
    for name, rows in sorted(samples.items()):
        ns = [row[1] for row in rows]
        mb = [row[2] for row in rows]
        result[name] = {
            "ns": statistics.median(ns),
            "mb": statistics.median(mb),
            "bytes": int(statistics.median(row[3] for row in rows)),
            "allocs": int(statistics.median(row[4] for row in rows)),
            "samples": len(rows),
            "ns_min": min(ns),
            "ns_max": max(ns),
            "mb_min": min(mb),
            "mb_max": max(mb),
        }
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("logs", nargs="+")
    parser.add_argument("--json", help="write the summary to this path")
    args = parser.parse_args()
    result = summarize(read_samples(args.logs))
    if not result:
        raise SystemExit("no benchmark samples found")
    if args.json:
        Path(args.json).write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
    for name, row in result.items():
        print(
            f"{name:70s} n={row['samples']} "
            f"median={row['ns'] / 1e6:7.3f}ms {row['mb']:6.1f}MB/s "
            f"range={row['mb_min']:.1f}..{row['mb_max']:.1f} "
            f"bytes={row['bytes']} allocs={row['allocs']}"
        )


if __name__ == "__main__":
    main()
