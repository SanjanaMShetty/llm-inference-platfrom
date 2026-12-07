# ADR 0008: Keep cloud provisioning separate from Kubernetes add-ons

- Status: Accepted for the M8 implementation
- Date: 2026-12-06

## Context

The M8 evidence run needs a reproducible cloud network, managed Kubernetes control plane, one tagged GPU node pool, secure state locking, and a reliable destroy path. KEDA, Prometheus, Inference Extension, llm-d, the platform chart, and NVIDIA device management have faster release cycles and Kubernetes-specific readiness checks.

## Decision

Use AWS EKS for the M8 example. Terraform modules create the VPC/subnets, EKS cluster, GPU node group, least-scope IAM roles, optional S3 model-read policy, budget alert, and tagged ECR repositories. Remote state uses an encrypted/versioned S3 bucket and native S3 lock files.

Terraform stops after a healthy EKS cluster and GPU node group. Helm and CRD installations happen afterward through scripts/manifests. Teardown removes Kubernetes releases and namespaces before Terraform destroys networking and EKS so cloud load balancers and volumes can be deleted first. The state bucket remains outside the evidence environment.

## Consequences

AWS-backed Terraform plans are run manually and reviewed before apply; pull-request CI performs static checks without cloud credentials. This avoids giving untrusted pull-request code an AWS role, at the cost of having no automatic plan output on each pull request. Terraform plans stay reviewable and cloud resources share a consistent Project/Environment/Owner/TTL tag set. Provider and tool versions are pinned. Add-on upgrades remain decoupled from VPC/cluster changes. The single NAT gateway and single GPU node are cost-oriented choices with lower availability and limited benchmark capacity. A monthly budget is an alert only; the operator must destroy the stack and verify leftovers.