output "node_group_name" {
  description = "EKS managed node group for untainted system workloads."
  value       = aws_eks_node_group.system.node_group_name
}
output "instance_types" {
  description = "Selected general-purpose instance type(s)."
  value       = aws_eks_node_group.system.instance_types
}
output "node_role_arn" {
  description = "IAM role used by system worker nodes."
  value       = aws_iam_role.system_nodes.arn
}
