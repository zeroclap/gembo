# The public VM (issue #393): the market data collector, the arbitrage worker,
# public-api, their Redis and the edge, from a release's public stack.
#
# It holds no secret and no state that cannot be made again, and the account it
# runs as has no role: whoever takes it over gets market data that anyone can
# read.

resource "google_service_account" "vm" {
  project      = var.project_id
  account_id   = "gembo-public-vm"
  display_name = "Gembo public VM"

  depends_on = [google_project_service.public]
}

resource "google_compute_instance" "public" {
  project      = var.project_id
  name         = local.name
  zone         = var.zone
  machine_type = var.machine_type
  labels       = var.labels

  allow_stopping_for_update = true
  can_ip_forward            = false

  boot_disk {
    initialize_params {
      image  = "debian-cloud/debian-12"
      size   = var.boot_disk_gb
      type   = "pd-balanced"
      labels = var.labels
    }
  }

  network_interface {
    subnetwork = google_compute_subnetwork.public.id

    access_config {
      nat_ip = google_compute_address.public.address
    }
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  service_account {
    email = google_service_account.vm.email
    # What the account may do is decided by its roles, and it has none.
    scopes = ["cloud-platform"]
  }

  metadata = {
    gembo-domain          = var.domain
    gembo-exchanges       = var.exchanges
    gembo-initial-release = var.initial_release

    enable-oslogin         = "TRUE"
    block-project-ssh-keys = "TRUE"
  }

  # Runs on every boot. It is idempotent: see the file.
  metadata_startup_script = file("${path.module}/scripts/startup.sh")

  lifecycle {
    # The family moves on; a new image must not replace a running VM by itself.
    ignore_changes = [boot_disk[0].initialize_params[0].image]
  }
}
