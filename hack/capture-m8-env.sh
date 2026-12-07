#!/usr/bin/env bash
# Capture non-secret cloud, cluster, GPU, model, and tool versions for M8 evidence.
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUTPUT="${1:-$ROOT/experiments/m8-cloud-gpu/environment.txt}"
AWS_REGION="${AWS_REGION:-us-east-1}"
CLUSTER_NAME="${CLUSTER_NAME:-llm-platform-m8-evidence}"
NODE_GROUP_NAME="${NODE_GROUP_NAME:-$CLUSTER_NAME-gpu}"
M8_NAMESPACE="${M8_NAMESPACE:-m8}"
mkdir -p "$(dirname "$OUTPUT")"

command -v aws >/dev/null || { echo "aws CLI is required" >&2; exit 1; }
command -v kubectl >/dev/null || { echo "kubectl is required" >&2; exit 1; }
command -v helm >/dev/null || { echo "helm is required" >&2; exit 1; }
command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

KUBE_CONTEXT="${KUBE_CONTEXT:-$CLUSTER_NAME}"

{
  echo "captured_at_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "git_commit: $(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
  echo "git_dirty: $([[ -n "$(git -C "$ROOT" status --porcelain 2>/dev/null)" ]] && echo yes || echo no)"
  echo "region: $AWS_REGION"
  echo "cluster_name: $CLUSTER_NAME"
  echo "model_name: ${M8_MODEL:-not-set}"
  echo "endpoint: ${M8_BASE_URL:-not-set}"
  echo "vllm_image: $(kubectl --context "$KUBE_CONTEXT" -n "$M8_NAMESPACE" get pods -l llm-platform.io/inference-service=demo-vllm -o json 2>/dev/null | jq -r '[.items[].spec.containers[].image] | unique | join(",")' || echo unavailable)"
  echo "model_runtime_images:"
  kubectl --context "$KUBE_CONTEXT" -n "$M8_NAMESPACE" get pods -l llm-platform.io/inference-service=demo-vllm -o json 2>/dev/null |
    jq -c '[.items[] | .status.containerStatuses[]? | {name, image, imageID}] | unique' || echo unavailable
  echo "gateway_runtime_images:"
  kubectl --context "$KUBE_CONTEXT" -n "$M8_NAMESPACE" get pods -l app=m8-llm-gateway -o json 2>/dev/null |
    jq -c '[.items[] | .status.containerStatuses[]? | {name, image, imageID}] | unique' || echo unavailable
  echo "aws_cli: $(aws --version 2>&1 || echo unavailable)"
  echo "terraform: $(terraform version -json 2>/dev/null | jq -r .terraform_version || echo unavailable)"
  echo "kubectl: $(kubectl version --client -o json 2>/dev/null | jq -r .clientVersion.gitVersion || echo unavailable)"
  echo "helm: $(helm version --short 2>/dev/null || echo unavailable)"
  echo "python: $(python3 --version 2>&1 || echo unavailable)"
  echo "eks:"
  aws eks describe-cluster --name "$CLUSTER_NAME" --region "$AWS_REGION" \
    --query '{status:cluster.status,kubernetes_version:cluster.version}' --output json 2>/dev/null || echo unavailable
  echo "system_node_group:"
  aws eks describe-nodegroup --cluster-name "$CLUSTER_NAME" --nodegroup-name "$CLUSTER_NAME-system" --region "$AWS_REGION" \
    --query '{status:nodegroup.status,capacity_type:nodegroup.capacityType,instance_types:nodegroup.instanceTypes,ami_type:nodegroup.amiType,release_version:nodegroup.releaseVersion}' \
    --output json 2>/dev/null || echo unavailable
  echo "gpu_node_group:"
  aws eks describe-nodegroup --cluster-name "$CLUSTER_NAME" --nodegroup-name "$NODE_GROUP_NAME" --region "$AWS_REGION" \
    --query '{status:nodegroup.status,capacity_type:nodegroup.capacityType,instance_types:nodegroup.instanceTypes,ami_type:nodegroup.amiType,release_version:nodegroup.releaseVersion}' \
    --output json 2>/dev/null || echo unavailable
  echo "gpu_node_labels:"
  kubectl --context "$KUBE_CONTEXT" get nodes -o json 2>/dev/null | jq -r '
    .items[] |
    select(.metadata.labels["nvidia.com/gpu.present"] == "true" or .metadata.labels["llm-platform.io/accelerator"] == "nvidia") |
    {
      node: .metadata.name,
      product: .metadata.labels["nvidia.com/gpu.product"],
      driver: .metadata.labels["nvidia.com/cuda.driver-version.full"],
      kubernetes: .status.nodeInfo.kubeletVersion
    }' || echo unavailable
  echo "dra_device_classes:"
  kubectl --context "$KUBE_CONTEXT" get deviceclasses.resource.k8s.io -o json 2>/dev/null |
    jq -c '[.items[].metadata.name]' || echo unavailable
  echo "dra_resource_slices:"
  kubectl --context "$KUBE_CONTEXT" get resourceslices.resource.k8s.io -o json 2>/dev/null |
    jq -c '[.items[] | {driver: .spec.driver, nodeName: .spec.nodeName, devices: [.spec.devices[]? | {name: .name, capacity: .capacity, attributes: .attributes}]}]' || echo unavailable
  echo "inferenceservice_status:"
  kubectl --context "$KUBE_CONTEXT" -n "$M8_NAMESPACE" get inferenceservice demo-vllm -o json 2>/dev/null |
    jq -c '.status' || echo unavailable
  echo "resource_claims:"
  kubectl --context "$KUBE_CONTEXT" -n "$M8_NAMESPACE" get resourceclaims.resource.k8s.io -o json 2>/dev/null |
    jq -c '[.items[] | {name: .metadata.name, allocation: .status.allocation}]' || echo unavailable
  echo "installed_helm_releases:"
  helm --kube-context "$KUBE_CONTEXT" list --all-namespaces --output json 2>/dev/null |
    jq '[.[] | {name: .name, namespace: .namespace, chart: .chart, app_version: .app_version}]' || echo unavailable
} > "$OUTPUT"

echo "Environment manifest written to $OUTPUT"
