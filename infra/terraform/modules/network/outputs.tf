output "vpc_id" {
  description = "ID of the evidence VPC."
  value       = aws_vpc.this.id
}

output "public_subnet_ids" {
  description = "Public subnet IDs for internet-facing load balancers."
  value       = [for subnet in aws_subnet.public : subnet.id]
}

output "private_subnet_ids" {
  description = "Private subnet IDs for the EKS control plane and worker nodes."
  value       = [for subnet in aws_subnet.private : subnet.id]
}

output "nat_gateway_id" {
  description = "NAT gateway ID used by private nodes for outbound image and model access."
  value       = aws_nat_gateway.this.id
}