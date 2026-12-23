# The database backups (issue #76): a bucket that the VM can add to and can
# neither read nor delete from. The VM itself comes with issue #75, and runs as
# the account below.

resource "google_project_service" "backups" {
  for_each = toset([
    "iam.googleapis.com",
    "storage.googleapis.com",
  ])
  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

resource "google_service_account" "vm" {
  project      = var.project_id
  account_id   = "gembo-vm"
  display_name = "Gembo production VM"

  depends_on = [google_project_service.backups]
}

# Backups are kept until the owner deletes them: a few megabytes a day, and the
# VM may be off for longer than any expiry would allow for.
resource "google_storage_bucket" "backups" {
  project  = var.project_id
  name     = "${var.project_id}-gembo-backups"
  location = var.region
  labels   = var.labels

  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = false

  depends_on = [google_project_service.backups]
}

# objectCreator only: whoever takes over the VM cannot read the old backups, and
# cannot delete or overwrite them.
resource "google_storage_bucket_iam_member" "vm_adds_backups" {
  bucket = google_storage_bucket.backups.name
  role   = "roles/storage.objectCreator"
  member = "serviceAccount:${google_service_account.vm.email}"
}
