#!/usr/bin/env bash
# Fail fast if the live evidence stack cannot support the benchmark.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
export PATH="$HOME/.local/bin:/usr/local/go/bin:$PATH"
source "$ROOT/bin/m8-setup/cloud.env"
source "$ROOT/bin/m8-setup/tenant-secrets.env"
export M8_INTERACTIVE_API_KEY M8_BATCH_API_KEY
kubectl --context "$KUBE_CONTEXT" -n m8 wait --for=condition=Ready inferenceservice/demo-vllm --timeout=10m
kubectl --context "$KUBE_CONTEXT" -n m8 wait --for=jsonpath='{.status.conditions[?(@.type=="PriorityApplied")].status}'=True inferenceservice/demo-vllm --timeout=5m
kubectl --context "$KUBE_CONTEXT" -n m8 get resourceclaims -o json | jq -e 'any(.items[]; (.status.allocation.devices.results // [] | length) > 0)' >/dev/null
kubectl --context "$KUBE_CONTEXT" -n monitoring get daemonset dcgm-exporter -o json | jq -e '.status.numberReady >= 2' >/dev/null
kubectl --context "$KUBE_CONTEXT" -n m8 port-forward svc/demo-vllm 18000:80 > "$ROOT/bin/m8-setup/direct-forward.log" 2>&1 &
direct_pid=$!
kubectl --context "$KUBE_CONTEXT" -n m8 port-forward svc/m8-llm-gateway 18080:8080 > "$ROOT/bin/m8-setup/gateway-forward.log" 2>&1 &
gateway_pid=$!
kubectl --context "$KUBE_CONTEXT" -n monitoring port-forward svc/kube-prometheus-stack-prometheus 19090:9090 > "$ROOT/bin/m8-setup/prometheus-forward.log" 2>&1 &
prometheus_pid=$!
trap 'kill "$direct_pid" "$gateway_pid" "$prometheus_pid" 2>/dev/null || true' EXIT
for port in 18000 18080 19090; do
  ready=0
  for _ in $(seq 1 40); do
    if curl --silent --max-time 2 "http://127.0.0.1:$port/" >/dev/null; then ready=1; break; fi
    sleep 1
  done
  [[ "$ready" == 1 ]] || { echo "Port-forward $port failed" >&2; exit 1; }
done
python3 hack/m8-benchmark.py --url http://127.0.0.1:18000 --mode smoke --expect-status 200 --max-tokens 8 --timeout 60
M8_API_KEY= python3 hack/m8-benchmark.py --url http://127.0.0.1:18080 --mode smoke --expect-status 401 --max-tokens 8 --timeout 30
M8_API_KEY="$M8_INTERACTIVE_API_KEY" python3 hack/m8-benchmark.py --url http://127.0.0.1:18080 --mode smoke --expect-status 200 --max-tokens 8 --timeout 60
M8_API_KEY="$M8_BATCH_API_KEY" python3 hack/m8-benchmark.py --url http://127.0.0.1:18080 --mode smoke --expect-status 200 --max-tokens 8 --timeout 60
for _ in $(seq 1 10); do
  now="$(date -u +%s)"
  if python3 hack/capture-m8-prometheus.py --url http://127.0.0.1:19090 --start "$((now - 90))" --end "$now" --step 15 --require-gpu-utilization --output "$ROOT/bin/m8-setup/metrics-preflight.json"; then
    echo "Ready to run paired benchmarks. Keep separate port-forwards active for ports 8000, 8080, 9090."
    exit 0
  fi
  sleep 15
done
echo "Live queue/KV or DCGM GPU metric not available; inspect Prometheus targets before benchmarking" >&2
exit 1
