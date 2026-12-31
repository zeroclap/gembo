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
    Later changes to the job's image are ignored, because the workflow sets it
    before every execution: private-smoke, e2e-private, private-flatten or
    private-reconnect-check. It has no default, so that the job never starts life
    with an image nobody here built.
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
    condition     = alltrue([for v in var.venues : contains(["bybit", "binance", "okx", "aster", "hyperliquid", "whitebit"], v)]) && length(distinct(var.venues)) == length(var.venues)
    error_message = "venues may hold only bybit, binance, okx, aster, hyperliquid and whitebit, each once."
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
    Hard limit for one execution. Cloud Run kills the task when it is reached, so
    a run that places orders must stop and flatten well inside it, and a killed
    e2e-private cannot clean up: it leaves its accounts as they are.

    The default is an hour: the default e2e-private run (every suite but topup
    and margin_close, which run only when named, on four venues) allows its suites 45 minutes,
    its cleanup 3 and the start about 4. That leaves a margin of eight minutes.
    With every suite but those two named by flag the suites are allowed 50, and with
    five venues 58: set the ceiling, 4200, for either. With six they are allowed
    up to 68, which the ceiling does not hold, so name at most five in such a
    run. The ceiling keeps it inside ci-private.yml's timeout-minutes (90) less
    20 minutes for the build and the push: when the workflow gives up first, the
    concurrency group lets the next run start while this execution still holds
    the accounts.
  EOT
  type        = number
  default     = 3600

  validation {
    condition     = var.job_timeout_seconds >= 900 && var.job_timeout_seconds <= 4200
    error_message = "job_timeout_seconds must be from 900 to 4200: ci-private.yml gives up after 90 minutes, and the job must end well before that."
  }
}

variable "job_cpu" {
  description = <<-EOT
    vCPUs of the job. e2e-private runs Redis, Postgres, five services and itself
    in it, and the checks that depend on time (a leg closed at a venue noticed
    within two minutes, a funding position opened a minute before a settlement)
    should not be slowed by a start that is short of CPU. Cloud Run allows 1, 2,
    4, 6 or 8.
  EOT
  type        = string
  default     = "4"

  validation {
    condition     = contains(["1", "2", "4", "6", "8"], var.job_cpu)
    error_message = "job_cpu must be 1, 2, 4, 6 or 8."
  }
}

variable "job_memory" {
  description = <<-EOT
    Memory of the job, as Cloud Run writes it (4Gi). Its file system is memory
    too. The stack's market-data-collector held at most 252 MiB over three
    minutes on all three venues. Four processes load the venues' markets, and
    with Postgres, Redis and the rest the stack is estimated at 1.5 GiB. A run
    that is killed for memory cannot flatten its accounts, so the job has more
    than twice that. The README says how this was measured and what it left out.
  EOT
  type        = string
  default     = "4Gi"

  validation {
    condition     = can(regex("^[1-9][0-9]*(Mi|Gi)$", var.job_memory))
    error_message = "job_memory must be a number of Mi or Gi, such as 4Gi."
  }
}

variable "labels" {
  description = "Common resource labels."
  type        = map(string)
  default = {
    app     = "gembo"
    purpose = "ci-private"
  }
}
