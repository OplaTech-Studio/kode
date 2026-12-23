# resource "not" "this" {
terraform {
  required_version = ">= 1.5"
}

variable "region" { default = "eu" }

resource "aws_instance" "web" {
  ami = "ami-1"

  lifecycle {
    create_before_destroy = true
  }
}

locals {
  name = "web"
}
