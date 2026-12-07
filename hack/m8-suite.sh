#!/usr/bin/env bash
# Run fixed-duration closed-loop and fixed-rate open-loop sweeps against deployed endpoints.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
: "${M8_BASE_URL:?Set M8_BASE_URL to the direct OpenAI-compatible endpoint}"
: "${M8_MODEL:?Set M8_MODEL to the model name served by vLLM}"
command -v python3 >/dev/null || { echo "python3 is required" >&2; exit 1; }
command -v tee >/dev/null || { echo "tee is required" >&2; exit 1; }
RUN_ID="${M8_RUN_ID:-$(date -u +%Y%m%dT%H%M%SZ)}"
RUN_DIR="${M8_RUN_DIR:-$ROOT/experiments/m8-cloud-gpu/raw/$RUN_ID}"
DURATION="${M8_DURATION_SECONDS:-60}"
WARMUP="${M8_WARMUP_REQUESTS:-5}"
MAX_TOKENS="${M8_MAX_TOKENS:-128}"
CLOSED_LEVELS="${M8_CLOSED_CONCURRENCY:-1 4 16 64}"
OPEN_RATES="${M8_OPEN_RATES:-1 4 16 64}"
MAX_INFLIGHT="${M8_MAX_INFLIGHT:-64}"
PROMETHEUS_STEP="${M8_PROMETHEUS_STEP:-15}"
gateway_url="${M8_GATEWAY_URL:-}"
first_path="${M8_PAIR_ORDER:-direct}"

if [[ -n "$gateway_url" ]]; then
  : "${M8_INTERACTIVE_API_KEY:?Export M8_INTERACTIVE_API_KEY for matched runs}"
  : "${M8_BATCH_API_KEY:?Export M8_BATCH_API_KEY for the two-tenant smoke check}"
  if [[ "$M8_INTERACTIVE_API_KEY" == "$M8_BATCH_API_KEY" || "$gateway_url" == "$M8_BASE_URL" ]]; then
    echo "Matched runs require distinct tenant keys and distinct endpoint URLs." >&2
    exit 2
  fi
  if [[ "$first_path" != direct && "$first_path" != gateway ]]; then
    echo "Set M8_PAIR_ORDER to direct or gateway." >&2
    exit 2
  fi
fi

mkdir -p "$RUN_DIR"
bash "$ROOT/hack/capture-m8-env.sh" "$RUN_DIR/environment.txt"
{
  printf 'duration_seconds: %s\n' "$DURATION"
  printf 'warmup_requests_per_window: %s\n' "$WARMUP"
  printf 'max_tokens: %s\n' "$MAX_TOKENS"
  printf 'closed_concurrency: %s\n' "$CLOSED_LEVELS"
  printf 'open_arrival_rates_per_second: %s\n' "$OPEN_RATES"
  printf 'open_max_inflight: %s\n' "$MAX_INFLIGHT"
  printf 'direct_endpoint: %s\n' "$M8_BASE_URL"
  printf 'gateway_endpoint: %s\n' "${gateway_url:-not-configured}"
  printf 'first_path: %s\n' "$first_path"
  printf 'model: %s\n' "$M8_MODEL"
  printf 'prometheus_step: %s\n' "$PROMETHEUS_STEP"
} > "$RUN_DIR/benchmark-config.txt"
printf '%s\n' "$RUN_DIR" > "$ROOT/experiments/m8-cloud-gpu/raw/.latest-run"
: > "$RUN_DIR/summary.txt"
printf 'path\tmode\tlevel\tprocess_start_epoch\tprocess_end_epoch\tcsv\n' > "$RUN_DIR/load-windows.tsv"

smoke() {
  local label="$1" url="$2" expected="$3"
  printf 'Smoke check %s: ' "$label"
  python3 hack/m8-benchmark.py --url "$url" --mode smoke --expect-status "$expected" --max-tokens 8 --timeout 30
}

