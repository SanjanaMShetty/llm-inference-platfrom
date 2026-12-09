variable "cluster_name" {
  description = "Existing EKS cluster name."
  type        = string
}

variable "private_subnet_ids" {
  description = "Private subnet IDs where GPU workers are launched."
  type        = list(string)
}

variable "instance_types" {
  description = "NVIDIA GPU EC2 instance types; defaults to one small A10G instance."
  type        = list(string)
  default     = ["g5.xlarge"]

  validation {
    condition     = length(var.instance_types) > 0
    error_message = "At least one GPU instance type is required."
  }
}

variable "ami_type" {
  description = "EKS optimized GPU AMI type; AL2023 NVIDIA supports current EKS GPU/DRA paths."
  type        = string
  default     = "AL2023_x86_64_NVIDIA"
}

variable "ami_release_version" {
  description = "Exact EKS optimized NVIDIA AMI release version compatible with the pinned Kubernetes version."
  type        = string
}

variable "capacity_type" {
  description = "Use ON_DEMAND for headline benchmark runs; SPOT is optional and may be interrupted."
  type        = string
  default     = "ON_DEMAND"

  validation {
    condition     = contains(["ON_DEMAND", "SPOT"], var.capacity_type)
    error_message = "capacity_type must be ON_DEMAND or SPOT."
  }
}

variable "min_size" {
  description = "Minimum GPU node count."
  type        = number
  default     = 1
}

variable "desired_size" {
  description = "Initial GPU node count."
  type        = number
  default     = 1
}

variable "max_size" {
  description = "Maximum GPU node count."
  type        = number
  default     = 1
}

variable "tags" {
  description = "Project, owner, environment, and TTL tags propagated to the node group, instances, and EBS volumes."
  type        = map(string)
}
variable "root_volume_size_gib" {
  description = "GPU worker root volume, including room to pull and extract the pinned vLLM image."
  type        = number
  default     = 100

  validation {
    condition     = var.root_volume_size_gib >= 80
    error_message = "GPU root volume must be at least 80 GiB for the pinned vLLM image."
  }
}
