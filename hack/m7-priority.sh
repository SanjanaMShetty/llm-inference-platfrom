#!/usr/bin/env bash
set -Eeuo pipefail

PROXY_URL="${M7_PROXY_URL:-http://127.0.0.1:8081}"
LOW_REQUESTS="${M7_LOW_REQUESTS:-6}"
LOW_TTL="${M7_LOW_TTL:-400ms}"
HIGH_TTL="${M7_HIGH_TTL:-10s}"
RESULTS="$(mktemp)"
trap 'rm -f "$RESULTS"' EXIT

BODY='{"model":"fake-llm","stream":false,"max_tokens":24,"messages":[{"role":"user","content":"m7 priority ordering probe"}]}'

request() {
	local objective="$1" tenant="$2" ttl="$3" label="$4"
	local code started finished
	started="$(date +%s%3N)"
	if ! code="$(curl --silent --show-error --output /dev/null --max-time 30 \
		--write-out '%{http_code}' \
		-H 'content-type: application/json' \
		-H "x-llm-d-inference-objective: $objective" \
		-H "x-llm-d-inference-fairness-id: $tenant" \
		-H "x-llm-d-inference-ttl: $ttl" \
		--data "$BODY" "$PROXY_URL/v1/chat/completions")"; then
		code=000
	fi
	finished="$(date +%s%3N)"
	printf '%s %s %s %s\n' "$finished" "$code" "$label" "$((finished-started))" >>"$RESULTS"
}

for ((i=1; i<=LOW_REQUESTS; i++)); do
	request batch tenant-b "$LOW_TTL" "low-$i" &
done
# Let the first low-priority request occupy the single fake-backend slot and
# let the remaining low-priority requests enter the EPP queue.
sleep 0.2
request interactive tenant-a "$HIGH_TTL" high &
wait

echo 'Completion time (ms), HTTP status, request, elapsed (ms):'
sort -n "$RESULTS"

high_line="$(awk '$3 == "high" { print; exit }' "$RESULTS")"
if [[ -z "$high_line" || "$(awk '{print $2}' <<<"$high_line")" != 200 ]]; then
	echo 'M7 failed: high-priority request did not complete successfully' >&2
	exit 1
fi
high_finished="$(awk '{print $1}' <<<"$high_line")"
early_low_successes="$(awk -v high="$high_finished" '$3 ~ /^low-/ && $2 == 200 && $1 < high { n++ } END { print n+0 }' "$RESULTS")"
if (( early_low_successes > 1 )); then
	echo 'M7 failed: queued low-priority requests completed before the high-priority request' >&2
	exit 1
fi
low_rejections="$(awk '$3 ~ /^low-/ && ($2 == 429 || $2 == 504 || $2 == 000) { n++ } END { print n+0 }' "$RESULTS")"
if (( low_rejections == 0 )); then
	echo 'M7 failed: no low-priority request reached its wait budget under saturation' >&2
	exit 1
fi
echo "M7 priority flow-control passed: high request HTTP 200; $low_rejections low-priority requests hit their wait budget."
