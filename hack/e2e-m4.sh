#!/usr/bin/env bash
# Exercise the KEDA-backed M4 autoscaler with a synthetic, staged load ramp.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
CLUSTER_NAME="${CLUSTER_NAME:-llm-platform-m4}"
CTX="kind-${CLUSTER_NAME}"
RELEASE="${HELM_RELEASE:-llm-platform}"
SYSTEM_NS="${HELM_NAMESPACE:-llm-platform-system}"
TEST_NS="m4"
OUTPUT_DIR="experiments/m4-autoscaling/raw"
CERT_DIR="$(mktemp -d)"
K=(kubectl --context "$CTX")
created=0

mkdir -p "$OUTPUT_DIR"
if kind get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
  echo "kind cluster '$CLUSTER_NAME' already exists; choose a new name for the isolated M4 run" >&2
  exit 1
fi
kind create cluster --name "$CLUSTER_NAME" --config hack/kind-config.yaml --wait 120s
created=1

cleanup() {
  local code="$1"
  trap - EXIT
  helm --kube-context "$CTX" uninstall "$RELEASE" --namespace "$SYSTEM_NS" --wait >/dev/null 2>&1 || true
  helm --kube-context "$CTX" uninstall keda --namespace keda --wait >/dev/null 2>&1 || true
  "${K[@]}" delete namespace "$TEST_NS" monitoring --ignore-not-found --wait=false >/dev/null 2>&1 || true
  "${K[@]}" delete clusterrole m4-prometheus --ignore-not-found >/dev/null 2>&1 || true
  "${K[@]}" delete clusterrolebinding m4-prometheus --ignore-not-found >/dev/null 2>&1 || true
  if [[ "$created" == 1 ]]; then kind delete cluster --name "$CLUSTER_NAME" >/dev/null; fi
  rm -rf "$CERT_DIR"
  exit "$code"
}
trap 'cleanup "$?"' EXIT

helm repo add kedacore https://kedacore.github.io/charts >/dev/null
helm repo update kedacore >/dev/null
helm upgrade --install keda kedacore/keda --version 2.21.0 \
  --kube-context "$CTX" --namespace keda --create-namespace --wait --timeout 240s
openssl req -x509 -nodes -days 2 -newkey rsa:2048 \
  -keyout "$CERT_DIR/ca.key" -out "$CERT_DIR/ca.crt" \
  -subj "/CN=m4-prometheus-ca" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign"
openssl req -new -nodes -newkey rsa:2048 \
  -keyout "$CERT_DIR/tls.key" -out "$CERT_DIR/tls.csr" \
  -subj "/CN=prometheus-operated.monitoring.svc" \
  -addext "subjectAltName=DNS:prometheus-operated.monitoring.svc" \
  -addext "extendedKeyUsage=serverAuth"
openssl x509 -req -copy_extensions copy -days 2 -sha256 \
  -in "$CERT_DIR/tls.csr" -CA "$CERT_DIR/ca.crt" -CAkey "$CERT_DIR/ca.key" \
  -CAcreateserial -out "$CERT_DIR/tls.crt"
openssl req -new -nodes -newkey rsa:2048 \
  -keyout "$CERT_DIR/client.key" -out "$CERT_DIR/client.csr" \
  -subj "/CN=keda-m4-prometheus-client" \
  -addext "extendedKeyUsage=clientAuth"
openssl x509 -req -copy_extensions copy -days 2 -sha256 \
  -in "$CERT_DIR/client.csr" -CA "$CERT_DIR/ca.crt" -CAkey "$CERT_DIR/ca.key" \
  -CAcreateserial -out "$CERT_DIR/client.crt"
"${K[@]}" create namespace monitoring --dry-run=client -o yaml | "${K[@]}" apply -f -
"${K[@]}" create secret tls m4-prometheus-server-tls --namespace monitoring \
  --cert="$CERT_DIR/tls.crt" --key="$CERT_DIR/tls.key" --dry-run=client -o yaml | "${K[@]}" apply -f -
