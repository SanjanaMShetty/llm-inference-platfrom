variable "cluster_name" {
  description = "Name of the EKS cluster that owns this system node group."
  type        = string
}
variable "kubernetes_version" {
  description = "Kubernetes version matching the EKS control plane."
  type        = string
}
variable "private_subnet_ids" {
  description = "Private subnets for system workloads."
  type        = list(string)
}
variable "instance_types" {
  description = "General-purpose instance types for EKS and platform services."
  type        = list(string)
  default     = ["t3.large"]
}
variable "min_size" {
  description = "Minimum system worker count."
  type        = number
  default     = 1
}
variable "desired_size" {
  description = "Initial system worker count."
  type        = number
  default     = 1
}
variable "max_size" {
  description = "Maximum system worker count."
  type        = number
  default     = 1
}
variable "tags" {
  description = "Project, owner, environment, and TTL tags applied to the node group and role."
  type        = map(string)
}
