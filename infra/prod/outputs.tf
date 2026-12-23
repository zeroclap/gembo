output "backup_bucket" {
  description = "BACKUP_BUCKET in the VM's env file."
  value       = google_storage_bucket.backups.name
}

output "vm_service_account" {
  description = "The account the production VM runs as."
  value       = google_service_account.vm.email
}

output "egress_ip" {
  description = "The address the venues see: what their API key allowlists hold."
  value       = google_compute_address.egress.address
}

output "instance" {
  description = "The VM's name and zone, for gcloud (the Makefile's defaults)."
  value       = "${google_compute_instance.prod.name} in ${google_compute_instance.prod.zone}"
}

output "secrets" {
  description = "The Secret Manager secrets to add a value to, before the VM can start the stack."
  value       = { for env, secret in google_secret_manager_secret.prod : env => secret.secret_id }
}

output "operator_roles" {
  description = "Every role an operator is granted. The test holds it to the tunnel and the lookup of the VM."
  value = toset(concat(
    [for m in google_iap_tunnel_instance_iam_member.operator_tunnel : m.role],
    [for m in google_project_iam_member.operator_finds_the_vm : m.role],
  ))
}
