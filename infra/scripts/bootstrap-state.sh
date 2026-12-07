#!/usr/bin/env bash
# Create the long-lived, versioned S3 bucket used only for Terraform state.
set -Eeuo pipefail

: "${AWS_REGION:?Set the AWS region for the state bucket}"
: "${TF_STATE_BUCKET:?Set a globally unique state bucket name}"
: "${STATE_BUCKET_OWNER:?Set an owner label for the state bucket}"
command -v aws >/dev/null || { echo "aws CLI is required" >&2; exit 1; }
command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

if aws s3api head-bucket --bucket "$TF_STATE_BUCKET" >/dev/null 2>&1; then
  echo "Bucket already exists or is not accessible: $TF_STATE_BUCKET" >&2
  echo "Verify account ownership before reusing it; this bootstrap script will not modify an existing bucket." >&2
  exit 1
fi

if [[ "$AWS_REGION" == "us-east-1" ]]; then
  aws s3api create-bucket --bucket "$TF_STATE_BUCKET" --region "$AWS_REGION" >/dev/null
else
  aws s3api create-bucket     --bucket "$TF_STATE_BUCKET"     --region "$AWS_REGION"     --create-bucket-configuration "LocationConstraint=$AWS_REGION" >/dev/null
fi

aws s3api put-public-access-block   --bucket "$TF_STATE_BUCKET"   --public-access-block-configuration BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
aws s3api put-bucket-encryption   --bucket "$TF_STATE_BUCKET"   --server-side-encryption-configuration '{"Rules":[{"ApplyServerSideEncryptionByDefault":{"SSEAlgorithm":"AES256"}}]}'
aws s3api put-bucket-versioning   --bucket "$TF_STATE_BUCKET"   --versioning-configuration Status=Enabled

tagging="$(jq -n --arg owner "$STATE_BUCKET_OWNER" '{
  TagSet: [
    {Key: "Project", Value: "llm-inference-platform"},
    {Key: "Environment", Value: "terraform-state"},
    {Key: "Owner", Value: $owner},
    {Key: "TTL", Value: "persistent-state"}
  ]
}')"
aws s3api put-bucket-tagging --bucket "$TF_STATE_BUCKET" --tagging "$tagging"

echo "State bucket ready: $TF_STATE_BUCKET ($AWS_REGION)"
echo "Copy infra/terraform/envs/evidence/backend.hcl.example to backend.hcl and set bucket/region."