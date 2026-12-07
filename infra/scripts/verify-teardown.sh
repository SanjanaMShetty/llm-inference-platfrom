#!/usr/bin/env bash
# Fail if tagged M8 evidence resources remain after Terraform destroy.
set -Eeuo pipefail

AWS_REGION="${AWS_REGION:-us-east-1}"
PROJECT_TAG="${PROJECT_TAG:-llm-inference-platform}"
ENVIRONMENT_TAG="${ENVIRONMENT_TAG:-evidence}"
POLL_ATTEMPTS="${TEARDOWN_POLL_ATTEMPTS:-6}"
POLL_SECONDS="${TEARDOWN_POLL_SECONDS:-15}"
command -v aws >/dev/null || { echo "aws CLI is required" >&2; exit 1; }
command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

regions=("$AWS_REGION")
if [[ "$AWS_REGION" != "us-east-1" ]]; then
  regions+=(us-east-1)
fi

for ((attempt = 1; attempt <= POLL_ATTEMPTS; attempt++)); do
  remaining='[]'
  for region in "${regions[@]}"; do
    resources="$(aws resourcegroupstaggingapi get-resources \
      --region "$region" \
      --tag-filters "Key=Project,Values=$PROJECT_TAG" "Key=Environment,Values=$ENVIRONMENT_TAG" \
      --query 'ResourceTagMappingList[].ResourceARN' \
      --output json)"
    remaining="$(jq -cn --argjson old "$remaining" --argjson new "$resources" '$old + $new | unique')"
  done

  count="$(jq 'length' <<<"$remaining")"
  if (( count == 0 )); then
    echo "Teardown verified: no tagged $PROJECT_TAG/$ENVIRONMENT_TAG resources remain in ${regions[*]}."
    echo "The separately tagged Terraform state bucket is intentionally retained."
    exit 0
  fi

  if (( attempt < POLL_ATTEMPTS )); then
    echo "Attempt $attempt/$POLL_ATTEMPTS: $count tagged resources still appear; waiting for AWS cleanup/tag APIs."
    sleep "$POLL_SECONDS"
  fi
done

echo "Teardown verification failed: tagged evidence resources remain:" >&2
jq -r '.[]' <<<"$remaining" >&2
exit 1
