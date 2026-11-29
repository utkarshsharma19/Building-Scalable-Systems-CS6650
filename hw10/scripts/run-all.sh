#!/usr/bin/env bash
# Runs the full load-test matrix: 3 Leader-Follower configs + Leaderless, each at 4 write ratios.
# Needs both clusters running (docker compose ... up -d). Results go to results/.
# usage: scripts/run-all.sh [duration] [rate]
set -euo pipefail
cd "$(dirname "$0")/.."
DUR=${1:-60s}
RATE=${2:-200}
LF=http://localhost:8081,http://localhost:8082,http://localhost:8083,http://localhost:8084,http://localhost:8085
LL=http://localhost:8091,http://localhost:8092,http://localhost:8093,http://localhost:8094,http://localhost:8095
(cd src && go build -o ../bin/loadtest ./cmd/loadtest)
rm -f results/summary.jsonl
for cfg in 5,1 1,5 3,3; do
  for wr in 0.01 0.10 0.50 0.90; do
    bin/loadtest -db lf -nodes "$LF" -config "$cfg" -writes "$wr" -duration "$DUR" -rate "$RATE" -out results >/dev/null
  done
done
for wr in 0.01 0.10 0.50 0.90; do
  bin/loadtest -db ll -nodes "$LL" -config 5,1 -writes "$wr" -duration "$DUR" -rate "$RATE" -out results >/dev/null
done
# server-side counters at the end of the run
for p in 8081 8082 8083 8084 8085 8091 8092 8093 8094 8095; do curl -s localhost:$p/stats; done > results/node-stats.jsonl
echo done
