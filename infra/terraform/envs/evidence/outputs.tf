output "operator_image_repository" {
  description = "Private ECR repository URI for the operator image."
  value       = aws_ecr_repository.operator.repository_url
}

output "preloader_image_repository" {
  description = "Private ECR repository URI for the model-cache preloader image."
  value       = aws_ecr_repository.preloader.repository_url
}
output "gateway_image_repository" {
  description = "Private ECR repository URI for the inference gateway image."
  value       = aws_ecr_repository.gateway.repository_url
}
output "cluster_name" {
  description = "EKS cluster name."
  value       = module.cluster.cluster_name
}

output "cluster_endpoint" {
  description = "Kubernetes API endpoint."
  value       = module.cluster.cluster_endpoint
}

output "gpu_node_group_name" {
  description = "Managed NVIDIA GPU node group."
  value       = module.gpu_nodepool.node_group_name
}

output "workload_role_arn" {
  description = "Workload identity role for the configured namespace/service account."
  value       = module.cluster.workload_role_arn
}

output "vpc_id" {
  description = "Evidence VPC ID."
  value       = module.network.vpc_id
}

output "public_subnet_ids" {
  description = "Public subnet IDs for Kubernetes load balancers."
  value       = module.network.public_subnet_ids
}

output "gpu_instance_types" {
  description = "Selected GPU instance type(s)."
  value       = module.gpu_nodepool.instance_types
}

output "gpu_ami_release_version" {
  description = "Pinned NVIDIA EKS AMI release."
  value       = module.gpu_nodepool.ami_release_version
}
output "system_node_group_name" {
  description = "Managed node group for EKS and platform add-ons."
  value       = module.system_nodepool.node_group_name
}
output "system_instance_types" {
  description = "Selected general-purpose system node instance type(s)."
  value       = module.system_nodepool.instance_types
}
output "aws_region" {
  description = "AWS region that contains the evidence stack."
  value       = var.aws_region
}
