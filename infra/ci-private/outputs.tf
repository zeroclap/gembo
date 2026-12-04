output "egress_ip" {
  description = "Public address of the job. Bind every venue key to it, and to nothing else."
  value       = google_compute_address.egress.address
}

output "workload_identity_provider" {
  description = "google-github-actions/auth's workload_identity_provider (CI_PRIVATE_WORKLOAD_IDENTITY_PROVIDER)."
  value       = google_iam_workload_identity_pool_provider.github.name
}

output "workflow_service_account_email" {
  description = "Account the workflow acts as (CI_PRIVATE_SERVICE_ACCOUNT)."
  value       = google_service_account.workflow.email
}

output "job_name" {
  description = "Cloud Run Job the workflow updates and runs (CI_PRIVATE_JOB_NAME)."
  value       = google_cloud_run_v2_job.ci_private.name
}

output "region" {
  description = "Region of the job (CI_PRIVATE_REGION)."
  value       = var.region
}

output "image_repository" {
  description = "Registry path for private-test images (CI_PRIVATE_IMAGE_REPO)."
  value       = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.ci_private.repository_id}"
}

output "venues" {
  description = "Venues whose keys the job mounts (CI_PRIVATE_VENUES)."
  value       = join(",", var.venues)
}

output "key_secrets" {
  description = "Secret that holds each key, by the variable the job reads it from."
  value       = { for name, secret in google_secret_manager_secret.key : name => secret.secret_id }
}
