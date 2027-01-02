variable "project_id" {
  description = <<-EOT
    The GCP project of the public host. A project of its own: not the
    production one, and not the one infra/ci-egress and infra/ci-private use.
  EOT
  type        = string
}

variable "region" {
  description = "Non-US region: some venues refuse US addresses (issue #4)."
  type        = string
  default     = "europe-west1"
}

variable "zone" {
  description = "Zone of the VM, in the region."
  type        = string
  default     = "europe-west1-b"

  validation {
    condition     = startswith(var.zone, "${var.region}-")
    error_message = "The zone must be in the region."
  }
}

variable "machine_type" {
  description = <<-EOT
    The VM's machine type. It reads every venue, so it starts larger than the
    trading VM: e2-standard-2 (2 vCPUs, 8 GB). It is a starting point that was
    not measured on this machine: the latency lines of the collector and the
    worker (issue #254) say whether it is enough.
  EOT
  type        = string
  default     = "e2-standard-2"
}

variable "boot_disk_gb" {
  description = "Size of the VM's disk: the system, the images and the unpacked releases."
  type        = number
  default     = 30

  validation {
    condition     = var.boot_disk_gb >= 20
    error_message = "Less than 20 GB does not hold the images of a release and its predecessor."
  }
}

variable "domain" {
  description = <<-EOT
    The name the public host is reached by, such as data.example.com. The edge
    gets a certificate for it, once its DNS record points at public_ip.
  EOT
  type        = string

  validation {
    condition     = can(regex("^([a-z0-9]([a-z0-9-]*[a-z0-9])?\\.)+[a-z]{2,}$", var.domain))
    error_message = "A host name in lower case, with no scheme, port or path."
  }
}

variable "initial_release" {
  description = <<-EOT
    The release the first boot deploys, such as v0.1.0 or main-0123456789ab (see
    backend/deployments/release/README.md). Only the first boot reads it. Empty
    deploys nothing.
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
    EXCHANGES for the public stack: the venues it reads and shows. Empty is
    every venue the configuration enables, which is what the public side shows
    (issue #393).
  EOT
  type        = string
  default     = ""

  validation {
    condition     = can(regex("^([a-z0-9]+(,[a-z0-9]+)*)?$", var.exchanges))
    error_message = "Venue IDs in lower case, separated by commas and no spaces, or nothing."
  }
}

variable "labels" {
  description = "Common resource labels."
  type        = map(string)
  default = {
    app     = "gembo"
    purpose = "public"
  }
}
