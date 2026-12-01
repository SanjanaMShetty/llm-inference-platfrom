terraform {
  required_version = ">= 1.6.0"
}

variable "environment" {
  description = "Logical name for the future evidence environment."
  type        = string
  default     = "evidence"
}

output "environment" {
  description = "Environment label used by the future cloud deployment."
  value       = var.environment
}
