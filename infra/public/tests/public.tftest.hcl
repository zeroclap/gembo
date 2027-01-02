# What the internet can reach on the public host, what it runs as, and what it
# is told (issue #393). Offline: the provider is mocked, so this needs no
# credentials and changes nothing.
#
#   terraform init -backend=false && terraform test

mock_provider "google" {}

override_data {
  target = data.google_project.this
  values = {
    number = "123456789012"
  }
}

override_resource {
  target = google_service_account.vm
  values = {
    email = "gembo-public-vm@test-project.iam.gserviceaccount.com"
  }
}

variables {
  project_id = "test-project"
  domain     = "data.example.com"
}

run "the_internet_reaches_the_edge_and_nothing_else" {
  command = apply

  assert {
    condition     = join(",", tolist(google_compute_firewall.web.source_ranges)) == "0.0.0.0/0" && join(",", [for a in google_compute_firewall.web.allow : "${a.protocol}:${join("+", a.ports)}"]) == "tcp:80+443"
    error_message = "The internet reaches ports 80 and 443 and no other."
  }

  assert {
    condition     = join(",", tolist(google_compute_firewall.ssh_from_iap.source_ranges)) == "35.235.240.0/20" && join(",", [for a in google_compute_firewall.ssh_from_iap.allow : "${a.protocol}:${join("+", a.ports)}"]) == "tcp:22"
    error_message = "SSH comes from IAP's range alone."
  }

  assert {
    condition = alltrue([
      for f in [google_compute_firewall.web, google_compute_firewall.ssh_from_iap] :
      join(",", tolist(f.target_service_accounts)) == "gembo-public-vm@test-project.iam.gserviceaccount.com"
    ])
    error_message = "The rules must name the VM's service account."
  }

  assert {
    condition     = google_compute_firewall.deny_ingress.priority > google_compute_firewall.web.priority && length(google_compute_firewall.deny_ingress.allow) == 0
    error_message = "Everything else is denied."
  }

  assert {
    condition     = google_compute_instance.public.network_interface[0].access_config[0].nat_ip == google_compute_address.public.address
    error_message = "The VM's public address is the reserved one, which the DNS record names."
  }
}

run "the_vm_holds_nothing_worth_taking" {
  command = apply

  assert {
    condition     = google_compute_instance.public.metadata["enable-oslogin"] == "TRUE" && google_compute_instance.public.metadata["block-project-ssh-keys"] == "TRUE"
    error_message = "Logging in is decided by IAM (OS Login), not by keys."
  }

  assert {
    condition     = google_compute_instance.public.shielded_instance_config[0].enable_secure_boot && !google_compute_instance.public.can_ip_forward
    error_message = "The VM must be a shielded one."
  }

  # No secret is named, and none is read: there is none.
  assert {
    condition     = !strcontains(google_compute_instance.public.metadata_startup_script, "secretmanager") && alltrue([for k, v in google_compute_instance.public.metadata : !strcontains(k, "secret")])
    error_message = "The public host takes no secret."
  }

  assert {
    condition     = startswith(google_compute_instance.public.zone, "europe-west1")
    error_message = "The venues are read from outside the US."
  }

  assert {
    condition     = google_compute_instance.public.metadata["gembo-exchanges"] == "" && google_compute_instance.public.metadata["gembo-domain"] == "data.example.com"
    error_message = "By default every configured venue is shown."
  }
}

run "a_domain_is_a_host_name" {
  command = plan

  variables {
    domain = "https://data.example.com/"
  }

  expect_failures = [var.domain]
}

run "a_zone_outside_the_region_is_refused" {
  command = plan

  variables {
    zone = "us-central1-a"
  }

  expect_failures = [var.zone]
}

run "a_release_name_is_a_tag_and_nothing_else" {
  command = plan

  variables {
    initial_release = "v1; rm -rf /"
  }

  expect_failures = [var.initial_release]
}
