#!/usr/bin/env bash
# Starts the in-VPC load-test task, waits for it, and downloads its results to results-aws/.
# usage: scripts/aws-run-loadtest.sh [profile] [region]
set -euo pipefail
cd "$(dirname "$0")/.."
P=${1:-hw8} R=${2:-us-west-2}
tf() { scripts/tf.sh output -raw "$1"; }
TASK=$(aws ecs run-task --cluster "$(tf cluster)" --task-definition hw10-loadtest --launch-type FARGATE \
  --network-configuration "awsvpcConfiguration={subnets=[$(tf subnets)],securityGroups=[$(tf security_group)],assignPublicIp=ENABLED}" \
  --profile "$P" --region "$R" --query 'tasks[0].taskArn' --output text)
echo "task $TASK"
aws ecs wait tasks-stopped --cluster "$(tf cluster)" --tasks "$TASK" --profile "$P" --region "$R" || true
while [ "$(aws ecs describe-tasks --cluster "$(tf cluster)" --tasks "$TASK" --profile "$P" --region "$R" --query 'tasks[0].lastStatus' --output text)" != STOPPED ]; do sleep 30; done
aws s3 cp "s3://$(tf results_bucket)/results-aws/" results-aws/ --recursive --profile "$P" --region "$R"
