#!/usr/bin/env bash
# Measure a gateway, model, or llm-d rollout from an independent in-cluster client.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
: "${KUBE_CONTEXT:?Set KUBE_CONTEXT to the M8 EKS context}"
: "${M8_MODEL:?Set M8_MODEL to the model name served by vLLM}"
: "${M8_INTERACTIVE_API_KEY:?Set M8_INTERACTIVE_API_KEY to the gateway benchmark key}"
ROLLOUT_RESOURCE="${M8_ROLLOUT_RESOURCE:-deployment/demo-vllm}"
DURATION="${M8_ROLLOUT_DURATION_SECONDS:-900}"
RATE="${M8_ROLLOUT_RATE:-1}"
MAX_INFLIGHT="${M8_MAX_INFLIGHT:-16}"
MAX_TOKENS="${M8_MAX_TOKENS:-64}"
START_DELAY="${M8_ROLLOUT_AFTER_SECONDS:-15}"
TIMEOUT="${M8_ROLLOUT_TIMEOUT:-20m}"
REQUEST_TIMEOUT="${M8_ROLLOUT_REQUEST_TIMEOUT_SECONDS:-60}"
CLIENT_IMAGE="${M8_ROLLOUT_CLIENT_IMAGE:-python:3.12-alpine@sha256:c5ba3deef00c7758561a0f03c26f44f10589263d40e732b8748e0d1f38f6dd89}"
RUN_ID="${M8_RUN_ID:-$(date -u +%Y%m%dT%H%M%SZ)}"
RUN_DIR="${M8_RUN_DIR:-$ROOT/experiments/m8-cloud-gpu/raw/rollout-$RUN_ID}"
case "$ROLLOUT_RESOURCE" in
  deployment/m8-llm-gateway|deployment/demo-vllm|deployment/llm-d-router-epp|deployment/llm-d-router-proxy) ;;
  *) echo "Select the M8 gateway, model, llm-d EPP, or llm-d proxy Deployment." >&2; exit 2 ;;
esac
if [[ ! "$REQUEST_TIMEOUT" =~ ^[1-9][0-9]*$ || ! "$DURATION" =~ ^[1-9][0-9]*$ || ! "$START_DELAY" =~ ^[1-9][0-9]*$ ]] || (( START_DELAY >= DURATION )); then
  echo "Set a positive rollout delay smaller than the offered-load duration." >&2
  exit 2
fi

kube=(kubectl --context "$KUBE_CONTEXT" -n m8)
if [[ "${M8_ROLLOUT_LOCAL_KIND:-0}" == 1 ]]; then
  if [[ "$KUBE_CONTEXT" != kind-llm-platform-m8-rollout-* ]] ||
     ! kind get clusters | grep -Fxq "${KUBE_CONTEXT#kind-}"; then
    echo "Local rollout testing requires a dedicated llm-platform-m8-rollout-* Kind cluster." >&2
    exit 2
  fi
else
  expected_endpoint="$(terraform -chdir="$ROOT/infra/terraform/envs/evidence" output -raw cluster_endpoint)"
  actual_endpoint="$(kubectl --context "$KUBE_CONTEXT" config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
  if [[ -z "$expected_endpoint" || "$actual_endpoint" != "$expected_endpoint" ]]; then
    echo "Selected context does not match the M8 Terraform cluster." >&2
    exit 2
  fi
fi

mkdir -p "$RUN_DIR"
if [[ "${M8_ROLLOUT_LOCAL_KIND:-0}" != 1 ]]; then
  printf '%s\n' "$RUN_DIR" > "$ROOT/experiments/m8-cloud-gpu/raw/.latest-run"
fi

client="m8-rollout-client-$(date +%s)-$$"
benchmark_pid=""
client_created=0
stop_children() {
  if [[ -n "$benchmark_pid" ]]; then
    kill "$benchmark_pid" 2>/dev/null || true
    wait "$benchmark_pid" 2>/dev/null || true
  fi
  if (( client_created )); then
    "${kube[@]}" delete pod "$client" --ignore-not-found --wait=false >/dev/null || true
  fi
}
trap stop_children EXIT

jq -n --arg name "$client" --arg image "$CLIENT_IMAGE" \
  --argjson deadline "$((DURATION + REQUEST_TIMEOUT + 3600))" '{
  apiVersion: "v1", kind: "Pod", metadata: {name: $name},
  spec: {
    automountServiceAccountToken: false, restartPolicy: "Never", activeDeadlineSeconds: $deadline,
    securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, fsGroup: 65532, seccompProfile: {type: "RuntimeDefault"}},
    containers: [{
      name: "load-client", image: $image, imagePullPolicy: "IfNotPresent",
      command: ["python3", "-c", "import time; time.sleep(86400)"],
      resources: {requests: {cpu: "100m", memory: "64Mi", "ephemeral-storage": "32Mi"}, limits: {memory: "256Mi"}},
      securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}},
      volumeMounts: [{name: "evidence", mountPath: "/tmp"}]
    }],
    volumes: [{name: "evidence", emptyDir: {sizeLimit: "128Mi"}}]
  }
}' | "${kube[@]}" create -f -
client_created=1
"${kube[@]}" wait --for=condition=Ready "pod/$client" --timeout=180s
"${kube[@]}" get pod "$client" -o jsonpath='{.status.containerStatuses[0].imageID}' > "$RUN_DIR/load-client-image.txt"

