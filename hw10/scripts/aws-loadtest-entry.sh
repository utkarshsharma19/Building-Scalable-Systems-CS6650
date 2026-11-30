#!/usr/bin/env bash
# Entry point of the load-test task that runs inside the VPC (terraform/loadtest.tf).
# 1) unit tests against the deployed clusters, 2) the full load-test matrix, 3) upload everything to S3.
set -uo pipefail
cd /app
OUT=/app/results-aws
mkdir -p $OUT
D=hw10.local:8080
export LF="http://leader.$D,http://follower1.$D,http://follower2.$D,http://follower3.$D,http://follower4.$D"
export LL="http://node0.$D,http://node1.$D,http://node2.$D,http://node3.$D,http://node4.$D"
KV_LF_NODES=$LF ./kv.test -test.v -test.count=1 > $OUT/tests-aws-leader-follower.txt 2>&1
echo "lf tests exit $?" | tee -a $OUT/tests-aws-summary.txt
KV_LL_NODES=$LL ./kv.test -test.v -test.count=1 -test.run Leaderless > $OUT/tests-aws-leaderless.txt 2>&1
echo "ll tests exit $?" | tee -a $OUT/tests-aws-summary.txt
aws s3 cp $OUT "s3://$BUCKET/results-aws/" --recursive
date -u +%FT%TZ > $OUT/loadtest-start.txt
OUT=$OUT LOADTEST=/app/loadtest scripts/run-all.sh "${DURATION:-60s}" "${RATE:-200}" > $OUT/run-all.log 2>&1
date -u +%FT%TZ > $OUT/loadtest-end.txt
aws s3 cp $OUT "s3://$BUCKET/results-aws/" --recursive
echo finished
