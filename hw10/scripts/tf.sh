#!/usr/bin/env bash
# Terraform wrapper: keeps .terraform and the state OUTSIDE this repo, because the repo sits in an
# iCloud-synced folder and iCloud can evict files (it evicted the provider binary mid-run once).
# usage: scripts/tf.sh init|apply|destroy|output ...
set -euo pipefail
cd "$(dirname "$0")/../terraform"
export TF_DATA_DIR="$HOME/code/hw10-terraform/.terraform"
if [ "$1" = init ]; then
  shift
  exec terraform init -backend-config="path=$HOME/code/hw10-terraform/terraform.tfstate" "$@"
fi
exec terraform "$@"
