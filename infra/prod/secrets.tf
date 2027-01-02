# The VM's secrets (issue #75). Terraform makes the containers and says who can
# read them. It never holds a value: the owner adds each one as a version, so no
# secret is in the state or in this repository.
#
# The exchange keys are not here. They are stored in the database, encrypted
# with the encryption key below, through `gembo credentials add`.

locals {
  # The environment variable the services read, and the secret that holds it.
  secrets = {
    DATABASE_URL                        = "gembo-database-url"
    AUTH_JWT_SECRET                     = "gembo-auth-jwt-secret"
    AUTH_ADMIN_JWT_SECRET               = "gembo-auth-admin-jwt-secret"
    CREDENTIALS_ENCRYPTION_KEY_BASE64   = "gembo-credentials-encryption-key"
    NOTIFICATIONS_ENCRYPTION_KEY_BASE64 = "gembo-notifications-encryption-key"
    # Optional (issue #384): without a value, no key that moves money is taken.
    TRANSFER_KEYS_PUBLIC_KEY_BASE64  = "gembo-transfer-keys-public-key"
    TRANSFER_KEYS_PRIVATE_KEY_BASE64 = "gembo-transfer-keys-private-key"
  }
}

# Kept in the region of the VM: a secret that is replicated everywhere is
# stored where nobody asked for it to be.
resource "google_secret_manager_secret" "prod" {
  for_each = local.secrets

  project   = var.project_id
  secret_id = each.value
  labels    = var.labels

  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }

  depends_on = [google_project_service.vm]
}

# Read only, and only these. The VM reads them at start, and nothing
# else can read them without the owner's own account.
resource "google_secret_manager_secret_iam_member" "vm_reads" {
  for_each = local.secrets

  project   = var.project_id
  secret_id = google_secret_manager_secret.prod[each.key].secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.vm.email}"
}
