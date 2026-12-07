variable "cluster_name" {
  description = "Globally unique name for this regional EKS cluster."
  type        = string
}

variable "kubernetes_version" {
  description = "EKS Kubernetes minor version, pinned for the evidence run."
  type        = string
  default     = "1.35"
  validation {
    condition     = can(regex("^1[.][0-9]+$", var.kubernetes_version)) && try(tonumber(split(".", var.kubernetes_version)[1]) >= 28, false)
    error_message = "Use Kubernetes 1.28 or later so EKS provides default envelope encryption."
  }
}

variable "private_subnet_ids" {
  description = "Private subnet IDs in at least two availability zones."
  type        = list(string)
}

variable "endpoint_public_access_cidrs" {
  description = "CIDR ranges allowed to reach the public EKS API endpoint; set to your current public IP /32."
  type        = list(string)

  validation {
    condition = length(var.endpoint_public_access_cidrs) > 0 && alltrue([
      for cidr in var.endpoint_public_access_cidrs : can(cidrnetmask(cidr)) && endswith(cidr, "/32")
    ])
    error_message = "Allow only explicit workstation IPv4 addresses as /32 CIDRs."
  }
}

variable "cluster_admin_principal_arn" {
  description = "IAM role ARN granted cluster-admin access for kubectl operations; use a dedicated role."
  type        = string
}

variable "workload_namespace" {
  description = "Namespace whose service account may assume the model-reader role."
  type        = string
  default     = "m8"
}

variable "workload_service_account" {
  description = "Service account allowed to assume the model-reader role."
  type        = string
  default     = "default"
}

variable "model_bucket_arn" {
  description = "Optional S3 bucket ARN for model artifacts; empty creates a workload role without S3 permissions."
  type        = string
  default     = ""
}

variable "tags" {
  description = "Project, owner, environment, and TTL tags applied to cluster and IAM resources."
  type        = map(string)
}