# Who can get at the database backups (issue #76). Offline: the provider is
# mocked, so this needs no credentials and changes nothing.
#
#   terraform init -backend=false && terraform test

mock_provider "google" {}

override_resource {
  target = google_service_account.vm
  values = {
    email = "gembo-vm@test-project.iam.gserviceaccount.com"
  }
}

variables {
  project_id = "test-project"
}

run "the_bucket_is_private_and_the_vm_can_only_add_to_it" {
  command = apply

  assert {
    condition     = google_storage_bucket.backups.public_access_prevention == "enforced" && google_storage_bucket.backups.uniform_bucket_level_access
    error_message = "The backup bucket must not be able to become public."
  }

  assert {
    condition     = !google_storage_bucket.backups.force_destroy && length(google_storage_bucket.backups.lifecycle_rule) == 0
    error_message = "Nothing here may delete backups."
  }

  assert {
    condition     = google_storage_bucket_iam_member.vm_adds_backups.role == "roles/storage.objectCreator" && google_storage_bucket_iam_member.vm_adds_backups.member == "serviceAccount:gembo-vm@test-project.iam.gserviceaccount.com"
    error_message = "The VM must be able to add backups, and neither read nor delete them."
  }
}