# Pass the key over stdin so it is absent from the Pod and exec arguments.
run_benchmark() {
  M8_CLIENT_KEY="$M8_INTERACTIVE_API_KEY" python3 -c '
import json, os
from pathlib import Path
print(json.dumps({
    "key": os.environ["M8_CLIENT_KEY"],
    "safety": Path("hack/m8_safety.py").read_text(),
    "benchmark": Path("hack/m8-benchmark.py").read_text(),
}))
' | "${kube[@]}" exec -i "$client" -- python3 -u -c '
import json, os, sys, types
payload = json.load(sys.stdin)
os.environ["M8_API_KEY"] = payload["key"]
safety = types.ModuleType("m8_safety")
safety.__file__ = "/tmp/m8_safety.py"
sys.modules["m8_safety"] = safety
exec(compile(payload["safety"], safety.__file__, "exec"), safety.__dict__)
exec(compile(payload["benchmark"], "/tmp/m8-benchmark.py", "exec"), {"__name__": "__main__"})
' "$@"
}

gateway_url="http://m8-llm-gateway:8080"
run_benchmark --url "$gateway_url" --model "$M8_MODEL" --mode smoke --max-tokens 8 --timeout 30
run_benchmark --url "$gateway_url" --model "$M8_MODEL" \
  --mode open --duration "$DURATION" --warmup 0 --rate "$RATE" \
  --max-inflight "$MAX_INFLIGHT" --max-tokens "$MAX_TOKENS" --timeout "$REQUEST_TIMEOUT" \
  --output /tmp/rollout-requests.csv > "$RUN_DIR/rollout-benchmark.log" 2>&1 &
benchmark_pid=$!
launch_deadline=$((SECONDS + 30))
until grep -q '^measurement_started_epoch=' "$RUN_DIR/rollout-benchmark.log"; do
  if ! kill -0 "$benchmark_pid" 2>/dev/null || (( SECONDS >= launch_deadline )); then
    cat "$RUN_DIR/rollout-benchmark.log" >&2
    echo "The in-cluster load client did not start." >&2
    exit 1
  fi
  sleep 0.2
done
RUN_START="$(sed -n 's/^measurement_started_epoch=//p' "$RUN_DIR/rollout-benchmark.log" | head -n 1)"
sleep "$START_DELAY"
ROLLOUT_START="$(date -u +%s.%N)"
ready_args=()
rollout_status=0
{
  printf 'target: %s\n' "$ROLLOUT_RESOURCE"
  printf 'run_started_epoch: %s\n' "$RUN_START"
  printf 'rollout_started_epoch: %s\n' "$ROLLOUT_START"
} > "$RUN_DIR/rollout-times.txt"
if "${kube[@]}" rollout restart "$ROLLOUT_RESOURCE" &&
   "${kube[@]}" rollout status "$ROLLOUT_RESOURCE" --timeout="$TIMEOUT"; then
  READY_EPOCH="$(date -u +%s.%N)"
  printf 'deployment_ready_epoch: %s\n' "$READY_EPOCH" >> "$RUN_DIR/rollout-times.txt"
  ready_args=(--ready-epoch "$READY_EPOCH")
else
  rollout_status=$?
  printf 'rollout_failed_exit_code: %s\n' "$rollout_status" >> "$RUN_DIR/rollout-times.txt"
  echo "Rollout failed. Waiting for the load client to finish and write its evidence." >&2
fi
benchmark_status=0
wait "$benchmark_pid" || benchmark_status=$?
benchmark_pid=""
RUN_END="$(date -u +%s.%N)"
printf 'run_finished_epoch: %s\n' "$RUN_END" >> "$RUN_DIR/rollout-times.txt"
cat "$RUN_DIR/rollout-benchmark.log"
csv_status=0
if "${kube[@]}" exec "$client" -- cat /tmp/rollout-requests.csv > "$RUN_DIR/rollout-requests.csv.partial"; then
  mv "$RUN_DIR/rollout-requests.csv.partial" "$RUN_DIR/rollout-requests.csv"
  python3 hack/analyze-m8-rollout.py \
    --input "$RUN_DIR/rollout-requests.csv" \
    --rollout-start "$ROLLOUT_START" "${ready_args[@]}" \
    --output "$RUN_DIR/rollout-summary.txt" || csv_status=$?
else
  echo "Could not collect the in-cluster request CSV." >&2
  csv_status=1
fi
if (( rollout_status == 0 && csv_status == 0 )) &&
  { ! grep -Eq '^requests_succeeded_before_restart: [1-9][0-9]*$' "$RUN_DIR/rollout-summary.txt" ||
     ! grep -q '^ready_to_first_success_seconds:' "$RUN_DIR/rollout-summary.txt"; }; then
    echo "Missing successful traffic before restart or after Ready; increase the rollout window and rerun." >&2
    csv_status=1
fi
if [[ -n "${M8_PROMETHEUS_URL:-}" ]]; then
  python3 hack/capture-m8-prometheus.py \
    --url "$M8_PROMETHEUS_URL" --start "$RUN_START" --end "$RUN_END" \
    --step "${M8_PROMETHEUS_STEP:-15}" \
    --output "$RUN_DIR/rollout-prometheus-range.json"
else
  echo "Set M8_PROMETHEUS_URL to include rollout metrics." > "$RUN_DIR/prometheus-capture.txt"
fi
echo "M8 rollout evidence saved to $RUN_DIR"
if (( rollout_status != 0 )); then
  exit "$rollout_status"
fi
if (( benchmark_status != 0 )); then
  exit "$benchmark_status"
fi
exit "$csv_status"
