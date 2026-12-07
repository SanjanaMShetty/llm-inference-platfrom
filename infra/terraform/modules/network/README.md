# Network module

Creates a tagged VPC, two or three public/private subnet pairs, an internet gateway, and one NAT gateway. Private EKS nodes use the NAT gateway for image and model downloads; one NAT keeps the small evidence environment cheaper than one NAT per AZ. The single NAT is a deliberate availability trade-off for a short-lived portfolio run.

The VPC CIDR defaults to 10.40.0.0/16. The module tags public/private subnets for Kubernetes load-balancer discovery and returns both subnet lists for the EKS module.