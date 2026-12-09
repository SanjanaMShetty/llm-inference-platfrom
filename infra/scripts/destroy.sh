#!/usr/bin/env bash
# Remove namespaced platform releases before deleting the verified M8 EKS stack.
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TF_DIR="$ROOT/infra/terraform/envs/evidence"
TFVARS_FILE="${TFVARS_FILE:-$TF_DIR/terraform.tfvars}"
BACKEND_FILE="${BACKEND_FILE:-$TF_DIR/backend.hcl}"

[[ -f "$TFVARS_FILE" ]] || { echo "Missing $TFVARS_FILE; configure it before teardown." >&2; exit 1; }
[[ -f "$BACKEND_FILE" ]] || { echo "Missing $BACKEND_FILE; identify the M8 state backend before teardown." >&2; exit 1; }
for tool in aws jq terraform; do
  command -v "$tool" >/dev/null || { echo "$tool is required" >&2; exit 1; }
done

tf=(terraform -chdir="$TF_DIR")
"${tf[@]}" init -input=false -backend-config="$BACKEND_FILE"
# Root outputs may be missing when apply failed partway through. The resource
# records still identify the account and any cluster Terraform actually created.
state="$("${tf[@]}" state pull)"
if [[ -z "$state" ]]; then
  echo "No Terraform state found in the configured M8 backend."
  exit 0
fi
managed_instances="$(jq -c '[.resources[]? | select(.mode == "managed") | .instances[]?.attributes | select(. != null)]' <<< "$state")"
if [[ "$managed_instances" == "[]" ]]; then
  echo "No managed resources remain in the configured M8 state."
  echo "Use verify-teardown.sh with the intended AWS account and region to recheck tagged resources."
  exit 0
fi
cluster="$(jq -c '[.resources[]? | select(.mode == "managed" and .type == "aws_eks_cluster") | .instances[]?.attributes | select(. != null)][0] // {}' <<< "$state")"
state_endpoint="$(jq -r '.endpoint // empty' <<< "$cluster")"
state_arn="$(jq -r '.arn // empty' <<< "$cluster")"
state_name="$(jq -r --argjson cluster "$cluster" '.outputs.cluster_name.value // $cluster.name // empty' <<< "$state")"
state_region="$(jq -r --arg arn "$state_arn" '
  .outputs.aws_region.value //
  (if $arn != "" then ($arn | split(":")[3]) else empty end) //
  ([.resources[]? | select(.mode == "managed" and .type == "aws_vpc") | .instances[]?.attributes.region | select(. != null)][0]) //
  empty
