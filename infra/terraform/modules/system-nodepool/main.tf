data "aws_iam_policy_document" "system_node_assume_role" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ec2.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "system_nodes" {
  name               = "${var.cluster_name}-system-nodes"
  assume_role_policy = data.aws_iam_policy_document.system_node_assume_role.json
  tags               = var.tags
}

resource "aws_iam_role_policy_attachment" "system_nodes" {
  for_each = toset([
    "arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
    "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryPullOnly",
    "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
  ])
  role       = aws_iam_role.system_nodes.name
  policy_arn = each.value
}

resource "aws_launch_template" "system" {
  name_prefix            = "${var.cluster_name}-system-"
  update_default_version = true

  network_interfaces {
    associate_public_ip_address = false
    delete_on_termination       = true
  }

  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 2
  }

  tag_specifications {
    resource_type = "instance"
    tags          = var.tags
  }

  tag_specifications {
    resource_type = "volume"
    tags          = var.tags
  }

  tags = var.tags
}

resource "aws_eks_node_group" "system" {
  cluster_name    = var.cluster_name
  node_group_name = "${var.cluster_name}-system"
  node_role_arn   = aws_iam_role.system_nodes.arn
  subnet_ids      = var.private_subnet_ids
  instance_types  = var.instance_types
  ami_type        = "AL2023_x86_64_STANDARD"
  version         = var.kubernetes_version
  capacity_type   = "ON_DEMAND"
  launch_template {
    id      = aws_launch_template.system.id
    version = aws_launch_template.system.latest_version
  }


  scaling_config {
    min_size     = var.min_size
    desired_size = var.desired_size
    max_size     = var.max_size
  }
  update_config {
    max_unavailable = 1
  }
  labels = {
    "llm-platform.io/nodepool" = "system"
  }
  tags       = var.tags
  depends_on = [aws_iam_role_policy_attachment.system_nodes]
}
