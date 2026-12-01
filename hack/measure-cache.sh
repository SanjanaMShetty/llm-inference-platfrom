#!/usr/bin/env bash
# Measurements for the model cache on the kind cluster.
#
#   hack/measure-cache.sh coldwarm [runs]    cold start vs warm start, with and without a shared cache
#   hack/measure-cache.sh throughput [runs]  how fast the cache volume is populated
#
# The operator must be running and the fakebackend and preloader images loaded into
# kind. Output is CSV (size,run,mode,metric,value) followed by a summary table.
#
# Settings (environment):
#   SIZES=512Mi 2Gi        weight sizes for coldwarm
#   RATE=64Mi              per-pod synthetic download rate for coldwarm (bytes/s)
#   REPLICAS=3             replica count to scale to
#   PVC_SIZE=8Gi           claim size (must exceed the weight size)
#   THROUGHPUT_SIZE=1Gi    weight size for throughput
#   STORAGE_CLASS=         storage class for the persistent cache (default: the cluster default)
#
# Caveats worth stating next to any number you publish:
#  * Kubernetes timestamps and the 5 s probe periods quantize wall-clock times, so the
#    wall-clock columns carry several seconds of noise. The preloader's own durations
#    (preload_ms, download_ms) are precise.
#  * Each pod's synthetic download is throttled independently; a real origin would
#    share bandwidth between replicas.
#  * The synthetic source hashes its generated data to build a manifest. That time is
#    reported separately (manifest_ms) and is part of a cold preload_ms.
set -euo pipefail

MODE="${1:-}"
RUNS="${2:-3}"
CLUSTER_NAME="${CLUSTER_NAME:-llm-platform}"
CTX="kind-${CLUSTER_NAME}"
NS="${MEASURE_NAMESPACE:-m2-measure}"
RES="inferenceservices.inference.llmplatform.dev"
K=(kubectl --context "$CTX")

SIZES="${SIZES:-512Mi 2Gi}"
RATE="${RATE:-64Mi}"
REPLICAS="${REPLICAS:-3}"
PVC_SIZE="${PVC_SIZE:-8Gi}"
THROUGHPUT_SIZE="${THROUGHPUT_SIZE:-1Gi}"
STORAGE_CLASS="${STORAGE_CLASS:-}"

out="$(mktemp)"
trap 'rm -f "$out"; "${K[@]}" delete namespace "$NS" --wait=false >/dev/null 2>&1 || true' EXIT

now() { python3 -c 'import time; print(time.time())' 2>/dev/null || date +%s.%N; }
diff_s() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.2f", b - a }'; }
emit() { echo "$1,$2,$3,$4,$5" | tee -a "$out"; }

pods_of() {
  "${K[@]}" -n "$NS" get pods -l "llm-platform.io/inference-service=$1" --no-headers \
    -o custom-columns=NAME:.metadata.name,DELETED:.metadata.deletionTimestamp | awk '$2 == "<none>" {print $1}'
}
preload_line() { "${K[@]}" -n "$NS" logs "$1" -c model-preloader 2>/dev/null | grep -F '"msg":"preload complete"' | tail -n 1; }
jnum() { grep -o "\"$2\":[0-9]*" <<<"$1" | head -n 1 | cut -d: -f2; }

apply_cached() { # name replicas persistence size rate storageClass
  local rate_line="" sc_line=""
  if [ -n "${5:-}" ]; then rate_line="        rate: $5"; fi
  if [ -n "${6:-}" ]; then sc_line="    storageClassName: $6"; fi
  cat <<YAML | "${K[@]}" -n "$NS" apply -f - >/dev/null
apiVersion: inference.llmplatform.dev/v1alpha1
kind: InferenceService
metadata:
  name: $1
spec:
  model: m2-$1
  backend: fake
  image: fakebackend:dev
  weightLoadTimeSeconds: 30
  autoscaling:
    minReplicas: $2
    maxReplicas: 8
  modelCache:
    size: $PVC_SIZE
    persistence: $3
${sc_line}
    source:
      synthetic:
        size: $4
        files: 4
${rate_line}
YAML
}

wait_jsonpath() { # name jsonpath want timeout
  "${K[@]}" -n "$NS" wait --for=jsonpath="$2"="$3" "$RES/$1" --timeout="${4}s" >/dev/null
}

teardown() { # name
  "${K[@]}" -n "$NS" delete "$RES" "$1" --wait >/dev/null
  "${K[@]}" -n "$NS" wait --for=delete "deployment/$1" --timeout=180s >/dev/null 2>&1 || true
  "${K[@]}" -n "$NS" wait --for=delete "pvc/$1-model-cache" --timeout=180s >/dev/null 2>&1 || true
}

