#!/usr/bin/env bash
# Install the non-Terraform Kubernetes add-ons after EKS and the GPU node group are healthy.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
IMAGE_TAG="${IMAGE_TAG:-$(git -C "$ROOT" rev-parse --short HEAD)}"
PROMETHEUS_STACK_CHART_VERSION="${PROMETHEUS_STACK_CHART_VERSION:?Set a verified kube-prometheus-stack chart version}"
NVIDIA_DRA_DRIVER_VERSION="${NVIDIA_DRA_DRIVER_VERSION:-0.5.1}"
KEDA_CHART_VERSION="${KEDA_CHART_VERSION:-2.21.0}"
INFERENCE_EXTENSION_VERSION="${INFERENCE_EXTENSION_VERSION:-v1.6.2}"
LLM_D_ROUTER_CHART_VERSION="${LLM_D_ROUTER_CHART_VERSION:-v1.1.0}"
DCGM_EXPORTER_CHART_VERSION="${DCGM_EXPORTER_CHART_VERSION:-4.8.4}"
SYSTEM_NAMESPACE="${SYSTEM_NAMESPACE:-llm-platform-system}"
M8_NAMESPACE="${M8_NAMESPACE:-m8}"
command -v aws >/dev/null || { echo "aws CLI is required" >&2; exit 1; }
command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }
command -v helm >/dev/null || { echo "helm is required" >&2; exit 1; }
command -v kubectl >/dev/null || { echo "kubectl is required" >&2; exit 1; }
command -v terraform >/dev/null || { echo "terraform is required" >&2; exit 1; }
TF_DIR="$ROOT/infra/terraform/envs/evidence"
expected_region="$(terraform -chdir="$TF_DIR" output -raw aws_region)"
expected_cluster="$(terraform -chdir="$TF_DIR" output -raw cluster_name)"
expected_endpoint="$(terraform -chdir="$TF_DIR" output -raw cluster_endpoint)"
AWS_REGION="${AWS_REGION:-$expected_region}"
CLUSTER_NAME="${CLUSTER_NAME:-$expected_cluster}"
if [[ "$AWS_REGION" != "$expected_region" || "$CLUSTER_NAME" != "$expected_cluster" ]]; then
  echo "Selected region or cluster name does not match the M8 Terraform state." >&2
  exit 1
fi
CONTEXT="${KUBE_CONTEXT:-$CLUSTER_NAME}"
role_args=()
if [[ -n "${M8_CLUSTER_ADMIN_ROLE_ARN:-}" ]]; then
  role_args=(--role-arn "$M8_CLUSTER_ADMIN_ROLE_ARN")
fi
aws eks update-kubeconfig --name "$CLUSTER_NAME" --region "$AWS_REGION" --alias "$CONTEXT" "${role_args[@]}" >/dev/null
actual_endpoint="$(kubectl --context "$CONTEXT" config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
if [[ -z "$expected_endpoint" || "$actual_endpoint" != "$expected_endpoint" ]]; then
  echo "Selected context does not match the M8 Terraform cluster." >&2
  exit 1
fi
kubectl --context "$CONTEXT" wait --for=condition=Ready nodes --all --timeout=20m

# The AL2023 NVIDIA AMI supplies drivers. Install DRA separately; do not install
# the NVIDIA device plugin on the same GPU nodes as the DRA driver.
helm --kube-context "$CONTEXT" upgrade --install dra-driver-nvidia-gpu \
  oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
  --version "$NVIDIA_DRA_DRIVER_VERSION" \
  --namespace dra-driver-nvidia-gpu --create-namespace \
  --set gpuResourcesEnabledOverride=true \
  --set resources.computeDomains.enabled=false \
  --wait --timeout 15m
kubectl --context "$CONTEXT" wait --for=create --timeout=120s deviceclass/gpu.nvidia.com
slice_deadline=$((SECONDS + 120))
until kubectl --context "$CONTEXT" get resourceslices.resource.k8s.io -o json |
  jq -e 'any(.items[]; .spec.driver == "gpu.nvidia.com" and (.spec.devices | length) > 0)' >/dev/null; do
  if (( SECONDS >= slice_deadline )); then
    echo "NVIDIA DRA did not publish a ResourceSlice containing a GPU device." >&2
    exit 1
  fi
  sleep 3
