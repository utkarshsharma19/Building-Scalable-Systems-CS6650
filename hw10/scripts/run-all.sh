#!/usr/bin/env bash
# Runs the full load-test matrix: 3 Leader-Follower configs + Leaderless, each at 4 write ratios.
# Defaults: the local Docker clusters. Override LF / LL (node lists, Leader first), OUT (results dir)
# and LOADTEST (binary path) to run elsewhere, e.g. inside AWS (scripts/aws-loadtest-entry.sh).
# usage: scripts/run-all.sh [duration] [rate]
set -euo pipefail
cd "$(dirname "$0")/.."
DUR=${1:-60s}
RATE=${2:-200}
LF=${LF:-http://localhost:8081,http://localhost:8082,http://localhost:8083,http://localhost:8084,http://localhost:8085}
LL=${LL:-http://localhost:8091,http://localhost:8092,http://localhost:8093,http://localhost:8094,http://localhost:8095}
OUT=${OUT:-results}
if [ -z "${LOADTEST:-}" ]; then
  (cd src && go build -o ../bin/loadtest ./cmd/loadtest)
  LOADTEST=bin/loadtest
fi
mkdir -p "$OUT"
rm -f "$OUT/summary.jsonl"
for cfg in 5,1 1,5 3,3; do
  for wr in 0.01 0.10 0.50 0.90; do
    "$LOADTEST" -db lf -nodes "$LF" -config "$cfg" -writes "$wr" -duration "$DUR" -rate "$RATE" -out "$OUT" >/dev/null
  done
done
for wr in 0.01 0.10 0.50 0.90; do
  "$LOADTEST" -db ll -nodes "$LL" -config 5,1 -writes "$wr" -duration "$DUR" -rate "$RATE" -out "$OUT" >/dev/null
done
# server-side counters at the end of the run
for u in ${LF//,/ } ${LL//,/ }; do curl -s "$u/stats"; echo; done > "$OUT/node-stats.jsonl"
echo done
