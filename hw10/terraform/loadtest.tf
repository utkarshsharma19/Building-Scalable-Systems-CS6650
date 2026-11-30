# Load-test client that runs INSIDE the VPC as a one-off Fargate task, so the numbers don't include
# internet latency from my laptop (~75 ms). It runs the unit tests and scripts/run-all.sh against the
# Cloud Map names, then uploads results to S3. Start it with scripts/aws-run-loadtest.sh.
resource "aws_s3_bucket" "results" {
  bucket_prefix = "${var.name}-results-"
  force_destroy = true
}

resource "aws_ecr_repository" "loadtest" {
  name         = "${var.name}-loadtest"
  force_delete = true
}

resource "docker_image" "loadtest" {
  name = "${aws_ecr_repository.loadtest.repository_url}:latest"
  build {
    context    = "${path.module}/.."
    dockerfile = "Dockerfile.loadtest"
  }
  triggers = { src_hash = local.src_hash, entry = filesha1("${path.module}/../scripts/aws-loadtest-entry.sh"), run = filesha1("${path.module}/../scripts/run-all.sh") }
}

resource "docker_registry_image" "loadtest" {
  name     = docker_image.loadtest.name
  triggers = { image_id = docker_image.loadtest.image_id }
}

resource "aws_iam_role" "loadtest_task" {
  name               = "${var.name}-loadtest-task"
  assume_role_policy = data.aws_iam_policy_document.ecs_assume.json
}

resource "aws_iam_role_policy" "loadtest_s3" {
  name = "results-bucket"
  role = aws_iam_role.loadtest_task.id
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Effect = "Allow", Action = ["s3:PutObject"], Resource = "${aws_s3_bucket.results.arn}/*" }]
  })
}

resource "aws_ecs_task_definition" "loadtest" {
  family                   = "${var.name}-loadtest"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = "1024" # bigger than the nodes so the client is never the bottleneck
  memory                   = "2048"
  execution_role_arn       = local.exec_role
  task_role_arn            = aws_iam_role.loadtest_task.arn
  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = "ARM64"
  }
  container_definitions = jsonencode([{
    name        = "loadtest"
    image       = docker_registry_image.loadtest.name
    essential   = true
    environment = [{ name = "BUCKET", value = aws_s3_bucket.results.bucket }]
    logConfiguration = {
      logDriver = "awslogs"
      options = {
        awslogs-group         = aws_cloudwatch_log_group.kv.name
        awslogs-region        = var.aws_region
        awslogs-stream-prefix = "loadtest"
      }
    }
  }])
}