"${K[@]}" apply -f deploy/m4-prometheus.yaml
"${K[@]}" -n monitoring rollout status deployment/m4-prometheus --timeout=120s

docker build -t fakebackend:dev .
docker build -f Dockerfile.operator -t llm-platform-operator:dev .
docker build -f Dockerfile.preloader -t llm-platform-preloader:dev .
kind load docker-image fakebackend:dev llm-platform-operator:dev llm-platform-preloader:dev --name "$CLUSTER_NAME"
helm upgrade --install "$RELEASE" charts/llm-inference-platform \
  --kube-context "$CTX" --namespace "$SYSTEM_NS" --create-namespace --wait --timeout 180s
"${K[@]}" create namespace "$TEST_NS" --dry-run=client -o yaml | "${K[@]}" apply -f -
"${K[@]}" create secret generic m4-prometheus-ca --namespace "$TEST_NS" \
  --from-file=ca="$CERT_DIR/ca.crt" \
  --from-file=cert="$CERT_DIR/client.crt" \
  --from-file=key="$CERT_DIR/client.key" \
  --dry-run=client -o yaml | "${K[@]}" apply -f -
"${K[@]}" apply -f - <<'YAML'
apiVersion: keda.sh/v1alpha1
kind: TriggerAuthentication
metadata:
  name: m4-prometheus-ca
  namespace: m4
spec:
  secretTargetRef:
    - parameter: ca
      name: m4-prometheus-ca
      key: ca
    - parameter: cert
      name: m4-prometheus-ca
      key: cert
    - parameter: key
      name: m4-prometheus-ca
      key: key
YAML
"${K[@]}" apply -f config/samples/inferenceservice_autoscaling.yaml
"${K[@]}" wait --for=condition=Ready inferenceservice/demo-autoscale --namespace "$TEST_NS" --timeout=180s
if ! "${K[@]}" wait --for=condition=Ready scaledobject/demo-autoscale --namespace "$TEST_NS" --timeout=180s; then
  echo "M4 failed: KEDA did not mark the generated ScaledObject Ready; collecting diagnostics" >&2
  "${K[@]}" -n "$TEST_NS" describe scaledobject demo-autoscale || true
  "${K[@]}" -n "$TEST_NS" describe triggerauthentication m4-prometheus-ca || true
  "${K[@]}" -n "$TEST_NS" get scaledobject,hpa,triggerauthentication -o yaml || true
  "${K[@]}" -n keda logs deployment/keda-operator --all-containers --tail=100 || true
  "${K[@]}" -n monitoring logs deployment/m4-prometheus --tail=80 || true
  "${K[@]}" -n "$TEST_NS" get events --sort-by=.lastTimestamp || true
  exit 1
fi

port_log="$OUTPUT_DIR/prometheus-port-forward.log"
: >"$port_log"
port_forward_pid=""
prometheus_ready_url="https://prometheus-operated.monitoring.svc:19090/-/ready"
prometheus_curl_args=(--cacert "$CERT_DIR/ca.crt" --resolve prometheus-operated.monitoring.svc:19090:127.0.0.1)
stop_prometheus_forward() {
  if [[ -n "$port_forward_pid" ]]; then
    kill "$port_forward_pid" >/dev/null 2>&1 || true
    wait "$port_forward_pid" 2>/dev/null || true
    port_forward_pid=""
  fi
}
capture_prometheus_diagnostics() {
  {
    "${K[@]}" -n monitoring get pods -o wide || true
    "${K[@]}" -n monitoring describe pods || true
    "${K[@]}" -n monitoring get events --sort-by=.lastTimestamp || true
    "${K[@]}" -n monitoring logs deployment/m4-prometheus --all-containers --tail=100 || true
    echo "--- port-forward log ---"
    cat "$port_log" || true
  } >"$OUTPUT_DIR/prometheus-diagnostics.txt" 2>&1
}
start_prometheus_forward() {
  "${K[@]}" -n monitoring port-forward --address 127.0.0.1 svc/prometheus-operated 19090:9090 >>"$port_log" 2>&1 &
  port_forward_pid=$!
  for _ in $(seq 1 60); do
    if ! kill -0 "$port_forward_pid" 2>/dev/null; then break; fi
    if curl "${prometheus_curl_args[@]}" --connect-timeout 2 --max-time 5 -fsS "$prometheus_ready_url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "M4 failed: Prometheus port-forward did not become ready" >&2
  capture_prometheus_diagnostics
  cat "$OUTPUT_DIR/prometheus-diagnostics.txt" >&2
  return 1
}
cleanup_with_port_forward() {
  local code=$?
  trap - EXIT
  stop_prometheus_forward
  cleanup "$code"
}
trap cleanup_with_port_forward EXIT
start_prometheus_forward

