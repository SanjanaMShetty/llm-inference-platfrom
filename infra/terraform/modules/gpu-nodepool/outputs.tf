output "node_group_name" {
  description = "EKS managed GPU node-group name."
  value       = aws_eks_node_group.gpu.node_group_name
}

output "node_role_arn" {
  description = "IAM role ARN used by GPU workers."
  value       = aws_iam_role.gpu_nodes.arn
}

output "instance_types" {
  description = "GPU instance types selected for the evidence run."
  value       = var.instance_types
}

output "ami_release_version" {
  description = "Pinned NVIDIA EKS AMI release version."
  value       = aws_eks_node_group.gpu.release_version
}