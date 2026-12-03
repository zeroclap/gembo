variable "project_id" {
  description = <<-EOT
    Non-production GCP project for CI. It must have billing enabled and hold
    no production data or credentials. It is shared with the private CI, which
    keeps test-account trading keys in it (issue #72). Created by the owner
    (see issue #4); not provisioned by this configuration.
  EOT
  type        = string
}

variable "region" {
  description = "Non-US region for the Cloud Run Job, so Bybit/Binance public endpoints are reachable."
  type        = string
  default     = "europe-west1"
}

variable "github_repository" {
  description = "The only repository allowed to impersonate the runner service account (owner/name)."
  type        = string
  default     = "zeroclap/gembo"
}

variable "github_repository_owner" {
  description = "GitHub org/user that owns github_repository. Used to scope the Workload Identity Federation condition."
  type        = string
  default     = "zeroclap"
}

variable "runner_image" {
  description = <<-EOT
    Container image for the ephemeral probe job, built from
    backend/deployments/Dockerfile (target: exchange-probe) and pushed to the
    Artifact Registry repository this configuration creates. Supply the full
    tag (e.g. REGION-docker.pkg.dev/PROJECT/ci-egress/exchange-probe:TAG)
    after the first image push; Cloud Run Jobs cannot be created without a
    resolvable image.
  EOT
  type        = string
}

variable "probe_args" {
  description = "Arguments passed to exchange-probe inside the Cloud Run Job."
  type        = list(string)
  default     = ["-exchanges", "bybit", "-symbols", "BTC/USDT:USDT,ETH/USDT:USDT", "-ws"]
}

variable "job_timeout_seconds" {
  description = "Hard timeout for a single probe job execution."
  type        = number
  default     = 300
}

variable "labels" {
  description = "Common resource labels."
  type        = map(string)
  default = {
    app     = "gembo"
    purpose = "ci-egress"
  }
}

variable "e2e_placeholder_image" {
  description = <<-EOT
    Image the live e2e Cloud Run Job is created with, before the e2e-live
    workflow has pushed a real one. The workflow replaces it on every run and
    Terraform ignores later changes to it. Google's public sample job image.
  EOT
  type        = string
  default     = "us-docker.pkg.dev/cloudrun/container/job:latest"
}

variable "e2e_timeout_seconds" {
  description = "Hard timeout for one live e2e execution (stack start plus a 60 s observation window)."
  type        = number
  default     = 900
}
