# GPU node-pool module

Creates a single EKS managed GPU node group by default. The default g5.xlarge provides one NVIDIA A10G; the EKS AL2023 NVIDIA AMI version is a required input so the image/driver combination is explicit and reproducible. The group is on-demand by default and is tainted nvidia.com/gpu=true:NoSchedule, with project labels for placement. Workloads must tolerate the taint and request a DRA claim or GPU resource.

The launch template requires IMDSv2 and propagates project tags to EC2 instances and EBS volumes. The AMI includes NVIDIA driver components, but the NVIDIA device plugin or DRA driver is installed separately after the cluster is healthy.