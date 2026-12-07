#!/usr/bin/env bash
set -euo pipefail

DIRECT_URL="${DIRECT_URL:-http://127.0.0.1:18000/v1/chat/completions}"
GATEWAY_URL="${GATEWAY_URL:-http://127.0.0.1:18080/v1/chat/completions}"
API_KEY="${M5_API_KEY:-benchmark-api-key-0123456789}"
RATE="${RATE:-20/s}"
DURATION="${DURATION:-5s}"
OUT="${OUT:-experiments/m5-gateway-validation/raw}"
mkdir -p "$OUT"
target_dir="$(mktemp -d)"
trap 'rm -f "$target_dir/direct.targets" "$target_dir/gateway.targets"; rmdir "$target_dir"' EXIT

cat > "$OUT/request.json" <<'JSON'
{"model":"fake-llm","messages":[{"role":"user","content":"benchmark request"}],"stream":true,"max_tokens":8,"gateway_requirements":{"classification":1,"latencyBudgetMs":1000,"capabilities":["chat","streaming"]}}
JSON

make_target() {
  local path="$1" url="$2" auth="${3:-}"
  {
    printf 'POST %s\n' "$url"
    printf 'Content-Type: application/json\n'
    if [[ -n "$auth" ]]; then printf 'Authorization: Bearer %s\n' "$auth"; fi
    printf '@%s/request.json\n\n' "$OUT"
  } > "$path"
}
make_target "$target_dir/direct.targets" "$DIRECT_URL"
make_target "$target_dir/gateway.targets" "$GATEWAY_URL" "$API_KEY"

run_one() {
  local label="$1" target="$2"
  vegeta attack -rate="$RATE" -duration="$DURATION" -timeout=15s -targets="$target" > "$OUT/$label.bin"
  vegeta report -type=json "$OUT/$label.bin" > "$OUT/$label.json"
}

# Alternate order to reduce warm-up and ordering bias.
run_one direct-1 "$target_dir/direct.targets"
run_one gateway-1 "$target_dir/gateway.targets"
run_one gateway-2 "$target_dir/gateway.targets"
run_one direct-2 "$target_dir/direct.targets"
run_one direct-3 "$target_dir/direct.targets"
run_one gateway-3 "$target_dir/gateway.targets"

python3 - "$OUT" <<'PY'
import csv, json, pathlib, sys
out=pathlib.Path(sys.argv[1])
with (out/'latency-summary.csv').open('w', newline='') as f:
    w=csv.writer(f)
    w.writerow(['run','requests','success_rate','p50_ms','p95_ms','p99_ms','mean_ms','throughput_rps'])
    for p in sorted([*out.glob('direct-*.json'), *out.glob('gateway-*.json')]):
        d=json.loads(p.read_text())
        lat=d['latencies']
        w.writerow([p.stem,d['requests'],d['success'],round(lat['50th']/1e6,3),round(lat['95th']/1e6,3),round(lat['99th']/1e6,3),round(lat['mean']/1e6,3),round(d['throughput'],2)])
print((out/'latency-summary.csv').read_text(),end='')
PY
