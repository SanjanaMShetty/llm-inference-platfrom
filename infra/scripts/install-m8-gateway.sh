#!/usr/bin/env bash
# Install the authenticated benchmark path after demo-vllm is Ready.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TF_DIR="$ROOT/infra/terraform/envs/evidence"
: "${KUBE_CONTEXT:?Set KUBE_CONTEXT to the M8 EKS context}"
: "${IMAGE_TAG:?Set IMAGE_TAG to the published image tag}"
: "${M8_INTERACTIVE_API_KEY:?Export a random interactive-team key}"
: "${M8_BATCH_API_KEY:?Export a random batch-team key}"
: "${M8_GATEWAY_SECRET:?Export the random gateway salt secret}"
: "${M8_REDIS_PASSWORD:?Export a random Redis password}"

for value in "$M8_INTERACTIVE_API_KEY" "$M8_BATCH_API_KEY" "$M8_GATEWAY_SECRET" "$M8_REDIS_PASSWORD"; do
  if [[ ! "$value" =~ ^[0-9a-fA-F]{64}$ ]]; then
    echo "Use a distinct 64-character hex value for all four credentials (openssl rand -hex 32)." >&2
    exit 2
  fi
done
if [[ "$(printf '%s\n' "$M8_INTERACTIVE_API_KEY" "$M8_BATCH_API_KEY" "$M8_GATEWAY_SECRET" "$M8_REDIS_PASSWORD" | sort -u | wc -l)" -ne 4 ]]; then
  echo "The two API keys, gateway secret and Redis password must be distinct." >&2
  exit 2
fi

kube=(kubectl --context "$KUBE_CONTEXT" -n m8)
gateway_repo="$(terraform -chdir="$TF_DIR" output -raw gateway_image_repository)"
stack_endpoint="$(terraform -chdir="$TF_DIR" output -raw cluster_endpoint)"
context_endpoint="$(kubectl --context "$KUBE_CONTEXT" config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
if [[ "$stack_endpoint" != "$context_endpoint" ]]; then
  echo "Selected context does not match the M8 Terraform cluster." >&2
  exit 2
fi
"${kube[@]}" wait --for=jsonpath='{.status.conditions[?(@.type=="PriorityApplied")].status}'=True \
  inferenceservice/demo-vllm --timeout=120s
"${kube[@]}" wait --for=condition=Available deployment/demo-vllm --timeout=180s
service="$("${kube[@]}" get inferenceservice demo-vllm -o json)"
model="$(jq -er '.spec.model | strings | select(length > 0)' <<<"$service")"
generation="$(jq -er '.metadata.generation | numbers | tostring' <<<"$service")"
case "$(jq -er '.spec.classification' <<<"$service")" in
  Public) classification=1 ;;
  Internal) classification=2 ;;
  Restricted) classification=3 ;;
  *) echo "InferenceService/demo-vllm has an unknown classification." >&2; exit 2 ;;
esac

# Server-side apply avoids retaining the Secret in a client-side last-applied annotation.
{
  printf 'GATEWAY_API_KEYS=interactive-team=%s,batch-team=%s\n' "$M8_INTERACTIVE_API_KEY" "$M8_BATCH_API_KEY"
  printf 'GATEWAY_SECRET=%s\nREDIS_PASSWORD=%s\n' "$M8_GATEWAY_SECRET" "$M8_REDIS_PASSWORD"
} | "${kube[@]}" create secret generic m8-gateway-secrets --from-env-file=/dev/stdin --dry-run=client -o yaml |
  "${kube[@]}" apply --server-side -f -

jq --arg model "$model" --arg generation "$generation" --argjson classification "$classification" '
  .tenants[] |= (.allowedModels = [$model] | .maxClassification = ([.maxClassification, $classification] | min)) |
  .backends[0] += {model: $model, identity: $model, generation: $generation, classification: $classification}
' "$ROOT/deploy/m8/gateway-config.json" |
  "${kube[@]}" create configmap m8-gateway-config --from-file=gateway.json=/dev/stdin --dry-run=client -o yaml |
  "${kube[@]}" apply --server-side -f -

"${kube[@]}" apply --server-side -f "$ROOT/deploy/m8/gateway-support.yaml"
"${kube[@]}" set image --local -f "$ROOT/deploy/m8/gateway.yaml" "gateway=$gateway_repo:$IMAGE_TAG" -o yaml |
  "${kube[@]}" apply --server-side -f -
# Pods read credential env vars and the config file at startup. Restart on reruns to pick up changes.
"${kube[@]}" rollout restart deployment/m8-redis deployment/m8-llm-gateway
"${kube[@]}" rollout status deployment/m8-redis --timeout=180s
"${kube[@]}" rollout status deployment/m8-llm-gateway --timeout=180s
echo "M8 gateway ready at service/m8-llm-gateway:8080. Run the two-tenant smoke check before benchmarking."