csv="$OUTPUT_DIR/queue-replicas-ttft.csv"
printf 'stage,elapsed_seconds,desired_replicas,ready_replicas,waiting_requests,p95_ttft_seconds\n' >"$csv"
queue_query='sum(vllm:num_requests_waiting{namespace="m4",llm_platform_io_inference_service="demo-autoscale"})'
# Keep the test's TTFT window short enough to separate the sustained stage from
# the earlier queue-building stage; the operator uses its independent 2m window.
ttft_query='histogram_quantile(0.95, sum by (le) (rate(vllm:time_to_first_token_seconds_bucket{namespace="m4",llm_platform_io_inference_service="demo-autoscale"}[15s]))) or vector(0)'
prom_value() {
  local query="$1" value
  if ! value="$(curl "${prometheus_curl_args[@]}" --connect-timeout 2 --max-time 10 --retry 2 --retry-connrefused \
    -fsSG https://prometheus-operated.monitoring.svc:19090/api/v1/query --data-urlencode "query=$query" |
    jq -r '.data.result[0].value[1] // "0"')"; then
    echo "Prometheus query failed; restarting port-forward and retrying once" >&2
    stop_prometheus_forward
    if ! start_prometheus_forward; then return 1; fi
    if ! value="$(curl "${prometheus_curl_args[@]}" --connect-timeout 2 --max-time 10 --retry 2 --retry-connrefused \
      -fsSG https://prometheus-operated.monitoring.svc:19090/api/v1/query --data-urlencode "query=$query" |
      jq -r '.data.result[0].value[1] // "0"')"; then
      capture_prometheus_diagnostics
      cat "$OUTPUT_DIR/prometheus-diagnostics.txt" >&2
      return 1
    fi
  fi
  printf '%s\n' "$value"
}

hack/capture-env.sh >"$OUTPUT_DIR/environment.txt"
{
  echo "keda_chart: 2.21.0"
  echo "prometheus_image: prom/prometheus:v3.5.0"
  "${K[@]}" get nodes -o wide
} >>"$OUTPUT_DIR/environment.txt"
start_time="$(date +%s)"
printf '%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$OUTPUT_DIR/run-start-utc.txt"
"${K[@]}" -n "$TEST_NS" apply -f - <<'YAML'
apiVersion: batch/v1
kind: Job
metadata:
  name: m4-ramp
  namespace: m4
spec:
  backoffLimit: 0
  activeDeadlineSeconds: 300
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: load
          image: curlimages/curl:8.12.1
          command: ["/bin/sh", "-c"]
          args:
            - |
              set -eu
              payload='{"model":"fake-llm","stream":false,"max_tokens":8,"messages":[{"role":"user","content":"synthetic m4 ramp"}]}'
              run_stage() {
                local workers="$1" duration="$2" pids=""
                for _ in $(seq 1 "$workers"); do
                  (
                    while true; do
                      curl -fsS --max-time 60 -H 'Content-Type: application/json' \
                        --data-binary "$payload" http://demo-autoscale.m4.svc/v1/chat/completions \
                        >/dev/null 2>&1 || true
                    done
                  ) &
                  pids="$pids $!"
                done
                sleep "$duration"
                for pid in $pids; do kill "$pid" >/dev/null 2>&1 || true; done
                for pid in $pids; do wait "$pid" 2>/dev/null || true; done
              }
              # Six clients keep two requests queued at max-concurrency=4 while short
              # generations keep the initial replica's TTFT below the two-second target.
              echo M4_STAGE=early
              run_stage 6 45
              # Sustained overload: force the scaler to its configured ceiling and exercise p95.
              echo M4_STAGE=sustained
              run_stage 100 45
