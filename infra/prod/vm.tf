# The production VM (issue #75).
#
# One machine runs the whole stack with Docker Compose: both collectors, the
# API, the worker, `position-manager`, Redis, the migration and the backup. What
# it runs is a release (issue #76), unpacked under /opt/gembo, with every image
# pinned by digest. This file makes the machine; scripts/startup.sh makes it
# ready, on every boot, and is why a reboot needs nothing done by hand.

locals {
  # What startup.sh reads from the instance's attributes. Nothing secret: the
  # secrets are named here and read from Secret Manager by the VM's own account.
  vm_attributes = {
    gembo-api-bind        = google_compute_address.api.address
    gembo-api-port        = tostring(local.api_port)
    gembo-web-port        = tostring(local.web_port)
    gembo-backup-bucket   = google_storage_bucket.backups.name
    gembo-exchanges       = var.exchanges
    gembo-initial-release = var.initial_release

    gembo-secret-database-url                 = google_secret_manager_secret.prod["DATABASE_URL"].secret_id
    gembo-secret-auth-jwt-secret              = google_secret_manager_secret.prod["AUTH_JWT_SECRET"].secret_id
    gembo-secret-auth-admin-jwt-secret        = google_secret_manager_secret.prod["AUTH_ADMIN_JWT_SECRET"].secret_id
    gembo-secret-credentials-encryption-key   = google_secret_manager_secret.prod["CREDENTIALS_ENCRYPTION_KEY_BASE64"].secret_id
    gembo-secret-notifications-encryption-key = google_secret_manager_secret.prod["NOTIFICATIONS_ENCRYPTION_KEY_BASE64"].secret_id
    gembo-secret-transfer-keys-public-key     = google_secret_manager_secret.prod["TRANSFER_KEYS_PUBLIC_KEY_BASE64"].secret_id
    gembo-secret-transfer-keys-private-key    = google_secret_manager_secret.prod["TRANSFER_KEYS_PRIVATE_KEY_BASE64"].secret_id
  }
}

resource "google_compute_instance" "prod" {
  project      = var.project_id
  name         = local.name
  zone         = var.zone
  machine_type = var.machine_type
  labels       = var.labels

  # The machine type is a setting that is changed later, after the latency lines
  # of a running stack have said whether it is enough. Changing it stops the VM.
  allow_stopping_for_update = true

  # The VM holds Redis, which holds the tokens that logout ended, and the unpacked
  # releases. Replacing it is a decision, so it cannot happen by accident.
  deletion_protection = true
  can_ip_forward      = false

  boot_disk {
    initialize_params {
      image  = "debian-cloud/debian-12"
      size   = var.boot_disk_gb
      type   = "pd-balanced"
      labels = var.labels
    }
  }

  network_interface {
    subnetwork = google_compute_subnetwork.prod.id
    network_ip = google_compute_address.api.address

    # The one public address, and the one the venues' allowlists hold. The
    # firewall lets nothing in through it but the IAP range (network.tf).
    access_config {
      nat_ip = google_compute_address.egress.address
    }
  }

  # Not a Spot or preemptible VM: it must not be taken away while a position is
  # open. Google may still move it for maintenance, live.
  scheduling {
    provisioning_model  = "STANDARD"
    preemptible         = false
    automatic_restart   = true
    on_host_maintenance = "MIGRATE"
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  service_account {
    email = google_service_account.vm.email
    # What the account may do is decided by its roles, not by this.
    scopes = ["cloud-platform"]
  }

  metadata = merge(local.vm_attributes, {
    # Who may log in is decided by IAM (OS Login), not by keys on the VM or in
    # the project.
    enable-oslogin         = "TRUE"
    block-project-ssh-keys = "TRUE"
  })

  # Runs on every boot. It is idempotent: see the file.
  metadata_startup_script = file("${path.module}/scripts/startup.sh")

  lifecycle {
    # The family moves on. A new image must not replace a VM that holds state.
    ignore_changes = [boot_disk[0].initialize_params[0].image]
  }

  depends_on = [
    google_project_service.vm,
    google_secret_manager_secret_iam_member.vm_reads,
    google_storage_bucket_iam_member.vm_adds_backups,
  ]
}
