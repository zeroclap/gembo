variable "project_id" {
  description = <<-EOT
    The production GCP project. It is not the project that infra/ci-egress and
    infra/ci-private use, and nothing in CI has a grant on it.
  EOT
  type        = string
}

variable "region" {
  description = "Non-US region for the VM and the backup bucket."
  type        = string
  default     = "europe-west1"
}

variable "labels" {
  description = "Common resource labels."
  type        = map(string)
  default = {
    app     = "gembo"
    purpose = "prod"
  }
}
