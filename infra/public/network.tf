# The network of the public VM, and what can reach it (issue #393).
#
# The internet reaches ports 80 and 443, which are the edge's, and nothing else.
# SSH is the owner's, through IAP. This network has no peering, VPN or route to
# any other: nothing here can connect to the trading host, which is in another
# project and admits nothing from the internet.

locals {
  name = "gembo-public"

  # Where IAP's TCP forwarding comes from.
  # https://cloud.google.com/iap/docs/using-tcp-forwarding
  iap_range = "35.235.240.0/20"
}

resource "google_project_service" "public" {
  for_each = toset([
    "compute.googleapis.com",
    "iam.googleapis.com",
    "iap.googleapis.com",
  ])

  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

# GCP gives the default compute account roles/editor unless told not to. Nothing
# here runs as it: see infra/prod/network.tf, which does the same.
data "google_project" "this" {
  project_id = var.project_id
}

resource "google_project_iam_member_remove" "default_compute_editor" {
  project = var.project_id
  role    = "roles/editor"
  member  = "serviceAccount:${data.google_project.this.number}-compute@developer.gserviceaccount.com"

  depends_on = [google_project_service.public]
}

resource "google_compute_network" "public" {
  project                 = var.project_id
  name                    = local.name
  auto_create_subnetworks = false

  depends_on = [google_project_service.public]
}

resource "google_compute_subnetwork" "public" {
  project       = var.project_id
  name          = local.name
  region        = var.region
  network       = google_compute_network.public.id
  ip_cidr_range = "10.20.0.0/24"
}

# What the DNS record of the domain points at. It stays when the VM is replaced.
resource "google_compute_address" "public" {
  project      = var.project_id
  name         = local.name
  region       = var.region
  address_type = "EXTERNAL"
  labels       = var.labels

  depends_on = [google_project_service.public]
}

resource "google_compute_firewall" "deny_ingress" {
  project   = var.project_id
  name      = "${local.name}-deny-ingress"
  network   = google_compute_network.public.name
  direction = "INGRESS"
  priority  = 65000

  source_ranges = ["0.0.0.0/0"]

  deny {
    protocol = "all"
  }
}

# The one rule of the whole repository that admits the internet.
resource "google_compute_firewall" "web" {
  project   = var.project_id
  name      = "${local.name}-web"
  network   = google_compute_network.public.name
  direction = "INGRESS"
  priority  = 1000

  source_ranges           = ["0.0.0.0/0"]
  target_service_accounts = [google_service_account.vm.email]

  allow {
    protocol = "tcp"
    ports    = ["80", "443"]
  }
}

resource "google_compute_firewall" "ssh_from_iap" {
  project   = var.project_id
  name      = "${local.name}-ssh-from-iap"
  network   = google_compute_network.public.name
  direction = "INGRESS"
  priority  = 1000

  source_ranges           = [local.iap_range]
  target_service_accounts = [google_service_account.vm.email]

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}