if [[ -n "$gateway_url" ]]; then
  {
    smoke direct "$M8_BASE_URL" 200
    M8_API_KEY= smoke anonymous "$gateway_url" 401
    M8_API_KEY="$M8_INTERACTIVE_API_KEY" smoke interactive-team "$gateway_url" 200
    M8_API_KEY="$M8_BATCH_API_KEY" smoke batch-team "$gateway_url" 200
  } 2>&1 | tee "$RUN_DIR/gateway-smoke.txt"
fi

run_window() {
  local path="$1" mode="$2" level="$3" url="$M8_BASE_URL" api_key="${M8_API_KEY:-}"
  shift 3
  if [[ "$path" == gateway ]]; then
    url="$gateway_url"
    api_key="$M8_INTERACTIVE_API_KEY"
  fi
  local start end output="$RUN_DIR/$path-$mode-$level.csv"
  start="$(date -u +%s)"
  printf '\nBenchmark path=%s mode=%s level=%s\n' "$path" "$mode" "$level" | tee -a "$RUN_DIR/summary.txt"
  M8_API_KEY="$api_key" python3 hack/m8-benchmark.py --url "$url" --mode "$mode" \
    --duration "$DURATION" --warmup "$WARMUP" --max-tokens "$MAX_TOKENS" --output "$output" "$@" \
    2>&1 | tee -a "$RUN_DIR/summary.txt"
  end="$(date -u +%s)"
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$path" "$mode" "$level" "$start" "$end" "$(basename "$output")" >> "$RUN_DIR/load-windows.tsv"
}

run_pair() {
  if [[ -z "$gateway_url" ]]; then
    run_window direct "$@"
  elif [[ "$first_path" == direct ]]; then
    run_window direct "$@"
    run_window gateway "$@"
    first_path=gateway
  else
    run_window gateway "$@"
    run_window direct "$@"
    first_path=direct
  fi
}

gpu_metric_args=()
if [[ "${M8_REQUIRE_GPU_UTILIZATION:-0}" == 1 ]]; then
  gpu_metric_args=(--require-gpu-utilization)
  : "${M8_PROMETHEUS_URL:?Set M8_PROMETHEUS_URL for GPU utilization preflight}"
  preflight_end="$(date -u +%s)"
  python3 hack/capture-m8-prometheus.py --url "$M8_PROMETHEUS_URL" \
    --start "$((preflight_end - 90))" --end "$preflight_end" --step "$PROMETHEUS_STEP" \
    "${gpu_metric_args[@]}" --output "$RUN_DIR/prometheus-preflight.json"
fi

START_EPOCH="$(date -u +%s)"
printf 'suite_started_epoch: %s\n' "$START_EPOCH" >> "$RUN_DIR/benchmark-config.txt"
read -r -a closed_levels <<<"$CLOSED_LEVELS"
for concurrency in "${closed_levels[@]}"; do
  run_pair closed "$concurrency" --concurrency "$concurrency"
done
read -r -a open_rates <<<"$OPEN_RATES"
for rate in "${open_rates[@]}"; do
  run_pair open "$rate" --rate "$rate" --max-inflight "$MAX_INFLIGHT"
done
END_EPOCH="$(date -u +%s)"
printf 'suite_finished_epoch: %s\n' "$END_EPOCH" >> "$RUN_DIR/benchmark-config.txt"
if [[ -n "${M8_PROMETHEUS_URL:-}" ]]; then
  python3 hack/capture-m8-prometheus.py --url "$M8_PROMETHEUS_URL" --start "$START_EPOCH" --end "$END_EPOCH" --step "$PROMETHEUS_STEP" "${gpu_metric_args[@]}" --output "$RUN_DIR/vllm-prometheus-range.json" 2>&1 | tee -a "$RUN_DIR/summary.txt"
else
  printf 'Prometheus series not captured. Set M8_PROMETHEUS_URL and rerun the suite.\n' | tee "$RUN_DIR/prometheus-capture.txt" | tee -a "$RUN_DIR/summary.txt"
fi
echo "M8 benchmark suite complete: $RUN_DIR"
echo "Run make m8-collect M8_RUN_DIR='$RUN_DIR' to archive the evidence."
