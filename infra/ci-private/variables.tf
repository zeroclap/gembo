variable "project_id" {
  description = <<-EOT
    The non-production GCP project that infra/ci-egress already uses. This
    configuration creates nothing in any other project and grants nothing on
    the project as a whole.
  EOT
  type        = string
}

variable "region" {
  description = "Non-US region for the job, its network and its address. Venue keys are bound to the address, so moving it means editing every key."
  type        = string
  default     = "europe-west1"
}

variable "image" {
  description = <<-EOT
    Image the job is created with: private-smoke built from main and pushed to
    this configuration's repository (see the README). Only creation uses it.
    Later changes to the job's image are ignored, because whoever runs the job
    sets it first. It has no default, so that the job never starts life with an
    image nobody here built.
  EOT
  type        = string
}

variable "venues" {
  description = <<-EOT
    Venues whose keys are in Secret Manager. The job mounts those keys and no
    others. Leave a venue out until all its secrets have a value: Cloud Run
    checks the secrets a job refers to when the job is saved.
  EOT
  type        = list(string)
  default     = []

  validation {
    condition     = alltrue([for v in var.venues : contains(["bybit", "binance", "okx"], v)]) && length(distinct(var.venues)) == length(var.venues)
    error_message = "venues may hold only bybit, binance and okx, each once."
  }
}

variable "github_repository" {
  description = "The only repository whose runs can become the workflow's service account (owner/name)."
  type        = string
  default     = "zeroclap/gembo"
}

variable "github_repository_id" {
  description = <<-EOT
    Numeric ID of github_repository (gh api repos/OWNER/NAME --jq .id). Unlike
    the name, GitHub never gives it to another repository.
  EOT
  type        = string
  default     = "1444947199"
}

variable "job_timeout_seconds" {
  description = <<-EOT
    Hard limit for one execution. Cloud Run kills the task when it is reached,
    so a run that places orders must stop and flatten well inside it.
  EOT
  type        = number
  default     = 900
}

variable "labels" {
  description = "Common resource labels."
  type        = map(string)
  default = {
    app     = "gembo"
    purpose = "ci-private"
  }
}
