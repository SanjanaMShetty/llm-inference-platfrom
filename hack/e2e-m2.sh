#!/usr/bin/env bash
# End-to-end check of the model cache on the kind cluster.
#
# Prerequisites:
#   make cluster load-image preloader-load install-crds
#   the operator running: `make run-operator` in another terminal, or `make operator-deploy`
#
# The kind cluster must have a default StorageClass (kind ships one) and a single
# schedulable node, so a ReadWriteOnce claim can be shared by all replicas.
#
# Requires: kubectl, curl.
set -euo pipefail

CLUSTER_NAME="${CLUSTER_NAME:-llm-platform}"
CTX="kind-${CLUSTER_NAME}"
NS="${E2E_NAMESPACE:-m2-e2e}"
RES="inferenceservices.inference.llmplatform.dev"
PRELOADER_IMAGE="${PRELOADER_IMAGE:-llm-platform-preloader:dev}"
K=(kubectl --context "$CTX")

SIZE_BYTES=268435456 # 256Mi, the synthetic size used below
FILE_BYTES=67108864  # each of its 4 files

pass() { echo "ok   $*"; }
fail() { echo "FAIL $*" >&2; exit 1; }
cleanup() {
  if [ -z "${E2E_KEEP:-}" ]; then
    "${K[@]}" delete namespace "$NS" --wait=false >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

isvc_get() { "${K[@]}" -n "$NS" get "$RES" "$1" -o jsonpath="$2" 2>/dev/null || true; }
cache_reason() { isvc_get "$1" '{.status.conditions[?(@.type=="ModelCacheReady")].reason}'; }

wait_for() { # name jsonpath want [timeout_seconds]
  local name=$1 path=$2 want=$3 timeout=${4:-180} elapsed=0
  while [ "$elapsed" -lt "$timeout" ]; do
    if [ "$(isvc_get "$name" "$path")" = "$want" ]; then return 0; fi
    sleep 2
    elapsed=$((elapsed + 2))
  done
  fail "$name: $path is '$(isvc_get "$name" "$path")', wanted '$want' after ${timeout}s (cache: $(cache_reason "$name"))"
}

apply_cached() { # name replicas persistence verify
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
    maxReplicas: 6
  modelCache:
    size: 1Gi
    persistence: $3
    verify: $4
    source:
      synthetic:
        size: 256Mi
        rate: 64Mi
        files: 4
YAML
}

# Live pods only: pods that are shutting down after a delete or a rollout are skipped.
pods_of() {
  "${K[@]}" -n "$NS" get pods -l "llm-platform.io/inference-service=$1" --no-headers \
    -o custom-columns=NAME:.metadata.name,DELETED:.metadata.deletionTimestamp | awk '$2 == "<none>" {print $1}'
}
preload_line() { "${K[@]}" -n "$NS" logs "$1" -c model-preloader 2>/dev/null | grep -F '"msg":"preload complete"' | tail -n 1; }
jnum() { grep -o "\"$2\":[0-9]*" <<<"$1" | head -n 1 | cut -d: -f2; }
jstr() { grep -o "\"$2\":\"[^\"]*\"" <<<"$1" | head -n 1 | cut -d: -f2 | tr -d '"'; }

# Run the preloader image as a one-off pod on the cache volume, on the same node as
# a serving pod (a ReadWriteOnce claim is attached to one node). Returns 0 if the
# command succeeded.
run_cache_pod() { # podname isvc args...
  local name=$1 isvc=$2
  shift 2
  local first node args_yaml=""
  first="$(pods_of "$isvc" | head -n 1)"
  node="$("${K[@]}" -n "$NS" get pod "$first" -o jsonpath='{.spec.nodeName}')"
  for a in "$@"; do args_yaml+="\"$a\", "; done
  args_yaml="[${args_yaml%, }]"
  "${K[@]}" -n "$NS" delete pod "$name" --ignore-not-found --wait >/dev/null
  cat <<YAML | "${K[@]}" -n "$NS" apply -f - >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: $name
spec:
  restartPolicy: Never
  nodeName: $node
  securityContext: {runAsUser: 65532, fsGroup: 65532}
  containers:
  - name: tool
    image: $PRELOADER_IMAGE
    imagePullPolicy: IfNotPresent
    args: $args_yaml
    volumeMounts: [{name: cache, mountPath: /models}]
  volumes:
  - name: cache
    persistentVolumeClaim: {claimName: ${isvc}-model-cache}
YAML
  local phase="" elapsed=0
  while [ "$elapsed" -lt 90 ]; do
    phase="$("${K[@]}" -n "$NS" get pod "$name" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
    if [ "$phase" = "Succeeded" ] || [ "$phase" = "Failed" ]; then break; fi
    sleep 1
    elapsed=$((elapsed + 1))
  done
  "${K[@]}" -n "$NS" logs "$name" 2>/dev/null | tail -n 2 | sed 's/^/       /' || true
  "${K[@]}" -n "$NS" delete pod "$name" --wait=false >/dev/null 2>&1 || true
  [ "$phase" = "Succeeded" ]
}

# ---- preflight ---------------------------------------------------------------
has_cache="$("${K[@]}" get crd "$RES" -o jsonpath='{.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.modelCache.type}' 2>/dev/null || true)"
[ "$has_cache" = "object" ] || fail "the installed CRD has no modelCache field: run 'make install-crds'"
default_sc="$("${K[@]}" get sc -o jsonpath='{.items[?(@.metadata.annotations.storageclass\.kubernetes\.io/is-default-class=="true")].metadata.name}' 2>/dev/null || true)"
[ -n "$default_sc" ] || echo "warn no default StorageClass: persistent caches will stay Pending"
echo "info default storage class: ${default_sc:-none}"
if command -v docker >/dev/null 2>&1; then
  docker exec "${CLUSTER_NAME}-control-plane" crictl images 2>/dev/null | grep -q llm-platform-preloader \
    || echo "warn the preloader image may not be loaded into kind: run 'make preloader-load'"
fi
"${K[@]}" create namespace "$NS" --dry-run=client -o yaml | "${K[@]}" apply -f - >/dev/null

# ---- 1. admission ------------------------------------------------------------
echo "== admission (server-side dry run; the operator is not involved)"
for f in config/samples/invalid-m2/*.yaml; do
  if out="$("${K[@]}" apply --dry-run=server -f "$f" 2>&1)"; then fail "$f was accepted but must be rejected"; fi
  pass "rejected $(basename "$f"): $(echo "$out" | head -n 1 | cut -c1-160)"
done
"${K[@]}" apply --dry-run=server -f config/samples/inferenceservice_cached.yaml >/dev/null || fail "the cached sample should be accepted"
pass "accepted inferenceservice_cached.yaml"

# ---- 2. cold start -----------------------------------------------------------
echo "== cold start: the first pod downloads, the condition walks Empty -> Populating -> Ready"
apply_cached cold 1 Persistent Size
seen=""
for _ in $(seq 1 240); do
  r="$(cache_reason cold)"
  if [ -n "$r" ]; then case " $seen " in *" $r "*) ;; *) seen="$seen $r" ;; esac; fi
  if [ "$r" = "Ready" ]; then break; fi
  sleep 1
done
echo "     cache states observed:${seen}"
wait_for cold '{.status.conditions[?(@.type=="ModelCacheReady")].status}' True 60
wait_for cold '{.status.phase}' Ready 120
[ "$("${K[@]}" -n "$NS" get pvc cold-model-cache -o jsonpath='{.status.phase}')" = "Bound" ] || fail "the cache claim is not Bound"
line="$(preload_line "$(pods_of cold | awk '{print $1}')")"
[ "$(jstr "$line" outcome)" = "downloaded" ] || fail "first pod outcome: $line"
[ "$(jnum "$line" bytesDownloaded)" = "$SIZE_BYTES" ] || fail "first pod downloaded $(jnum "$line" bytesDownloaded) bytes, want $SIZE_BYTES"
pass "first pod downloaded $SIZE_BYTES bytes in $(jnum "$line" downloadMs) ms (total preload $(jnum "$line" durationMs) ms)"

# ---- 3. warm scale-out -------------------------------------------------------
echo "== warm scale-out: new replicas download nothing"
"${K[@]}" -n "$NS" scale deployment/cold --replicas=3 >/dev/null
wait_for cold '{.status.readyReplicas}' 3 180
downloaded=0
total=0
for p in $(pods_of cold); do
  l="$(preload_line "$p")"
  b="$(jnum "$l" bytesDownloaded)"
  total=$((total + b))
  if [ "$(jstr "$l" outcome)" = "downloaded" ]; then downloaded=$((downloaded + 1)); fi
done
[ "$downloaded" = "1" ] || fail "$downloaded pods downloaded, want exactly 1"
[ "$total" = "$SIZE_BYTES" ] || fail "$total bytes downloaded across 3 pods, want $SIZE_BYTES (one copy)"
pass "3 replicas, one download: $total bytes in total"

# ---- 4. concurrent cold start ------------------------------------------------
echo "== concurrent cold start: three replicas race for an empty cache"
apply_cached race 3 Persistent Size
wait_for race '{.status.readyReplicas}' 3 300
downloaded=0
total=0
for p in $(pods_of race); do
  l="$(preload_line "$p")"
  o="$(jstr "$l" outcome)"
  total=$((total + $(jnum "$l" bytesDownloaded)))
  echo "     $p: $o (lock wait $(jnum "$l" lockWaitMs) ms)"
  case "$o" in
    downloaded) downloaded=$((downloaded + 1)) ;;
    waited | warm) ;;
    *) fail "unexpected outcome '$o' for $p" ;;
  esac
done
[ "$downloaded" = "1" ] || fail "$downloaded pods downloaded, want exactly 1"
[ "$total" = "$SIZE_BYTES" ] || fail "$total bytes downloaded in total, want one copy ($SIZE_BYTES)"
pass "exactly one pod downloaded; the others waited for it"

# ---- 5. truncation is detected and repaired (Size mode) ------------------------
echo "== truncated file: Size mode detects it and re-downloads only that file"
run_cache_pod corrupt-1 cold corrupt --root=/models --model-slug=m2-cold --mode=truncate || fail "could not corrupt the cache"
if run_cache_pod verify-bad cold verify --root=/models --model-slug=m2-cold --verify=size; then fail "verification passed on a truncated cache"; fi
pass "verification fails on the truncated cache"
before="$(pods_of cold)"
first_before="$(echo "$before" | head -n 1)"
[ -n "$first_before" ] || fail "no live cold pod to replace"
"${K[@]}" -n "$NS" delete pod "$first_before" --wait=false >/dev/null
sleep 3
wait_for cold '{.status.readyReplicas}' 3 180
newpod=""
for p in $(pods_of cold); do
  if ! grep -Fxq "$p" <<<"$before"; then
    newpod="$p"
    break
  fi
done
[ -n "$newpod" ] || fail "could not find the replacement pod"
l="$(preload_line "$newpod")"
[ "$(jstr "$l" outcome)" = "repaired" ] || fail "replacement pod outcome: $l"
[ "$(jnum "$l" bytesDownloaded)" = "$FILE_BYTES" ] || fail "repair downloaded $(jnum "$l" bytesDownloaded) bytes, want one file ($FILE_BYTES)"
run_cache_pod verify-good cold verify --root=/models --model-slug=m2-cold --verify=checksum || fail "the cache is not intact after repair"
pass "repaired by $newpod: $FILE_BYTES bytes (one file of four), cache verified"

# ---- 6. a flipped byte needs Checksum mode -------------------------------------
echo "== flipped byte: invisible to Size mode, caught by Checksum mode"
"${K[@]}" -n "$NS" patch "$RES" cold --type merge -p '{"spec":{"modelCache":{"verify":"Checksum"}}}' >/dev/null
"${K[@]}" -n "$NS" rollout status deployment/cold --timeout=300s >/dev/null
wait_for cold '{.status.readyReplicas}' 3 120
for p in $(pods_of cold); do
  l="$(preload_line "$p")"
  [ "$(jstr "$l" outcome)" = "warm" ] || fail "$p: outcome $(jstr "$l" outcome), want warm"
  [ "$(jnum "$l" bytesVerified)" = "$SIZE_BYTES" ] || fail "$p hashed $(jnum "$l" bytesVerified) bytes, want the whole model ($SIZE_BYTES)"
done
pass "after switching to Checksum every warm start re-hashed $SIZE_BYTES bytes (see durationMs in the logs)"

run_cache_pod corrupt-2 cold corrupt --root=/models --model-slug=m2-cold --mode=flip || fail "could not corrupt the cache"
run_cache_pod verify-size cold verify --root=/models --model-slug=m2-cold --verify=size || fail "Size verification should still pass after a flipped byte"
if run_cache_pod verify-sum cold verify --root=/models --model-slug=m2-cold --verify=checksum; then fail "checksum verification passed on a corrupted cache"; fi
pass "a flipped byte passes Size verification and fails Checksum verification"
before="$(pods_of cold)"
first_before="$(echo "$before" | head -n 1)"
[ -n "$first_before" ] || fail "no live cold pod to replace"
"${K[@]}" -n "$NS" delete pod "$first_before" --wait=false >/dev/null
sleep 3
wait_for cold '{.status.readyReplicas}' 3 180
newpod=""
for p in $(pods_of cold); do
  if ! grep -Fxq "$p" <<<"$before"; then
    newpod="$p"
    break
  fi
done
[ -n "$newpod" ] || fail "could not find the replacement pod"
l="$(preload_line "$newpod")"
[ "$(jstr "$l" outcome)" = "repaired" ] || fail "replacement pod outcome: $l"
[ "$(jnum "$l" bytesDownloaded)" = "$FILE_BYTES" ] || fail "repair downloaded $(jnum "$l" bytesDownloaded) bytes, want $FILE_BYTES"
run_cache_pod verify-final cold verify --root=/models --model-slug=m2-cold --verify=checksum || fail "the cache is not intact after repair"
pass "Checksum mode repaired the flipped byte by re-downloading one file"

# ---- 7. ephemeral baseline ---------------------------------------------------
echo "== ephemeral baseline: without a shared cache every replica downloads"
apply_cached eph 1 Ephemeral Size
wait_for eph '{.status.phase}' Ready 240
"${K[@]}" -n "$NS" scale deployment/eph --replicas=2 >/dev/null
wait_for eph '{.status.readyReplicas}' 2 240
for p in $(pods_of eph); do
  l="$(preload_line "$p")"
  [ "$(jstr "$l" outcome)" = "downloaded" ] || fail "$p: outcome $(jstr "$l" outcome), want downloaded"
  [ "$(jnum "$l" bytesDownloaded)" = "$SIZE_BYTES" ] || fail "$p downloaded $(jnum "$l" bytesDownloaded) bytes"
done
if "${K[@]}" -n "$NS" get pvc eph-model-cache >/dev/null 2>&1; then fail "an ephemeral cache must not create a claim"; fi
pass "both ephemeral replicas downloaded $SIZE_BYTES bytes each, and no claim exists"

# ---- 8. removing the cache ---------------------------------------------------
echo "== removing modelCache from a running service"
"${K[@]}" -n "$NS" patch "$RES" race --type json -p '[{"op":"remove","path":"/spec/modelCache"}]' >/dev/null
for _ in $(seq 1 60); do
  init="$("${K[@]}" -n "$NS" get deployment race -o jsonpath='{.spec.template.spec.initContainers[*].name}' 2>/dev/null || true)"
  if [ -z "$init" ]; then break; fi
  sleep 2
done
[ -z "$init" ] || fail "the preloader init container is still in the Deployment: $init"
"${K[@]}" -n "$NS" wait --for=delete pvc/race-model-cache --timeout=300s >/dev/null || fail "the cache claim was not deleted"
wait_for race '{.status.phase}' Ready 180
[ -z "$(cache_reason race)" ] || fail "the ModelCacheReady condition should be gone, got $(cache_reason race)"
pass "the init container, volume and claim are gone and the service is Ready"

# ---- 9. deletion -------------------------------------------------------------
echo "== deletion"
"${K[@]}" -n "$NS" delete "$RES" cold >/dev/null
"${K[@]}" -n "$NS" wait --for=delete pvc/cold-model-cache --timeout=300s >/dev/null || fail "the claim was not garbage collected"
pass "deleting the InferenceService removed its cache claim"

echo "E2E M2 OK"
