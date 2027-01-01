output "public_ip" {
  description = "What the DNS record of the domain points at."
  value       = google_compute_address.public.address
}

output "instance" {
  description = "The VM's name and zone, for gcloud."
  value       = "${google_compute_instance.public.name} in ${google_compute_instance.public.zone}"
}
