variable "name" {
  description = "Short prefix for network resource names."
  type        = string
}

variable "cluster_name" {
  description = "EKS cluster name used for Kubernetes subnet discovery tags."
  type        = string
}

variable "vpc_cidr" {
  description = "IPv4 CIDR block reserved for the evidence VPC."
  type        = string
  default     = "10.40.0.0/16"
}

variable "availability_zone_count" {
  description = "Number of availability zones; EKS requires subnets in at least two."
  type        = number
  default     = 2

  validation {
    condition     = var.availability_zone_count >= 2 && var.availability_zone_count <= 3
    error_message = "Use two or three availability zones for the evidence environment."
  }
}

variable "tags" {
  description = "Project, owner, environment, and TTL tags applied to network resources."
  type        = map(string)
}