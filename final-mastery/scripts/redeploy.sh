#!/bin/bash
# Build the server for x86 Linux, upload it, and restart it on every instance
# (one at a time, so the ALB always has a healthy target).
set -euo pipefail
cd "$(dirname "$0")/.."
PROFILE=${PROFILE:-hw8}
REGION=${REGION:-us-west-2}

GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/server-linux-amd64 ./cmd/server
BUCKET=$(terraform -chdir=terraform output -raw bucket)
ASG=$(terraform -chdir=terraform output -raw asg)
aws s3 cp bin/server-linux-amd64 "s3://$BUCKET/_deploy/server" --profile "$PROFILE" --region "$REGION"

IDS=$(aws autoscaling describe-auto-scaling-groups --auto-scaling-group-names "$ASG" \
  --query 'AutoScalingGroups[0].Instances[].InstanceId' --output text --profile "$PROFILE" --region "$REGION")
for id in $IDS; do
  echo "restarting $id"
  CMD=$(aws ssm send-command --instance-ids "$id" --document-name AWS-RunShellScript \
    --parameters "commands=[\"aws s3 cp s3://$BUCKET/_deploy/server /opt/albumstore/server.new --region $REGION\",\"mv /opt/albumstore/server.new /opt/albumstore/server\",\"chmod +x /opt/albumstore/server\",\"systemctl restart albumstore\",\"sleep 2\",\"curl -s localhost:8080/health\"]" \
    --query Command.CommandId --output text --profile "$PROFILE" --region "$REGION")
  aws ssm wait command-executed --command-id "$CMD" --instance-id "$id" --profile "$PROFILE" --region "$REGION" || true
  aws ssm get-command-invocation --command-id "$CMD" --instance-id "$id" --query StandardOutputContent --output text --profile "$PROFILE" --region "$REGION"
  sleep 12 # let the ALB mark it healthy again
done
