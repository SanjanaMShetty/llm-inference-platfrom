#!/usr/bin/env bash
# One entry point: one Terraform apply, then install and verify the evidence stack.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
[[ "$#" -eq 0 || ( "$#" -eq 1 && "$1" == "--preflight" ) ]] || { echo "Usage: $0 [--preflight]" >&2; exit 2; }
export PATH="$HOME/.local/bin:/usr/local/go/bin:$PATH"
source "$ROOT/bin/m8-setup/cloud.env"
TF_DIR="$ROOT/infra/terraform/envs/evidence"
MODEL="$ROOT/deploy/m8/inferenceservice-vllm.yaml"
for tool in aws terraform kubectl helm docker jq python3 curl openssl; do
  command -v "$tool" >/dev/null || { echo "Missing $tool" >&2; exit 1; }
done
[[ -f "$MODEL" ]] || { echo "Missing pinned model manifest: $MODEL" >&2; exit 1; }
[[ "$(aws sts get-caller-identity --query Account --output text)" == "056520430975" ]] || { echo "Wrong AWS account" >&2; exit 1; }
quota="$(aws service-quotas get-service-quota --service-code ec2 --quota-code L-DB2E81BA --region us-east-1 --query Quota.Value --output text)"
awk -v q="$quota" 'BEGIN { exit !(q >= 8) }' || { echo "GPU quota below 8 vCPUs" >&2; exit 1; }
current_ip="$(curl -fsS --max-time 15 https://checkip.amazonaws.com)"
python3 - "$TF_DIR/terraform.tfvars" "$current_ip" <<'PYIP'
from pathlib import Path
import ipaddress
import re
import sys

tfvars = Path(sys.argv[1])
ip = str(ipaddress.IPv4Address(sys.argv[2].strip()))
source = tfvars.read_text()
pattern = r'(?m)^(cluster_endpoint_public_access_cidrs\s*=\s*)\["[0-9.]+/32"\](\s*)$'
updated, count = re.subn(pattern, lambda match: match.group(1) + '["' + ip + '/32"]' + match.group(2), source)
if count != 1:
    raise SystemExit("Expected exactly one workstation IPv4 /32 allowlist in terraform.tfvars")
if updated != source:
    tfvars.write_text(updated)
    print("Updated the local EKS API allowlist to the current workstation IP.")
PYIP
aws sts assume-role --role-arn "$M8_CLUSTER_ADMIN_ROLE_ARN" --role-session-name m8-preflight --query AssumedRoleUser.Arn --output text >/dev/null
terraform -chdir="$TF_DIR" validate
terraform -chdir="$TF_DIR" plan -out=evidence.tfplan -var-file=terraform.tfvars
if [[ "$#" -eq 1 ]]; then
  echo "Preflight passed. No AWS resources created."
  exit 0
fi
date -u +%s > "$ROOT/bin/m8-setup/apply-start-epoch.txt"
terraform -chdir="$TF_DIR" apply evidence.tfplan
IMAGE_TAG="$(git rev-parse --short HEAD)"
export IMAGE_TAG
bash infra/scripts/publish-images-ecr.sh
bash infra/scripts/install-addons.sh
kubectl --context "$KUBE_CONTEXT" apply -f "$MODEL"
kubectl --context "$KUBE_CONTEXT" -n m8 wait --for=condition=Ready inferenceservice/demo-vllm --timeout=30m
if [[ ! -f "$ROOT/bin/m8-setup/tenant-secrets.env" ]]; then
  umask 077
  {
    printf 'export M8_INTERACTIVE_API_KEY=%s\n' "$(openssl rand -hex 32)"
    printf 'export M8_BATCH_API_KEY=%s\n' "$(openssl rand -hex 32)"
    printf 'export M8_GATEWAY_SECRET=%s\n' "$(openssl rand -hex 32)"
    printf 'export M8_REDIS_PASSWORD=%s\n' "$(openssl rand -hex 32)"
  } > "$ROOT/bin/m8-setup/tenant-secrets.env"
fi
source "$ROOT/bin/m8-setup/tenant-secrets.env"
export M8_INTERACTIVE_API_KEY M8_BATCH_API_KEY M8_GATEWAY_SECRET M8_REDIS_PASSWORD
bash infra/scripts/install-m8-gateway.sh
kubectl --context "$KUBE_CONTEXT" -n monitoring rollout status daemonset/dcgm-exporter --timeout=10m
bash infra/scripts/check-m8-ready.sh
echo "Cloud stack ready for the M8 benchmark suite."
