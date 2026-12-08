terraform {
  required_version = ">= 1.9.0, < 2.0.0"
  required_providers {
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = "2.38.0"
    }
  }
}

provider "kubernetes" {}

locals {
  memory = var.node_size == "cache.local.small" ? "16Mi" : "32Mi"
}

variable "stack_name" { type = string }
variable "namespace" { type = string }
variable "team" { type = string }
variable "environment" { type = string }

variable "node_size" {
  type = string
  validation {
    condition     = contains(["cache.local.small", "cache.local.medium"], var.node_size)
    error_message = "The local cache supports cache.local.small or cache.local.medium."
  }
}

resource "kubernetes_config_map_v1" "cache" {
  metadata {
    name      = "${var.stack_name}-configuration"
    namespace = var.namespace
    labels = {
      "app.kubernetes.io/managed-by" = "infrakube"
      "infrakube.io/team"            = var.team
      "infrakube.io/environment"     = var.environment
    }
  }
  data = {
    node_size     = var.node_size
    connection    = "${var.stack_name}.${var.namespace}.svc.cluster.local:6379"
    credential    = "Secret/cache-auth#password"
    demonstration = "Local Redis simulation, not a cloud managed service"
  }
}

resource "kubernetes_deployment_v1" "cache" {
  metadata {
    name      = var.stack_name
    namespace = var.namespace
  }
  spec {
    replicas = 1
    selector { match_labels = { app = var.stack_name } }
    template {
      metadata { labels = { app = var.stack_name } }
      spec {
        automount_service_account_token = false
        security_context {
          run_as_non_root = true
          run_as_user     = 999
          run_as_group    = 1000
          fs_group        = 1000
          seccomp_profile { type = "RuntimeDefault" }
        }
        container {
          name    = "redis"
          image   = "redis:7.4.2-alpine"
          command = ["/bin/sh", "-ec"]
          args    = ["exec redis-server --save '' --appendonly no --requirepass \"$REDIS_PASSWORD\" --maxmemory ${var.node_size == "cache.local.small" ? "8mb" : "16mb"} --maxmemory-policy allkeys-lru"]
          env {
            name = "REDIS_PASSWORD"
            value_from {
              secret_key_ref {
                name = "cache-auth"
                key  = "password"
              }
            }
          }
          port { container_port = 6379 }
          resources {
            requests = { cpu = "10m", memory = local.memory }
            limits   = { cpu = "100m", memory = "64Mi" }
          }
          security_context {
            allow_privilege_escalation = false
            run_as_non_root            = true
            read_only_root_filesystem  = true
            capabilities { drop = ["ALL"] }
          }
          readiness_probe {
            tcp_socket { port = 6379 }
            initial_delay_seconds = 2
            period_seconds        = 3
          }
        }
      }
    }
  }
  wait_for_rollout = true
}

resource "kubernetes_service_v1" "cache" {
  metadata {
    name      = var.stack_name
    namespace = var.namespace
  }
  spec {
    selector = { app = var.stack_name }
    port {
      port        = 6379
      target_port = 6379
    }
  }
}

output "connection_reference" {
  value = "ConfigMap/${kubernetes_config_map_v1.cache.metadata[0].name}#connection"
}
