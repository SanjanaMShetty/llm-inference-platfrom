# Evidence environment

The M8 AWS example creates a tagged VPC, an EKS control plane, one untainted general-purpose node for Kubernetes add-ons and the operator, and a separate tainted NVIDIA GPU node for inference. The default system node is one on-demand t3.large; the default GPU node is one on-demand g5.xlarge. Check regional availability, GPU quota, current prices, and model fit before applying.

## State bootstrap and initialization

The S3 backend uses native lock files, server-side encryption, and bucket versioning. First create a persistent state bucket:

    AWS_REGION=us-east-1 TF_STATE_BUCKET=your-unique-bucket STATE_BUCKET_OWNER=your-owner bash infra/scripts/bootstrap-state.sh

Copy backend.hcl.example to backend.hcl and set the bucket. Copy terraform.tfvars.example to terraform.tfvars and set the owner, current public IP/CIDR, dedicated cluster-admin role ARN, budget email, and exact NVIDIA AMI release. These local files are ignored by Git.

Use an assumed Terraform role or SSO session, not repository credentials. Scope it to this state bucket/key and the VPC, EKS, EC2, IAM role/policy, OIDC, ECR, and budget actions required by the stack. Restrict iam:PassRole to the cluster and worker roles. The separately configured cluster-admin principal receives access only to this cluster.

    terraform -chdir=infra/terraform/envs/evidence init -backend-config=backend.hcl
    terraform -chdir=infra/terraform/envs/evidence plan -out=evidence.tfplan -var-file=terraform.tfvars
    terraform -chdir=infra/terraform/envs/evidence show evidence.tfplan
    # Review the plan and cost estimate before applying.
    terraform -chdir=infra/terraform/envs/evidence apply evidence.tfplan

Never commit terraform.tfvars, backend.hcl, state, or plan files. Terraform state is sensitive even when outputs are not.

## Pinning the GPU AMI

After choosing the Kubernetes minor and region, query the NVIDIA EKS AMI release and pin it in terraform.tfvars:

    aws ssm get-parameter --name /aws/service/eks/optimized-ami/1.35/amazon-linux-2023/x86_64/nvidia/recommended/release_version --query Parameter.Value --output text --region us-east-1

The GPU workers run in private subnets; one NAT gateway provides outbound access. The system node group is untainted, while the GPU node group has an NVIDIA NoSchedule taint. The operator tolerates it only for GPU-backed services. EKS control plane, system node, GPU node, and NAT costs continue until destroy. The budget sends alerts; it is not a spending cap.

## Cluster access and workload identity

After apply, configure kubectl, create the workload namespace, and annotate its service account with the workload role output:

    aws eks update-kubeconfig --name llm-platform-m8-evidence --region us-east-1
    kubectl create namespace m8 --dry-run=client -o yaml | kubectl apply -f -
    kubectl -n m8 annotate serviceaccount default eks.amazonaws.com/role-arn="$(terraform -chdir=infra/terraform/envs/evidence output -raw workload_role_arn)"

The role trust is restricted to that namespace/service-account pair. If weights live in S3, set model_bucket_arn before apply; the role can then list that bucket and read its objects. Do not put cloud credentials or model tokens in manifests.

## Add-ons and workload

Terraform ends at the healthy EKS cluster and both worker groups. Install DRA, KEDA, kube-prometheus-stack, Inference Extension CRDs, llm-d, and the platform chart separately:

    IMAGE_TAG=$(git rev-parse --short HEAD) bash infra/scripts/publish-images-ecr.sh
    IMAGE_TAG=$(git rev-parse --short HEAD) PROMETHEUS_STACK_CHART_VERSION=<verified-chart-version> bash infra/scripts/install-addons.sh

The add-on version variables are pinned in the script or required explicitly. Confirm each release supports the chosen EKS version before installation. The script installs NVIDIA DRA chart 0.5.1 with ComputeDomains disabled and the GPU plugin enabled for the project DRA claims. The chart creates gpu.nvidia.com DeviceClass. Do not install the NVIDIA device plugin on the same GPU nodes. The image publisher uses the three private ECR repositories for the operator, preloader, and gateway. Replace the placeholder vLLM image in deploy/m8/inferenceservice-vllm.yaml.example before applying it; the sample uses the gpu.nvidia.com DeviceClass created by the DRA chart.

## Teardown

Record a run start epoch and provide current regional list prices for both worker types, the EKS control plane, and NAT:

    SYSTEM_NODE_HOURLY_USD=<price> GPU_NODE_HOURLY_USD=<price> CONTROL_PLANE_HOURLY_USD=<price> NAT_GATEWAY_HOURLY_USD=<price> bash infra/scripts/cost-check.sh <start-epoch>

Stop traffic, remove the add-ons, run terraform destroy, then scan for tagged evidence resources:

    bash infra/scripts/destroy.sh

The state bucket remains tagged as persistent state and is excluded. Review billing after the run; tag APIs and billing data can lag.