YAML

scale_ready_elapsed=""
ttft_cross_elapsed=""
load_stage=early
sustained_start_elapsed=""
while true; do
  elapsed=$(( $(date +%s) - start_time ))
  replicas="$("${K[@]}" -n "$TEST_NS" get deployment demo-autoscale -o jsonpath='{.spec.replicas}')"
  ready="$("${K[@]}" -n "$TEST_NS" get deployment demo-autoscale -o jsonpath='{.status.availableReplicas}')"
  ready="${ready:-0}"
  queue="$(prom_value "$queue_query")"
  p95="$(prom_value "$ttft_query")"
  if "${K[@]}" -n "$TEST_NS" logs job/m4-ramp 2>/dev/null | grep -q 'M4_STAGE=sustained'; then
    load_stage=sustained
    if [[ -z "$sustained_start_elapsed" ]]; then sustained_start_elapsed="$elapsed"; fi
  fi
  printf '%s,%s,%s,%s,%s,%s\n' "$load_stage" "$elapsed" "$replicas" "$ready" "$queue" "$p95" >>"$csv"
  if [[ -z "$scale_ready_elapsed" && "$ready" -gt 1 ]]; then scale_ready_elapsed="$elapsed"; fi
  if [[ "$load_stage" == sustained && -n "$sustained_start_elapsed" && \
        "$elapsed" -ge $((sustained_start_elapsed + 15)) && -z "$ttft_cross_elapsed" ]] &&
    awk -v p="$p95" 'BEGIN { exit !(p >= 2.0) }'; then
    ttft_cross_elapsed="$elapsed"
  fi
  if "${K[@]}" -n "$TEST_NS" get job m4-ramp -o jsonpath='{.status.succeeded}' 2>/dev/null | grep -q '^1$'; then break; fi
  if [[ "$elapsed" -gt 300 ]]; then
    "${K[@]}" -n "$TEST_NS" describe job m4-ramp || true
    exit 1
  fi
  sleep 1
done

"${K[@]}" -n "$TEST_NS" get inferenceservice demo-autoscale -o yaml >"$OUTPUT_DIR/inferenceservice-status.yaml"
"${K[@]}" -n "$TEST_NS" get scaledobject,hpa,pods -o wide >"$OUTPUT_DIR/scaler-and-pods.txt"
"${K[@]}" -n "$TEST_NS" get pods -l llm-platform.io/inference-service=demo-autoscale -o json >"$OUTPUT_DIR/pods.json"
"${K[@]}" -n "$TEST_NS" get events --sort-by=.lastTimestamp >"$OUTPUT_DIR/events.txt"
if [[ -z "$scale_ready_elapsed" ]]; then
  echo "M4 failed: load ramp did not make a second replica Ready" >&2
  exit 1
fi
if [[ -z "$ttft_cross_elapsed" ]]; then
  echo "M4 failed: sustained ramp did not cross the 2s p95 TTFT target; inspect $csv" >&2
  exit 1
fi
if [[ "$scale_ready_elapsed" -ge "$ttft_cross_elapsed" ]]; then
  echo "M4 failed: sustained p95 TTFT crossed its target before a second replica was Ready (scale=${scale_ready_elapsed}s, p95=${ttft_cross_elapsed}s)" >&2
  exit 1
fi

python3 experiments/m4-autoscaling/plot.py
python3 experiments/m4-autoscaling/analyze.py >"$OUTPUT_DIR/summary.txt"
printf 'M4 KEDA ramp passed: second replica Ready at %ss; sustained p95 TTFT first crossed 2s at %ss.\n' "$scale_ready_elapsed" "$ttft_cross_elapsed"
printf 'Raw time series and Kubernetes state: %s\n' "$OUTPUT_DIR"
