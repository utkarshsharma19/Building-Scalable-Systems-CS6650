output "cluster" {
  value = aws_ecs_cluster.main.name
}

output "node_urls_command" {
  description = "Prints the public URL of every node (Fargate public IPs are only known after the tasks start)"
  value       = "../scripts/aws-node-urls.sh ${aws_ecs_cluster.main.name} ${var.aws_region} ${var.aws_profile}"
}

output "results_bucket" {
  value = aws_s3_bucket.results.bucket
}

output "subnets" {
  value = join(",", aws_subnet.public[*].id)
}

output "security_group" {
  value = aws_security_group.nodes.id
}
