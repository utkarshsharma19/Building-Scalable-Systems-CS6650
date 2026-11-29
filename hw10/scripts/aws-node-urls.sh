#!/usr/bin/env bash
# Prints "service url" for every running node, Leader / node0 first, plus ready-to-use -nodes lists.
# usage: scripts/aws-node-urls.sh CLUSTER REGION PROFILE
set -euo pipefail
C=$1 REG=$2 PROF=$3
url_of() {
  local task eni ip
  task=$(aws ecs list-tasks --cluster "$C" --service-name "$1" --region "$REG" --profile "$PROF" --query 'taskArns[0]' --output text)
  eni=$(aws ecs describe-tasks --cluster "$C" --tasks "$task" --region "$REG" --profile "$PROF" \
    --query "tasks[0].attachments[0].details[?name=='networkInterfaceId'].value" --output text)
  ip=$(aws ec2 describe-network-interfaces --network-interface-ids "$eni" --region "$REG" --profile "$PROF" \
    --query 'NetworkInterfaces[0].Association.PublicIp' --output text)
  echo "http://$ip:8080"
}
for db in lf ll; do
  if [ $db = lf ]; then names="leader follower1 follower2 follower3 follower4"; else names="node0 node1 node2 node3 node4"; fi
  list=""
  for n in $names; do
    aws ecs describe-services --cluster "$C" --services "$db-$n" --region "$REG" --profile "$PROF" \
      --query 'services[0].status' --output text 2>/dev/null | grep -q ACTIVE || continue
    u=$(url_of "$db-$n"); echo "$db-$n $u"; list="$list,$u"
  done
  [ -n "$list" ] && echo "$db nodes: ${list#,}"
done
