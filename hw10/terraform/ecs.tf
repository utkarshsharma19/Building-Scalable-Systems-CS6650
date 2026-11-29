# Discoverability: a Cloud Map private DNS namespace. Each node is its own ECS service with one task,
# registered as <name>.hw10.local (leader, follower1..4, node0..4). Every container is started with
# the DNS names of the others in PEERS, exactly like the docker-compose files.
locals {
  domain   = "${var.name}.local"
  lf_names = ["leader", "follower1", "follower2", "follower3", "follower4"]
  ll_names = ["node0", "node1", "node2", "node3", "node4"]

  lf_nodes = { for i, n in local.lf_names : "lf-${n}" => {
    host = n, env = merge(
      { MODE = i == 0 ? "leader" : "follower", NODE_ID = tostring(i),
      PEERS = join(",", [for o in local.lf_names : "${o}.${local.domain}:8080" if o != n]) },
      i == 0 ? {} : { LEADER = "leader.${local.domain}:8080" },
    ) }
  }
  # Each Leaderless node lists its peers starting after itself, so replication order differs per node.
  ll_nodes = { for i, n in local.ll_names : "ll-${n}" => {
    host = n, env = { MODE = "leaderless", NODE_ID = tostring(i),
    PEERS = join(",", [for k in range(1, 5) : "${local.ll_names[(i + k) % 5]}.${local.domain}:8080"]) }
  } }

  nodes = merge(
    contains(var.databases, "lf") ? local.lf_nodes : {},
    contains(var.databases, "ll") ? local.ll_nodes : {},
  )
  src_hash  = sha1(join("", [for f in sort(fileset("${path.module}/../src", "**")) : filesha1("${path.module}/../src/${f}")]))
  exec_role = var.execution_role_arn != "" ? var.execution_role_arn : aws_iam_role.execution[0].arn
}

resource "aws_service_discovery_private_dns_namespace" "main" {
  name = local.domain
  vpc  = aws_vpc.main.id
}

resource "aws_service_discovery_service" "node" {
  for_each = local.nodes
  name     = each.value.host
  dns_config {
    namespace_id   = aws_service_discovery_private_dns_namespace.main.id
    routing_policy = "MULTIVALUE"
    dns_records {
      type = "A"
      ttl  = 5
    }
  }
}

resource "aws_ecr_repository" "kv" {
  name         = "${var.name}-kvnode"
  force_delete = true
}

resource "docker_image" "kv" {
  name = "${aws_ecr_repository.kv.repository_url}:latest"
  build {
    context = "${path.module}/../src"
  }
  triggers = { src_hash = local.src_hash }
}

resource "docker_registry_image" "kv" {
  name     = docker_image.kv.name
  triggers = { image_id = docker_image.kv.image_id }
}

data "aws_iam_policy_document" "ecs_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ecs-tasks.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "execution" {
  count              = var.execution_role_arn == "" ? 1 : 0
  name               = "${var.name}-task-execution"
  assume_role_policy = data.aws_iam_policy_document.ecs_assume.json
}

resource "aws_iam_role_policy_attachment" "execution" {
  count      = var.execution_role_arn == "" ? 1 : 0
  role       = aws_iam_role.execution[0].name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AmazonECSTaskExecutionRolePolicy"
}

resource "aws_cloudwatch_log_group" "kv" {
  name              = "/ecs/${var.name}-kvnode"
  retention_in_days = 3
}

resource "aws_ecs_cluster" "main" {
  name = "${var.name}-cluster"
}

resource "aws_ecs_task_definition" "node" {
  for_each                 = local.nodes
  family                   = "${var.name}-${each.key}"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = "256"
  memory                   = "512"
  execution_role_arn       = local.exec_role
  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = "ARM64"
  }
  container_definitions = jsonencode([{
    name         = "kvnode"
    image        = docker_registry_image.kv.name
    essential    = true
    portMappings = [{ containerPort = 8080, protocol = "tcp" }]
    environment = [for k, v in merge(each.value.env, { W = tostring(var.initial_w), R = tostring(var.initial_r) }) :
    { name = k, value = v }]
    logConfiguration = {
      logDriver = "awslogs"
      options = {
        awslogs-group         = aws_cloudwatch_log_group.kv.name
        awslogs-region        = var.aws_region
        awslogs-stream-prefix = each.key
      }
    }
  }])
}

resource "aws_ecs_service" "node" {
  for_each        = local.nodes
  name            = each.key
  cluster         = aws_ecs_cluster.main.id
  task_definition = aws_ecs_task_definition.node[each.key].arn
  desired_count   = 1
  launch_type     = "FARGATE"
  network_configuration {
    subnets          = aws_subnet.public[*].id
    security_groups  = [aws_security_group.nodes.id]
    assign_public_ip = true
  }
  service_registries {
    registry_arn = aws_service_discovery_service.node[each.key].arn
  }
}
