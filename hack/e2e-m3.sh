#!/usr/bin/env bash
# Install the Helm chart into an isolated kind cluster, exercise it, then uninstall it.
set -euo pipefail
CLUSTER_NAME="${CLUSTER_NAME:-llm-platform-m3}"
CTX="kind-${CLUSTER_NAME}"
RELEASE="${HELM_RELEASE:-llm-platform}"
NAMESPACE="${HELM_NAMESPACE:-llm-platform-system}"
K=(kubectl --context "$CTX")
created=0
if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
  kind create cluster --name "$CLUSTER_NAME" --wait 120s
  created=1
fi
cleanup() {
  helm --kube-context "$CTX" uninstall "$RELEASE" --namespace "$NAMESPACE" >/dev/null 2>&1 || true
  "${K[@]}" delete -f config/samples/inferenceservice_fake.yaml --ignore-not-found >/dev/null 2>&1 || true
  if [ "$created" = 1 ]; then kind delete cluster --name "$CLUSTER_NAME" >/dev/null; fi
}
trap cleanup EXIT

docker build -t fakebackend:dev .
docker build -f Dockerfile.operator -t llm-platform-operator:dev .
docker build -f Dockerfile.preloader -t llm-platform-preloader:dev .
kind load docker-image fakebackend:dev llm-platform-operator:dev llm-platform-preloader:dev --name "$CLUSTER_NAME"
helm --kube-context "$CTX" upgrade --install "$RELEASE" charts/llm-inference-platform \
  --namespace "$NAMESPACE" --create-namespace --wait --timeout 180s
"${K[@]}" apply -f config/samples/inferenceservice_fake.yaml
"${K[@]}" wait --for=condition=Ready inferenceservice/demo-fake --namespace default --timeout=180s

"${K[@]}" port-forward --namespace "$NAMESPACE" "svc/${RELEASE}-llm-inference-platform-metrics" 18080:8080 >/tmp/llm-platform-metrics-forward.log 2>&1 &
port_forward_pid=$!
trap 'kill "$port_forward_pid" >/dev/null 2>&1 || true; cleanup' EXIT
for _ in $(seq 1 40); do
  if curl -fsS http://127.0.0.1:18080/metrics -o /tmp/llm-platform-metrics.txt; then break; fi
  sleep 1
done
grep '^llm_platform_inferenceservice_phase{' /tmp/llm-platform-metrics.txt | grep -F 'name="demo-fake"' | grep -F 'namespace="default"' | grep -F 'phase="Ready"} 1'
kill "$port_forward_pid" >/dev/null 2>&1 || true
trap cleanup EXIT
"${K[@]}" delete -f config/samples/inferenceservice_fake.yaml --wait=true
helm --kube-context "$CTX" uninstall "$RELEASE" --namespace "$NAMESPACE" --wait
! "${K[@]}" get deployment "$RELEASE-llm-inference-platform" --namespace "$NAMESPACE" >/dev/null 2>&1
! "${K[@]}" get service "$RELEASE-llm-inference-platform-metrics" --namespace "$NAMESPACE" >/dev/null 2>&1
! "${K[@]}" get clusterrole "$RELEASE-llm-inference-platform" >/dev/null 2>&1
"${K[@]}" get crd inferenceservices.inference.llmplatform.dev >/dev/null
printf 'M3 Helm kind E2E passed: chart install, Ready reconcile, custom metrics, clean uninstall, CRD retained.\n'
