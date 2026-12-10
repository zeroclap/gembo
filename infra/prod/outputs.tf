output "backup_bucket" {
  description = "BACKUP_BUCKET in the VM's env file."
  value       = google_storage_bucket.backups.name
}

output "vm_service_account" {
  description = "The account the production VM runs as."
  value       = google_service_account.vm.email
}