done

helm repo add kedacore https://kedacore.github.io/charts >/dev/null
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null
helm repo add gpu-helm-charts https://nvidia.github.io/dcgm-exporter/helm-charts >/dev/null
helm repo update kedacore prometheus-community gpu-helm-charts >/dev/null
helm --kube-context "$CONTEXT" upgrade --install keda kedacore/keda \
  --version "$KEDA_CHART_VERSION" --namespace keda --create-namespace --wait --timeout 10m
helm --kube-context "$CONTEXT" upgrade --install kube-prometheus-stack prometheus-community/kube-prometheus-stack \
  --version "$PROMETHEUS_STACK_CHART_VERSION" \
  -f "$ROOT/deploy/m8/prometheus-values.yaml" \
  --namespace monitoring --create-namespace --wait --timeout 15m

helm --kube-context "$CONTEXT" upgrade --install dcgm-exporter gpu-helm-charts/dcgm-exporter --version "$DCGM_EXPORTER_CHART_VERSION" --namespace monitoring --create-namespace -f "$ROOT/deploy/m8/dcgm-values.yaml" --wait --timeout 10m

kubectl --context "$CONTEXT" apply --server-side -f \
  "https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/$INFERENCE_EXTENSION_VERSION/manifests.yaml"
for crd in inferenceobjectives inferencemodelrewrites; do
  kubectl --context "$CONTEXT" apply --server-side -f \
    "https://raw.githubusercontent.com/llm-d/llm-d-router/v${LLM_D_ROUTER_CHART_VERSION#v}/config/crd/bases/llm-d.ai_$crd.yaml"
done
kubectl --context "$CONTEXT" wait --for=condition=Established --timeout=120s \
  crd/inferencepools.inference.networking.k8s.io \
  crd/inferenceobjectives.llm-d.ai \
  crd/inferencemodelrewrites.llm-d.ai

kubectl --context "$CONTEXT" create namespace "$M8_NAMESPACE" --dry-run=client -o yaml |
  kubectl --context "$CONTEXT" apply -f -
kubectl --context "$CONTEXT" apply --server-side -f "$ROOT/deploy/m8/vllm-podmonitor.yaml"
KUBE_CONTEXT="$CONTEXT" bash "$ROOT/infra/scripts/install-m8-prometheus-tls.sh"

WORKLOAD_ROLE="$(terraform -chdir="$TF_DIR" output -raw workload_role_arn)"
kubectl --context "$CONTEXT" -n "$M8_NAMESPACE" annotate serviceaccount default \
  "eks.amazonaws.com/role-arn=$WORKLOAD_ROLE" --overwrite

helm --kube-context "$CONTEXT" upgrade --install llm-d-router \
  oci://ghcr.io/llm-d/charts/llm-d-router-standalone \
  --version "v${LLM_D_ROUTER_CHART_VERSION#v}" \
  --namespace "$M8_NAMESPACE" --create-namespace \
  -f "$ROOT/deploy/m8/router-values.yaml" --wait --timeout 15m

operator_repo="$(terraform -chdir="$TF_DIR" output -raw operator_image_repository)"
preloader_repo="$(terraform -chdir="$TF_DIR" output -raw preloader_image_repository)"
helm --kube-context "$CONTEXT" upgrade --install llm-platform "$ROOT/charts/llm-inference-platform" \
  --namespace "$SYSTEM_NAMESPACE" --create-namespace \
  --set image.repository="$operator_repo" \
  --set image.tag="$IMAGE_TAG" \
  --set image.pullPolicy=IfNotPresent \
  --set preloaderImage.repository="$preloader_repo" \
  --set preloaderImage.tag="$IMAGE_TAG" \
  --set preloaderImage.pullPolicy=IfNotPresent \
  --set metrics.serviceMonitor.enabled=true \
  --set-string metrics.serviceMonitor.additionalLabels.release=kube-prometheus-stack \
  --wait --timeout 10m

echo "Add-ons installed. Check GPU/DRA driver pods, node allocatable resources, EPP readiness, and operator status before applying the vLLM sample."
