terraform {
  # State path is passed at init time (scripts/tf.sh) so it lives outside iCloud-synced folders.
  backend "local" {}
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.7.0"
    }
    docker = {
      source  = "kreuzwerker/docker"
      version = "~> 2.0"
    }
  }
}

provider "aws" {
  region  = var.aws_region
  profile = var.aws_profile
  default_tags {
    tags = { Project = "cs6650-hw10" }
  }
}

data "aws_ecr_authorization_token" "registry" {}

provider "docker" {
  host = "unix://${pathexpand("~/.docker/run/docker.sock")}"
  registry_auth {
    address  = data.aws_ecr_authorization_token.registry.proxy_endpoint
    username = data.aws_ecr_authorization_token.registry.user_name
    password = data.aws_ecr_authorization_token.registry.password
  }
}