' <<< "$state")"
state_account="$(jq -er '
  [.[] | (.owner_id, (.arn // "" | split(":")[4])) | strings | select(test("^[0-9]{12}$"))] |
  unique | if length == 1 then .[0] else empty end
' <<< "$managed_instances")" || {
  echo "Could not identify one AWS account from managed Terraform state. Inspect the state/backend before a manual destroy." >&2
  exit 1
}
if [[ -n "${CLUSTER_NAME:-}" && -n "$state_name" && "$CLUSTER_NAME" != "$state_name" ]] ||
   [[ -n "${AWS_REGION:-}" && -n "$state_region" && "$AWS_REGION" != "$state_region" ]]; then
  echo "CLUSTER_NAME or AWS_REGION does not match the recorded Terraform state." >&2
  exit 1
fi
CLUSTER_NAME="${state_name:-${CLUSTER_NAME:-}}"
AWS_REGION="${state_region:-${AWS_REGION:-}}"
: "${CLUSTER_NAME:?Set CLUSTER_NAME to the intended cluster name from the partial apply}"
: "${AWS_REGION:?Set AWS_REGION to the region from the partial apply}"
active_account="$(aws sts get-caller-identity --query Account --output text)"
if [[ "$active_account" != "$state_account" ]]; then
  echo "AWS CLI account $active_account does not match Terraform state account $state_account." >&2
  exit 1
fi

if description="$(aws eks describe-cluster --name "$CLUSTER_NAME" --region "$AWS_REGION" \
    --query 'cluster.{arn:arn,endpoint:endpoint}' --output json 2>&1)"; then
  actual_arn="$(jq -er '.arn | strings' <<< "$description")"
  actual_endpoint="$(jq -er '.endpoint | strings' <<< "$description")"
  if [[ -z "$state_arn" || -z "$state_endpoint" || "$actual_arn" != "$state_arn" || "$actual_endpoint" != "$state_endpoint" ]]; then
    echo "The live cluster ARN or endpoint does not match state. No cleanup performed." >&2
    exit 1
  fi
  for tool in helm kubectl; do
    command -v "$tool" >/dev/null || { echo "$tool is required while the cluster exists" >&2; exit 1; }
  done
  context="${KUBE_CONTEXT:-$CLUSTER_NAME}"
  role_args=()
  if [[ -n "${M8_CLUSTER_ADMIN_ROLE_ARN:-}" ]]; then
    role_args=(--role-arn "$M8_CLUSTER_ADMIN_ROLE_ARN")
  fi
  aws eks update-kubeconfig --name "$CLUSTER_NAME" --region "$AWS_REGION" --alias "$context" "${role_args[@]}" >/dev/null
  kube_endpoint="$(kubectl --context "$context" config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
  if [[ "$kube_endpoint" != "$state_endpoint" ]]; then
    echo "Kubernetes context endpoint does not match state. No cleanup performed." >&2
    exit 1
  fi
  system_namespace="${SYSTEM_NAMESPACE:-llm-platform-system}"
  m8_namespace="${M8_NAMESPACE:-m8}"
  releases=(
    "llm-d-router:$m8_namespace"
    "llm-platform:$system_namespace"
    keda:keda
    kube-prometheus-stack:monitoring
    dcgm-exporter:monitoring
    dra-driver-nvidia-gpu:dra-driver-nvidia-gpu
  )

  kubectl --context "$context" -n monitoring delete deployment/m8-prometheus-tls-proxy service/m8-prometheus-tls configmap/m8-prometheus-tls-proxy secret/m8-prometheus-tls-proxy --ignore-not-found=true
  kubectl --context "$context" -n "$m8_namespace" delete triggerauthentication/m8-prometheus-tls secret/m8-prometheus-keda-client --ignore-not-found=true

  # Delete GPU workloads before removing the device driver. A release can be
  # absent after a partial install; list errors are distinct from absence.
  served="$(kubectl --context "$context" api-resources --api-group=inference.llmplatform.dev -o name)"
  if [[ -n "$served" ]]; then
    kubectl --context "$context" -n "$m8_namespace" delete inferenceservices.inference.llmplatform.dev \
      --all --ignore-not-found=true --cascade=foreground --wait=true --timeout=10m
  fi
  for release in "${releases[@]}"; do
    name="${release%%:*}"
    namespace="${release#*:}"
    installed="$(helm --kube-context "$context" list --namespace "$namespace" --filter "^$name$" --output json)"
    if jq -e 'length > 0' <<< "$installed" >/dev/null; then
      helm --kube-context "$context" uninstall "$name" --namespace "$namespace" --wait --timeout 10m
    fi
  done
  kubectl --context "$context" delete namespace "$m8_namespace" "$system_namespace" keda monitoring dra-driver-nvidia-gpu \
    --ignore-not-found=true --wait=true --timeout=15m
elif [[ "$description" == *"(ResourceNotFoundException)"* ]]; then
  echo "Confirmed no EKS cluster named $CLUSTER_NAME in account $state_account and region $AWS_REGION."
  echo "Skipping Kubernetes cleanup and continuing with partial Terraform teardown."
else
  printf 'Could not verify the live EKS cluster. No cleanup performed.\n%s\n' "$description" >&2
  exit 1
fi

"${tf[@]}" destroy -input=false -auto-approve -lock-timeout=5m \
  -var-file="$TFVARS_FILE" -var "aws_region=$AWS_REGION" -var "cluster_name=$CLUSTER_NAME"
remaining_state="$("${tf[@]}" state list)"
if [[ -n "$remaining_state" ]]; then
  echo "Terraform destroy left objects in state:" >&2
  printf '%s\n' "$remaining_state" >&2
  exit 1
fi

AWS_REGION="$AWS_REGION" bash "$ROOT/infra/scripts/verify-teardown.sh"
