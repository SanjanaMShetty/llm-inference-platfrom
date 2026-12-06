#!/usr/bin/env bash
set -Eeuo pipefail

PROXY_URL="${M7_PROXY_URL:-http://127.0.0.1:8081}"
REQUESTS_PER_TENANT="${M7_FAIRNESS_REQUESTS:-4}"
RESULTS="$(mktemp)"
trap 'rm -f "$RESULTS"' EXIT
BODY='{"model":"fake-llm","stream":false,"max_tokens":8,"messages":[{"role":"user","content":"m7 equal-priority fairness probe"}]}'

request() {
	local tenant="$1" index="$2" started finished code
	started="$(date +%s%3N)"
	if ! code="$(curl --silent --show-error --output /dev/null --max-time 45 \
		--write-out '%{http_code}' \
		-H 'content-type: application/json' \
		-H 'x-llm-d-inference-objective: batch' \
		-H "x-llm-d-inference-fairness-id: $tenant" \
		-H 'x-llm-d-inference-ttl: 30s' \
		--data "$BODY" "$PROXY_URL/v1/chat/completions")"; then
		code=000
	fi
	finished="$(date +%s%3N)"
	printf '%s %s %s-%s %s\n' "$finished" "$code" "$tenant" "$index" "$((finished-started))" >>"$RESULTS"
}

for ((i=1; i<=REQUESTS_PER_TENANT; i++)); do
	request tenant-a "$i" &
	request tenant-b "$i" &
done
wait

echo 'Completion time (ms), HTTP status, tenant-request, elapsed (ms):'
sort -n "$RESULTS"
for tenant in tenant-a tenant-b; do
	awk -v tenant="$tenant" -v expected="$REQUESTS_PER_TENANT" '$3 ~ ("^" tenant "-") && $2 == 200 { n++; waits[n]=$4 } END { printf "%s served: %d/%d; p95 client wait: ", tenant, n, expected; if (n == 0) { print "n/a"; exit }; for (i=1; i<=n; i++) for (j=i+1; j<=n; j++) if (waits[j]<waits[i]) { t=waits[i]; waits[i]=waits[j]; waits[j]=t }; idx=int((n*95+99)/100); print waits[idx] "ms" }' "$RESULTS"
done
