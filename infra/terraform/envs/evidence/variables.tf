variable "aws_region" {
  description = "AWS region for the evidence environment; confirm GPU quota and instance availability first."
  type        = string
  default     = "us-east-1"
}

variable "cluster_name" {
  description = "Unique EKS cluster name for this evidence run."
  type        = string
  default     = "llm-platform-m8-evidence"
}

variable "kubernetes_version" {
  description = "Pinned EKS Kubernetes minor version."
  type        = string
  default     = "1.35"
  validation {
    condition     = can(regex("^1[.][0-9]+$", var.kubernetes_version)) && try(tonumber(split(".", var.kubernetes_version)[1]) >= 28, false)
    error_message = "Use Kubernetes 1.28 or later so EKS provides default envelope encryption."
  }
}

variable "owner" {
  description = "Owner tag value; use a short team or project owner label."
  type        = string
}

variable "resource_ttl" {
  description = "Human-readable expiry for evidence resources, for example 4h; tags do not automatically stop resources."
  type        = string
  default     = "4h"
}

variable "vpc_cidr" {
  description = "CIDR block allocated to the evidence VPC."
  type        = string
  default     = "10.40.0.0/16"
}

variable "availability_zone_count" {
  description = "Number of availability zones used by the network module."
  type        = number
  default     = 2
}

variable "cluster_endpoint_public_access_cidrs" {
  description = "Trusted CIDRs for the public EKS API endpoint, normally your current public IP with /32."
  type        = list(string)

  validation {
    condition = length(var.cluster_endpoint_public_access_cidrs) > 0 && alltrue([
      for cidr in var.cluster_endpoint_public_access_cidrs : can(cidrnetmask(cidr)) && endswith(cidr, "/32")
    ])
    error_message = "Allow only explicit workstation IPv4 addresses as /32 CIDRs."
  }
}

variable "cluster_admin_principal_arn" {
  description = "Dedicated IAM role ARN granted cluster-admin access for kubectl."
  type        = string
}

variable "workload_namespace" {
  description = "Namespace bound to the model-reader workload identity role."
  type        = string
  default     = "m8"
}

variable "workload_service_account" {
  description = "Service account bound to the model-reader workload identity role."
  type        = string
  default     = "default"
}

variable "model_bucket_arn" {
  description = "Optional model artifact bucket ARN; the workload role receives only ListBucket and GetObject when set."
  type        = string
  default     = ""
}

variable "gpu_instance_types" {
  description = "GPU instance types for the managed node group."
  type        = list(string)
  default     = ["g5.xlarge"]
}

variable "gpu_ami_type" {
  description = "EKS optimized GPU AMI type compatible with the selected instance family."
  type        = string
  default     = "AL2023_x86_64_NVIDIA"
}

variable "gpu_ami_release_version" {
  description = "Exact NVIDIA EKS AMI release version returned by the SSM recommended release parameter."
  type        = string
}

variable "gpu_capacity_type" {
  description = "ON_DEMAND for headline evidence; SPOT may be interrupted."
  type        = string
  default     = "ON_DEMAND"

  validation {
    condition     = contains(["ON_DEMAND", "SPOT"], var.gpu_capacity_type)
    error_message = "gpu_capacity_type must be ON_DEMAND or SPOT."
  }
}

variable "gpu_root_volume_size_gib" {
  description = "GPU root EBS volume size for the pinned model-server image."
  type        = number
  default     = 100

  validation {
    condition     = var.gpu_root_volume_size_gib >= 80
    error_message = "GPU root volume must be at least 80 GiB."
  }
}

variable "gpu_min_size" {
  description = "Minimum GPU node count for the evidence run."
  type        = number
  default     = 1
}

variable "gpu_desired_size" {
  description = "Initial GPU node count."
  type        = number
  default     = 1
}

variable "gpu_max_size" {
  description = "Maximum GPU node count."
  type        = number
  default     = 1
}

variable "budget_alert_email" {
  description = "Email that receives the monthly AWS budget guardrail alerts."
  type        = string
}

variable "monthly_budget_usd" {
  description = "Monthly cost alert threshold in USD; this sends alerts and is not a hard spending cap."
  type        = number
  default     = 50

  validation {
    condition     = var.monthly_budget_usd > 0
    error_message = "monthly_budget_usd must be greater than zero."
  }
}
variable "system_instance_types" {
  description = "General-purpose worker instance types for cluster and platform services."
  type        = list(string)
  default     = ["t3.large"]
}
variable "system_min_size" {
  description = "Minimum number of untainted system workers."
  type        = number
  default     = 1
}
variable "system_desired_size" {
  description = "Initial number of untainted system workers."
  type        = number
  default     = 1
}
variable "system_max_size" {
  description = "Maximum number of untainted system workers."
  type        = number
  default     = 1
}
