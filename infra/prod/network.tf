# The network the production VM sits in, and what can reach it (issue #75).
#
# The VM has one public address, the reserved one below. It is what the venues
# see and what their key allowlists hold. Nothing can connect to it from the
# internet: the only rules that admit anything admit Google's IAP range, which
# is the way in for the TCP tunnel, and a person gets through that only with a
# grant (access.tf).
#
# There is no Cloud NAT. A NAT gateway charges for every GiB it processes, in
# both directions, and the collectors read market data all day. The address on
# the VM's own interface is the cheaper way to give the venues one fixed address,
# and the firewall below is what keeps the internet out.

locals {
  name = "gembo-prod"

  # The ports the API and the web app (issue #396) are published on, on the
  # VM's internal address.
  api_port = 8080
  web_port = 8088

  # Where IAP's TCP forwarding comes from.
  # https://cloud.google.com/iap/docs/using-tcp-forwarding
  iap_range = "35.235.240.0/20"
}

resource "google_project_service" "vm" {
  for_each = toset([
    "compute.googleapis.com",
    "iap.googleapis.com",
    "secretmanager.googleapis.com",
  ])

  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

# ---- The default compute account ----------------------------------------------
#
# GCP gives it roles/editor unless told not to. Nothing here runs as it: the VM
# runs as gembo-vm. This takes the role away, as infra/ci-private does, and a
# later plan proposes it again if it comes back. Destroying this does not give
# the role back. The address comes from the project number, so nothing fails if
# the account has been deleted.

data "google_project" "this" {
  project_id = var.project_id
}

resource "google_project_iam_member_remove" "default_compute_editor" {
  project = var.project_id
  role    = "roles/editor"
  member  = "serviceAccount:${data.google_project.this.number}-compute@developer.gserviceaccount.com"

  depends_on = [google_project_service.vm]
}

# ---- Network ------------------------------------------------------------------

resource "google_compute_network" "prod" {
  project                 = var.project_id
  name                    = local.name
  auto_create_subnetworks = false

  depends_on = [google_project_service.vm]
}

resource "google_compute_subnetwork" "prod" {
  project                  = var.project_id
  name                     = local.name
  region                   = var.region
  network                  = google_compute_network.prod.id
  ip_cidr_range            = "10.10.0.0/24"
  private_ip_google_access = true
}

# The venues' key allowlists hold this address. It stays reserved while the VM
# is stopped, so stopping and starting never changes it.
resource "google_compute_address" "egress" {
  project      = var.project_id
  name         = "${local.name}-egress"
  region       = var.region
  address_type = "EXTERNAL"
  labels       = var.labels

  depends_on = [google_project_service.vm]
}

# The address the API is published on, which only the IAP range can reach. It
# is reserved so that it is known when the VM's settings are written.
resource "google_compute_address" "api" {
  project      = var.project_id
  name         = "${local.name}-api"
  region       = var.region
  address_type = "INTERNAL"
  subnetwork   = google_compute_subnetwork.prod.id
  labels       = var.labels
}

# ---- Firewall -----------------------------------------------------------------
#
# Ingress is denied unless a rule below allows it, and every such rule allows the
# IAP range only. Rules name the VM's service account and not a network tag, because
# a tag can be changed by anyone who can edit the instance.

resource "google_compute_firewall" "deny_ingress" {
  project   = var.project_id
  name      = "${local.name}-deny-ingress"
  network   = google_compute_network.prod.name
  direction = "INGRESS"
  priority  = 65000

  source_ranges = ["0.0.0.0/0"]

  deny {
    protocol = "all"
  }
}

resource "google_compute_firewall" "api_from_iap" {
  project   = var.project_id
  name      = "${local.name}-api-from-iap"
  network   = google_compute_network.prod.name
  direction = "INGRESS"
  priority  = 1000

  source_ranges           = [local.iap_range]
  target_service_accounts = [google_service_account.vm.email]

  allow {
    protocol = "tcp"
    ports    = [tostring(local.api_port)]
  }
}

# The web app (issue #396), through IAP as the API is. It holds nothing of its
# own: what it shows and does is the API's to decide.
resource "google_compute_firewall" "web_from_iap" {
  project   = var.project_id
  name      = "${local.name}-web-from-iap"
  network   = google_compute_network.prod.name
  direction = "INGRESS"
  priority  = 1000

  source_ranges           = [local.iap_range]
  target_service_accounts = [google_service_account.vm.email]

  allow {
    protocol = "tcp"
    ports    = [tostring(local.web_port)]
  }
}

# SSH is the owner's, through IAP, and OS Login decides who gets in (vm.tf).
resource "google_compute_firewall" "ssh_from_iap" {
  project   = var.project_id
  name      = "${local.name}-ssh-from-iap"
  network   = google_compute_network.prod.name
  direction = "INGRESS"
  priority  = 1000

  source_ranges           = [local.iap_range]
  target_service_accounts = [google_service_account.vm.email]

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}
