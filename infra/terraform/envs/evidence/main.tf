terraform {
  required_version = "= 1.14.3"

  backend "s3" {
    key          = "llm-inference-platform/evidence/terraform.tfstate"
    encrypt      = true
    use_lockfile = true
  }

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "= 6.75.0"
    }
    tls = {
      source  = "hashicorp/tls"
      version = "= 4.1.0"
    }
  }
}

provider "aws" {
  region = var.aws_region

  default_tags {
    tags = local.resource_tags
  }
}

provider "tls" {}

locals {
  resource_tags = {
    Project     = "llm-inference-platform"
    Environment = "evidence"
    Milestone   = "M8"
    Owner       = var.owner
    TTL         = var.resource_ttl
    ManagedBy   = "terraform"
  }
}

module "network" {
  source = "../../modules/network"

  name                    = var.cluster_name
  cluster_name            = var.cluster_name
  vpc_cidr                = var.vpc_cidr
  availability_zone_count = var.availability_zone_count
  tags                    = local.resource_tags
}

module "cluster" {
  source = "../../modules/cluster"

  cluster_name                 = var.cluster_name
  kubernetes_version           = var.kubernetes_version
  private_subnet_ids           = module.network.private_subnet_ids
  endpoint_public_access_cidrs = var.cluster_endpoint_public_access_cidrs
  cluster_admin_principal_arn  = var.cluster_admin_principal_arn
  workload_namespace           = var.workload_namespace
  workload_service_account     = var.workload_service_account
  model_bucket_arn             = var.model_bucket_arn
  tags                         = local.resource_tags
}

module "system_nodepool" {
  source = "../../modules/system-nodepool"

  cluster_name       = module.cluster.cluster_name
  kubernetes_version = var.kubernetes_version
  private_subnet_ids = module.network.private_subnet_ids
  instance_types     = var.system_instance_types
  min_size           = var.system_min_size
  desired_size       = var.system_desired_size
  max_size           = var.system_max_size
  tags               = local.resource_tags

  depends_on = [module.cluster]
}

module "gpu_nodepool" {
  source = "../../modules/gpu-nodepool"

  cluster_name         = module.cluster.cluster_name
  private_subnet_ids   = module.network.private_subnet_ids
  instance_types       = var.gpu_instance_types
  ami_type             = var.gpu_ami_type
  ami_release_version  = var.gpu_ami_release_version
  capacity_type        = var.gpu_capacity_type
  root_volume_size_gib = var.gpu_root_volume_size_gib
  min_size             = var.gpu_min_size
  desired_size         = var.gpu_desired_size
  max_size             = var.gpu_max_size
  tags                 = local.resource_tags

  depends_on = [module.cluster]
}

resource "aws_ecr_repository" "operator" {
  name                 = "${var.cluster_name}/operator"
  image_tag_mutability = "IMMUTABLE"
  force_delete         = true
  tags                 = local.resource_tags

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_repository" "preloader" {
  name                 = "${var.cluster_name}/preloader"
  image_tag_mutability = "IMMUTABLE"
  force_delete         = true
  tags                 = local.resource_tags

  image_scanning_configuration {
    scan_on_push = true
  }
}
resource "aws_ecr_repository" "gateway" {
  name                 = "${var.cluster_name}/gateway"
  image_tag_mutability = "IMMUTABLE"
  force_delete         = true
  tags                 = local.resource_tags

  image_scanning_configuration {
    scan_on_push = true
  }
}
resource "aws_budgets_budget" "monthly" {
  name         = "${var.cluster_name}-monthly-guardrail"
  budget_type  = "COST"
  time_unit    = "MONTHLY"
  limit_amount = tostring(var.monthly_budget_usd)
  limit_unit   = "USD"
  tags         = local.resource_tags

  notification {
    comparison_operator        = "GREATER_THAN"
    threshold                  = 80
    threshold_type             = "PERCENTAGE"
    notification_type          = "ACTUAL"
    subscriber_email_addresses = [var.budget_alert_email]
  }

  notification {
    comparison_operator        = "GREATER_THAN"
    threshold                  = 100
    threshold_type             = "PERCENTAGE"
    notification_type          = "FORECASTED"
    subscriber_email_addresses = [var.budget_alert_email]
  }
}