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

  # The Resource Groups Tagging API can return deleted EC2 IDs briefly. Verify
  # those IDs against EC2 itself so stale tag-index entries do not fail teardown.
  live_remaining='[]'
  while IFS= read -r arn; do
    id="$(awk -F/ '{print $NF}' <<<"$arn")"
    state=""
    case "$arn" in
      arn:aws:ec2:*:instance/*)
        state="$(aws ec2 describe-instances --region "$region" --instance-ids "$id" \
          --query 'Reservations[].Instances[].State.Name' --output text 2>/dev/null || true)"
        [[ "$state" == terminated || "$state" == shutting-down || -z "$state" || "$state" == None ]] && continue
        ;;
      arn:aws:ec2:*:volume/*)
        state="$(aws ec2 describe-volumes --region "$region" --volume-ids "$id" \
          --query 'Volumes[].State' --output text 2>/dev/null || true)"
        [[ -z "$state" || "$state" == None ]] && continue
        ;;
      arn:aws:ec2:*:natgateway/*)
        state="$(aws ec2 describe-nat-gateways --region "$region" --nat-gateway-ids "$id" \
          --query 'NatGateways[].State' --output text 2>/dev/null || true)"
        [[ -z "$state" || "$state" == deleted || "$state" == None ]] && continue
        ;;
      *) ;;
    esac
    live_remaining="$(jq -cn --argjson old "$live_remaining" --arg arn "$arn" '$old + [$arn] | unique')"
  done < <(jq -r '.[]' <<<"$remaining")
  remaining="$live_remaining"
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
