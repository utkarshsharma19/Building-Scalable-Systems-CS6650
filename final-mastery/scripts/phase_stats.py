#!/usr/bin/env python3
"""Summarize 'timing' log lines from the server (TIMING_LOG=1).
Usage on an instance: journalctl -u albumstore --since -3min -o cat | python3 phase_stats.py"""
import collections, re, sys

d = collections.defaultdict(list)
for line in sys.stdin:
    if "timing" in line:
        for k, v in re.findall(r"(\w+)=(\d+)ms", line):
            d[k].append(int(v))
print("phase    n     p50   p95   max (ms)")
for k, v in d.items():
    v.sort()
    n = len(v)
    print(f"{k:8s} {n:<5d} {v[n // 2]:<5d} {v[int(n * .95)]:<5d} {v[-1]}")
