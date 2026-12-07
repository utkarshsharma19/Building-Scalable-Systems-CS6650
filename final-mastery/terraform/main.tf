# Album Store on AWS:
#   Internet -> ALB (port 80) -> Auto Scaling Group of EC2 (Go server :8080)
#   EC2 -> DynamoDB (albums, photos, counters) and S3 (photo files)

terraform {
  required_providers {
    aws = { source = "hashicorp/aws", version = "~> 5.0" }
  }
}

provider "aws" {
  region  = var.region
  profile = var.profile
}

variable "region" { default = "us-west-2" }
variable "profile" { default = "hw8" }
variable "name" { default = "albumstore" }
variable "instance_type" { default = "m7i-flex.large" }
variable "instance_count" { default = 2 }

data "aws_caller_identity" "me" {}

data "aws_vpc" "default" { default = true }

data "aws_subnets" "default" {
  filter {
    name   = "vpc-id"
    values = [data.aws_vpc.default.id]
  }
  filter {
    name   = "default-for-az"
    values = ["true"]
  }
}

data "aws_ssm_parameter" "al2023" {
  name = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"
}

# ---------------- storage ----------------

resource "aws_s3_bucket" "photos" {
  bucket        = "${var.name}-photos-${data.aws_caller_identity.me.account_id}"
  force_destroy = true
}

resource "aws_s3_bucket_public_access_block" "photos" {
  bucket                  = aws_s3_bucket.photos.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_dynamodb_table" "albums" {
  name         = "${var.name}-albums"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "album_id"
  attribute {
    name = "album_id"
    type = "S"
  }
}

resource "aws_dynamodb_table" "photos" {
  name         = "${var.name}-photos"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "photo_id"
  attribute {
    name = "photo_id"
    type = "S"
  }
}

resource "aws_dynamodb_table" "counters" {
  name         = "${var.name}-counters"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "album_id"
  attribute {
    name = "album_id"
    type = "S"
  }
}

# ---------------- IAM ----------------

resource "aws_iam_role" "app" {
  name = "${var.name}-ec2"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Principal = { Service = "ec2.amazonaws.com" }, Action = "sts:AssumeRole" }]
  })
}

resource "aws_iam_role_policy" "app" {
  role = aws_iam_role.app.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = ["dynamodb:GetItem", "dynamodb:PutItem", "dynamodb:UpdateItem", "dynamodb:DeleteItem", "dynamodb:Scan", "dynamodb:Query"]
        Resource = [aws_dynamodb_table.albums.arn, aws_dynamodb_table.photos.arn, aws_dynamodb_table.counters.arn]
      },
      {
        Effect   = "Allow"
        Action   = ["s3:PutObject", "s3:GetObject", "s3:DeleteObject", "s3:AbortMultipartUpload"]
        Resource = "${aws_s3_bucket.photos.arn}/*"
      },
      {
        Effect   = "Allow"
        Action   = ["s3:ListBucket"]
        Resource = aws_s3_bucket.photos.arn
      }
    ]
  })
}

# SSM lets me read logs / redeploy without SSH keys.
resource "aws_iam_role_policy_attachment" "ssm" {
  role       = aws_iam_role.app.name
  policy_arn = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

resource "aws_iam_instance_profile" "app" {
  name = "${var.name}-ec2"
  role = aws_iam_role.app.name
}

# ---------------- network ----------------

resource "aws_security_group" "alb" {
  name   = "${var.name}-alb"
  vpc_id = data.aws_vpc.default.id
  ingress {
    from_port   = 80
    to_port     = 80
    protocol    = "tcp"
    cidr_blocks = ["0.0.0.0/0"]
  }
  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}

resource "aws_security_group" "app" {
  name   = "${var.name}-app"
  vpc_id = data.aws_vpc.default.id
  ingress {
    from_port       = 8080
    to_port         = 8080
    protocol        = "tcp"
    security_groups = [aws_security_group.alb.id]
  }
  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }
}

resource "aws_lb" "main" {
  name               = "${var.name}-alb"
  load_balancer_type = "application"
  security_groups    = [aws_security_group.alb.id]
  subnets            = data.aws_subnets.default.ids
  idle_timeout       = 60
}

resource "aws_lb_target_group" "app" {
  name                 = "${var.name}-tg"
  port                 = 8080
  protocol             = "HTTP"
  vpc_id               = data.aws_vpc.default.id
  deregistration_delay = 15
  health_check {
    path                = "/health"
    interval            = 5
    timeout             = 3
    healthy_threshold   = 2
    unhealthy_threshold = 3
    matcher             = "200"
  }
}

resource "aws_lb_listener" "http" {
  load_balancer_arn = aws_lb.main.arn
  port              = 80
  protocol          = "HTTP"
  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.app.arn
  }
}

# ---------------- compute ----------------

resource "aws_launch_template" "app" {
  name_prefix   = "${var.name}-"
  image_id      = data.aws_ssm_parameter.al2023.value
  instance_type = var.instance_type
  iam_instance_profile { arn = aws_iam_instance_profile.app.arn }
  vpc_security_group_ids = [aws_security_group.app.id]
  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 2
  }
  block_device_mappings {
    device_name = "/dev/xvda"
    ebs {
      volume_size = 30
      volume_type = "gp3"
      throughput  = 250
      iops        = 4000
    }
  }
  user_data = base64encode(templatefile("${path.module}/user_data.sh", {
    bucket   = aws_s3_bucket.photos.bucket
    region   = var.region
    albums   = aws_dynamodb_table.albums.name
    photos   = aws_dynamodb_table.photos.name
    counters = aws_dynamodb_table.counters.name
  }))
}

resource "aws_autoscaling_group" "app" {
  name                      = "${var.name}-asg"
  min_size                  = var.instance_count
  max_size                  = var.instance_count
  desired_capacity          = var.instance_count
  vpc_zone_identifier       = data.aws_subnets.default.ids
  target_group_arns         = [aws_lb_target_group.app.arn]
  health_check_type         = "ELB"
  health_check_grace_period = 120
  launch_template {
    id      = aws_launch_template.app.id
    version = aws_launch_template.app.latest_version
  }
  tag {
    key                 = "Name"
    value               = "${var.name}-app"
    propagate_at_launch = true
  }
  # Roll instances one by one when the launch template changes.
  instance_refresh {
    strategy = "Rolling"
    preferences {
      min_healthy_percentage = 50
      instance_warmup        = 30
    }
  }
  # The server binary must be in S3 before instances boot.
  depends_on = [aws_s3_object.binary]
}

resource "aws_s3_object" "binary" {
  bucket = aws_s3_bucket.photos.bucket
  key    = "_deploy/server"
  source = "${path.module}/../bin/server-linux-amd64"
  etag   = filemd5("${path.module}/../bin/server-linux-amd64")
}

output "base_url" { value = "http://${aws_lb.main.dns_name}" }
output "bucket" { value = aws_s3_bucket.photos.bucket }
output "asg" { value = aws_autoscaling_group.app.name }
