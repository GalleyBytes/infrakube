terraform {
  required_version = ">= 1.4.0"
}

variable "items" {
  type    = string
  default = "1"
  validation {
    condition     = can(regex("^[0-3]$", var.items))
    error_message = "items must be an integer from zero to three."
  }
}

variable "value" {
  type    = string
  default = "initial"
}

variable "replace_key" {
  type    = string
  default = "initial"
}

variable "fixture_secret" {
  type      = string
  sensitive = true
}

resource "terraform_data" "item" {
  count = tonumber(var.items)
  input = {
    value  = var.value
    secret = var.fixture_secret
  }
  triggers_replace = [var.replace_key]
}
