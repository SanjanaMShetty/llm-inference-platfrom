# System node pool

Creates one small, untainted EKS managed node group for cluster add-ons, the operator, and non-GPU workloads. The separate GPU node group stays tainted so benchmark traffic and system services do not compete for GPU-node CPU and memory.

The default is one on-demand t3.large node. Set the instance type and count for the chosen region and add-on footprint. The role has the standard EKS worker, image-pull, and CNI policies; workload-specific AWS access is assigned through the cluster module's OIDC role, not this node role.