summarize() { # file
  awk -F, '
    NR > 1 {
      k = $1 "|" $3 "|" $4
      n[k]++
      v[k, n[k]] = $5 + 0
    }
    END {
      for (k in n) {
        c = n[k]
        split("", a)
        for (i = 1; i <= c; i++) a[i] = v[k, i]
        for (i = 2; i <= c; i++) { x = a[i]; j = i - 1; while (j >= 1 && a[j] > x) { a[j + 1] = a[j]; j-- } a[j + 1] = x }
        med = (c % 2) ? a[(c + 1) / 2] : (a[c / 2] + a[c / 2 + 1]) / 2
        split(k, p, "|")
        printf "%-8s %-22s %-24s n=%d median=%.2f min=%.2f max=%.2f\n", p[1], p[2], p[3], c, med, a[1], a[c]
      }
    }' "$1" | sort
}

"${K[@]}" get crd "$RES" >/dev/null 2>&1 || { echo "the CRD is not installed: run 'make install-crds'" >&2; exit 1; }
"${K[@]}" create namespace "$NS" --dry-run=client -o yaml | "${K[@]}" apply -f - >/dev/null
echo "size,run,mode,metric,value" | tee "$out"

case "$MODE" in
coldwarm)
  for size in $SIZES; do
    for run in $(seq 1 "$RUNS"); do
      tag="$(echo "$size" | tr 'A-Z' 'a-z')"
      for persistence in Persistent Ephemeral; do
        mode="$(echo "$persistence" | tr 'A-Z' 'a-z')"
        name="cw-${tag}-${run}-${mode:0:1}"

        t0="$(now)"
        apply_cached "$name" 1 "$persistence" "$size" "$RATE" ""
        wait_jsonpath "$name" '{.status.phase}' Ready 600
        t1="$(now)"
        emit "$size" "$run" "$mode" "cold_ready_s" "$(diff_s "$t0" "$t1")"

        first="$(pods_of "$name" | head -n 1)"
        line="$(preload_line "$first")"
        emit "$size" "$run" "$mode" "cold_preload_ms" "$(jnum "$line" durationMs)"
        emit "$size" "$run" "$mode" "cold_download_ms" "$(jnum "$line" downloadMs)"
        emit "$size" "$run" "$mode" "cold_manifest_ms" "$(jnum "$line" manifestMs)"

        t2="$(now)"
        "${K[@]}" -n "$NS" scale "deployment/$name" --replicas="$REPLICAS" >/dev/null
        wait_jsonpath "$name" '{.status.readyReplicas}' "$REPLICAS" 900
        t3="$(now)"
        emit "$size" "$run" "$mode" "scale_to_${REPLICAS}_s" "$(diff_s "$t2" "$t3")"

        # The pods added by the scale-out: how long their preload took, and how much they fetched.
        sum_ms=0
        sum_bytes=0
        added=0
        for p in $(pods_of "$name"); do
          [ "$p" = "$first" ] && continue
          l="$(preload_line "$p")"
          sum_ms=$((sum_ms + $(jnum "$l" durationMs)))
          sum_bytes=$((sum_bytes + $(jnum "$l" bytesDownloaded)))
          added=$((added + 1))
        done
        if [ "$added" -gt 0 ]; then
          emit "$size" "$run" "$mode" "added_pod_preload_ms_mean" "$((sum_ms / added))"
          emit "$size" "$run" "$mode" "added_pods_bytes_downloaded" "$sum_bytes"
        fi
        teardown "$name"
      done
    done
  done
  ;;

throughput)
  for run in $(seq 1 "$RUNS"); do
    for persistence in Persistent Ephemeral; do
      mode="$(echo "$persistence" | tr 'A-Z' 'a-z')"
      sc=""
      label="$mode"
      if [ "$persistence" = "Persistent" ] && [ -n "$STORAGE_CLASS" ]; then
        sc="$STORAGE_CLASS"
        label="${mode}[${STORAGE_CLASS}]"
      fi
      name="tp-${run}-${mode:0:1}"
      apply_cached "$name" 1 "$persistence" "$THROUGHPUT_SIZE" "" "$sc"
      wait_jsonpath "$name" '{.status.phase}' Ready 600
      line="$(preload_line "$(pods_of "$name" | head -n 1)")"
      bytes="$(jnum "$line" bytesDownloaded)"
      dl_ms="$(jnum "$line" downloadMs)"
      emit "-" "$run" "$label" "populate_MiB_per_s" "$(awk -v b="$bytes" -v ms="$dl_ms" 'BEGIN { printf "%.1f", (b / 1048576) / (ms / 1000) }')"
      emit "-" "$run" "$label" "download_ms" "$dl_ms"
      emit "-" "$run" "$label" "manifest_ms" "$(jnum "$line" manifestMs)"
      teardown "$name"
    done
  done
  ;;

*)
  echo "usage: $0 coldwarm|throughput [runs]" >&2
  exit 2
  ;;
esac

echo
echo "summary (seconds for *_s and *_ready_s, milliseconds for *_ms, MiB/s for populate):"
summarize "$out"
