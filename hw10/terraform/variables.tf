variable "aws_region" {
  type    = string
  default = "us-west-2"
}

variable "aws_profile" {
  type        = string
  default     = "default"
  description = "AWS CLI profile (Learner Lab credentials or a personal account)"
}

variable "name" {
  type    = string
  default = "hw10"
}

variable "client_cidr" {
  type        = string
  description = "Your public IP as a /32 (curl -s https://checkip.amazonaws.com). Only it can reach port 8080."
}

variable "execution_role_arn" {
  type        = string
  default     = ""
  description = "Existing task execution role (e.g. Learner Lab LabRole). Empty = create one."
}

variable "databases" {
  type        = set(string)
  default     = ["lf", "ll"]
  description = "Which clusters to deploy: lf (Leader-Follower), ll (Leaderless), or both"
}

variable "initial_w" {
  type    = number
  default = 5
}

variable "initial_r" {
  type    = number
  default = 1
}
