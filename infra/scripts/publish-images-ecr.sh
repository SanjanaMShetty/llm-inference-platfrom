#!/usr/bin/env bash
# Build and push pinned commit-tagged operator, preloader, and gateway images to the evidence ECR.
set -Eeuo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TF_DIR="$ROOT/infra/terraform/envs/evidence"
AWS_REGION="${AWS_REGION:-us-east-1}"
IMAGE_TAG="${IMAGE_TAG:-$(git -C "$ROOT" rev-parse --short HEAD)}"
command -v aws >/dev/null || { echo "aws CLI is required" >&2; exit 1; }
command -v docker >/dev/null || { echo "docker is required" >&2; exit 1; }
command -v terraform >/dev/null || { echo "terraform is required" >&2; exit 1; }

operator_repo="$(terraform -chdir="$TF_DIR" output -raw operator_image_repository)"
preloader_repo="$(terraform -chdir="$TF_DIR" output -raw preloader_image_repository)"
gateway_repo="$(terraform -chdir="$TF_DIR" output -raw gateway_image_repository)"
registry="${operator_repo%%/*}"
aws ecr get-login-password --region "$AWS_REGION" |
  docker login --username AWS --password-stdin "$registry"

docker build -f "$ROOT/Dockerfile.operator" -t "$operator_repo:$IMAGE_TAG" "$ROOT"
docker build -f "$ROOT/Dockerfile.preloader" -t "$preloader_repo:$IMAGE_TAG" "$ROOT"
docker build -f "$ROOT/Dockerfile.gateway" -t "$gateway_repo:$IMAGE_TAG" "$ROOT"
docker push "$operator_repo:$IMAGE_TAG"
docker push "$preloader_repo:$IMAGE_TAG"
docker push "$gateway_repo:$IMAGE_TAG"

echo "Published operator, preloader, and gateway images with immutable tag $IMAGE_TAG."
echo "Use IMAGE_TAG=$IMAGE_TAG when installing the platform chart."