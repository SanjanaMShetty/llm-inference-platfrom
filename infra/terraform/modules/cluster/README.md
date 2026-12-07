# EKS cluster module

Creates a tagged EKS control plane, private control-plane subnets, a public API endpoint restricted to caller-supplied CIDRs, and a single cluster-admin access entry for a dedicated operator role. The module creates an OIDC provider and a workload role trusted only by one Kubernetes namespace/service-account pair. When a model bucket ARN is set, that role can list the bucket and read its objects; it never stores static AWS keys.

The cluster administrator principal and endpoint CIDR are required so an empty/default trust boundary is never selected. Terraform's own AWS identity is not automatically granted cluster-admin rights.