#!/usr/bin/env bash
# Run the cloud rollout harness in an isolated, CPU-only Kind fixture.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
cluster="llm-platform-m8-rollout-$(date +%s)-$$"
fixture="$(mktemp -d)"
export KUBECONFIG="$fixture/kubeconfig"
RUN_DIR="${M8_RUN_DIR:-$ROOT/bin/m8-rollout-kind/$cluster}"
client_image=python:3.12-alpine
fake_image="fakebackend:$cluster"
gateway_image="llm-platform-gateway:$cluster"
if kind get clusters | grep -Fxq "$cluster"; then
  echo "Kind fixture already exists: $cluster" >&2
  rmdir "$fixture"
  exit 1
fi
cleanup() {
  kind delete cluster --name "$cluster" || true
  rm -f "$fixture/kubeconfig" "$fixture/addons.tar"
  rmdir "$fixture"
}
trap cleanup EXIT
kind create cluster --name "$cluster" --wait 120s
ctx="kind-$cluster"
kube=(kubectl --context "$ctx" -n m8)

docker build -t "$fake_image" .
docker build -f Dockerfile.gateway -t "$gateway_image" .
docker image inspect "$client_image" >/dev/null 2>&1 || docker pull "$client_image"
docker image inspect redis:7-alpine >/dev/null 2>&1 || docker pull redis:7-alpine
kind load docker-image --name "$cluster" "$fake_image" "$gateway_image"
# Docker Desktop may retain the multi-platform index without the other
# platforms' layers. Export only the architecture that the Kind node uses.
platform="$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')"
docker image save --platform "$platform" --output "$fixture/addons.tar" "$client_image" redis:7-alpine
kind load image-archive --name "$cluster" "$fixture/addons.tar"

"${kube[@]}" create namespace m8
"${kube[@]}" create serviceaccount m8-llm-gateway
"${kube[@]}" create deployment fakebackend --image="$fake_image"
"${kube[@]}" expose deployment fakebackend --port=8000
"${kube[@]}" create deployment m8-redis --image=redis:7-alpine
"${kube[@]}" expose deployment m8-redis --port=6379
"${kube[@]}" rollout status deployment/m8-redis --timeout=120s

key="$(openssl rand -hex 32)"
{
  printf 'GATEWAY_API_KEYS=team-a=%s\n' "$key"
  printf 'GATEWAY_SECRET=%s\n' "$(openssl rand -hex 32)"
  printf 'REDIS_PASSWORD=\n'
} | "${kube[@]}" create secret generic m8-gateway-secrets --from-env-file=/dev/stdin
jq '.redisAddress = "m8-redis:6379"' config/gateway.example.json |
  "${kube[@]}" create configmap m8-gateway-config --from-file=gateway.json=/dev/stdin

"${kube[@]}" set image --local -f deploy/m8/gateway.yaml "gateway=$gateway_image" -o yaml |
  "${kube[@]}" apply --server-side -f -
"${kube[@]}" expose deployment m8-llm-gateway --port=8080
"${kube[@]}" rollout status deployment/m8-llm-gateway --timeout=120s
before="$("${kube[@]}" get pods -l app=m8-llm-gateway -o jsonpath='{.items[0].metadata.uid}')"
KUBE_CONTEXT="$ctx" M8_ROLLOUT_LOCAL_KIND=1 M8_ROLLOUT_CLIENT_IMAGE="$client_image" \
  M8_INTERACTIVE_API_KEY="$key" M8_MODEL=fake-llm M8_ROLLOUT_RESOURCE=deployment/m8-llm-gateway \
  M8_ROLLOUT_DURATION_SECONDS=30 M8_ROLLOUT_AFTER_SECONDS=5 M8_ROLLOUT_REQUEST_TIMEOUT_SECONDS=5 \
  M8_ROLLOUT_RATE=2 M8_ROLLOUT_TIMEOUT=60s M8_PROMETHEUS_URL= M8_RUN_DIR="$RUN_DIR" \
  bash hack/m8-rollout-experiment.sh
"${kube[@]}" get pods -l app=m8-llm-gateway -o json |
  jq -e --arg before "$before" 'any(.items[]; .metadata.uid != $before and any(.status.conditions[]; .type == "Ready" and .status == "True"))' >/dev/null
printf 'Gateway rollout Kind test passed. Evidence: %s\n' "$RUN_DIR"
