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

variable "zone" {
  description = "Zone of the VM, in the region. Not Spot: europe-west1 has non-US egress (issue #4)."
  type        = string
  default     = "europe-west1-b"

  validation {
    condition     = startswith(var.zone, "${var.region}-")
    error_message = "The zone must be in the region."
  }
}

variable "machine_type" {
  description = <<-EOT
    The VM's machine type. e2-medium (2 shared vCPUs, 4 GB) is where to start:
    change it after the latency lines of the running stack (the collector's and
    the worker's `latency` logs, issue #254) say whether it is enough. Changing
    it stops the VM for a minute.
  EOT
  type        = string
  default     = "e2-medium"
}

variable "boot_disk_gb" {
  description = "Size of the VM's disk: the system, the images, Redis's file and the unpacked releases."
  type        = number
  default     = 30

  validation {
    condition     = var.boot_disk_gb >= 20
    error_message = "Less than 20 GB does not hold the images of a release and its predecessor."
  }
}

variable "operators" {
  description = <<-EOT
    Google accounts (plain email addresses) that can open the tunnels to the API and the web app
    and nothing else: see access.tf. The owner is not listed: the owner role
    already gives all of it, and SSH and start and stop with it.
  EOT
  type        = list(string)
  default     = []

  validation {
    condition = alltrue([
      for o in var.operators : can(regex("^[A-Za-z0-9._%+'-]+@[A-Za-z0-9-]+(\\.[A-Za-z0-9-]+)*\\.[A-Za-z]{2,}$", o))
    ])
    error_message = "Each operator is a plain email address, with no prefix such as user: or group:."
  }
}

variable "initial_release" {
  description = <<-EOT
    The release the first boot deploys, such as v0.1.0 or main-0123456789ab (see
    backend/deployments/release/README.md). Only the first boot reads it: once a
    release is deployed, later versions are deployed and rolled back by hand, and
    this is not consulted again. Empty deploys nothing.
  EOT
  type        = string
  default     = ""

  validation {
    condition     = var.initial_release == "" || can(regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$", var.initial_release))
    error_message = "A release is named as an image tag is: letters, digits, dot, dash and underscore."
  }
}

variable "exchanges" {
  description = <<-EOT
    EXCHANGES for the collector and the worker: the venues production reads.
    Decision 2 of #158: Bybit, Binance and OKX, the ones it trades on.
  EOT
  type        = string
  default     = "bybit,binance,okx"

  validation {
    condition     = can(regex("^[a-z0-9]+(,[a-z0-9]+)*$", var.exchanges))
    error_message = "Venue IDs in lower case, separated by commas and no spaces."
  }
}

variable "labels" {
  description = "Common resource labels."
  type        = map(string)
  default = {
    app     = "gembo"
    purpose = "prod"
  }
}
