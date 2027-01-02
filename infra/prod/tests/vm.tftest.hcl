# What can reach the production VM, what it runs as, and what it is told (issue
# #75). Offline: the provider is mocked, so this needs no credentials and
# changes nothing.
#
#   terraform init -backend=false && terraform test

mock_provider "google" {}

# Values the cloud would assign, fixed so that the assertions can tell them apart.
override_data {
  target = data.google_project.this
  values = {
    number = "123456789012"
  }
}

override_resource {
  target = google_service_account.vm
  values = {
    email = "gembo-vm@test-project.iam.gserviceaccount.com"
  }
}

variables {
  project_id = "test-project"
}

run "nothing_is_reachable_from_the_internet" {
  command = apply

  # The only rules that let anything in come from IAP's range.
  assert {
    condition = alltrue([
      for f in [google_compute_firewall.api_from_iap, google_compute_firewall.web_from_iap, google_compute_firewall.ssh_from_iap] :
      join(",", tolist(f.source_ranges)) == "35.235.240.0/20" && f.direction == "INGRESS"
    ])
    error_message = "An ingress rule admits something other than IAP's range."
  }

  assert {
    condition     = join(",", [for a in google_compute_firewall.api_from_iap.allow : "${a.protocol}:${join("+", a.ports)}"]) == "tcp:8080"
    error_message = "The API rule must admit tcp 8080 and nothing else."
  }

  assert {
    condition     = join(",", [for a in google_compute_firewall.web_from_iap.allow : "${a.protocol}:${join("+", a.ports)}"]) == "tcp:8088"
    error_message = "The web app's rule must admit tcp 8088 and nothing else."
  }

  assert {
    condition     = join(",", [for a in google_compute_firewall.ssh_from_iap.allow : "${a.protocol}:${join("+", a.ports)}"]) == "tcp:22"
    error_message = "The SSH rule must admit tcp 22 and nothing else."
  }

  # They apply to the VM's account, not to a tag that an instance editor can set.
  assert {
    condition = alltrue([
      for f in [google_compute_firewall.api_from_iap, google_compute_firewall.web_from_iap, google_compute_firewall.ssh_from_iap] :
      join(",", tolist(f.target_service_accounts)) == "gembo-vm@test-project.iam.gserviceaccount.com" && try(length(f.target_tags), 0) == 0
    ])
    error_message = "The rules must name the VM's service account."
  }

  assert {
    condition     = google_compute_firewall.deny_ingress.priority > google_compute_firewall.api_from_iap.priority && google_compute_firewall.deny_ingress.priority > google_compute_firewall.web_from_iap.priority && length(google_compute_firewall.deny_ingress.allow) == 0
    error_message = "Everything else is denied, below the rules that admit IAP."
  }

  # The one public address is the reserved one, and no rule admits the internet.
  assert {
    condition     = length(google_compute_instance.prod.network_interface[0].access_config) == 1 && google_compute_instance.prod.network_interface[0].access_config[0].nat_ip == google_compute_address.egress.address
    error_message = "The VM's only public address must be the reserved one."
  }

  assert {
    condition     = google_compute_address.egress.address_type == "EXTERNAL" && google_compute_address.api.address_type == "INTERNAL"
    error_message = "The egress address is public and the API's is internal."
  }

  # The API is published on the VM's internal address, never on every interface.
  assert {
    condition     = google_compute_instance.prod.metadata["gembo-api-bind"] == google_compute_address.api.address && google_compute_instance.prod.metadata["gembo-api-bind"] != "0.0.0.0"
    error_message = "The API must be bound to the internal address."
  }

  assert {
    condition     = google_compute_instance.prod.metadata["gembo-web-port"] == "8088"
    error_message = "The VM must be told the web app's port, which the firewall admits."
  }
}

run "the_vm_is_a_plain_one_that_cannot_be_logged_into_by_key" {
  command = apply

  assert {
    condition     = google_compute_instance.prod.metadata["enable-oslogin"] == "TRUE" && google_compute_instance.prod.metadata["block-project-ssh-keys"] == "TRUE"
    error_message = "Logging in is decided by IAM (OS Login), not by keys."
  }

  assert {
    condition     = google_compute_instance.prod.service_account[0].email == "gembo-vm@test-project.iam.gserviceaccount.com"
    error_message = "The VM must run as gembo-vm, the account that can add to the backup bucket."
  }

  # Not Spot: it must not be taken away under an open position.
  assert {
    condition     = google_compute_instance.prod.scheduling[0].provisioning_model == "STANDARD" && !google_compute_instance.prod.scheduling[0].preemptible && google_compute_instance.prod.scheduling[0].automatic_restart
    error_message = "The VM must not be Spot or preemptible."
  }

  assert {
    condition     = google_compute_instance.prod.shielded_instance_config[0].enable_secure_boot && google_compute_instance.prod.shielded_instance_config[0].enable_vtpm && google_compute_instance.prod.shielded_instance_config[0].enable_integrity_monitoring
    error_message = "The VM must be a shielded one."
  }

  assert {
    condition     = google_compute_instance.prod.deletion_protection && !google_compute_instance.prod.can_ip_forward
    error_message = "Replacing the VM must be a decision."
  }

  assert {
    condition     = endswith(google_compute_instance.prod.zone, "-b") && startswith(google_compute_instance.prod.zone, "europe-west1")
    error_message = "The VM must be in europe-west1, which has non-US egress."
  }
}

run "the_vm_reads_its_secrets_and_holds_none" {
  command = apply

  assert {
    condition = alltrue([
      for k, m in google_secret_manager_secret_iam_member.vm_reads :
      m.role == "roles/secretmanager.secretAccessor" && m.member == "serviceAccount:gembo-vm@test-project.iam.gserviceaccount.com"
    ]) && length(google_secret_manager_secret_iam_member.vm_reads) == 7
    error_message = "The VM must be able to read each of the seven secrets, and only read."
  }

  # The secrets stay in the project's region.
  assert {
    condition = alltrue([
      for k, s in google_secret_manager_secret.prod :
      length(s.replication[0].auto) == 0 && s.replication[0].user_managed[0].replicas[0].location == "europe-west1"
    ])
    error_message = "A secret must be kept in the VM's region only."
  }

  # The VM is told the names of the secrets, never a value.
  assert {
    condition = alltrue([
      for k in [
        "gembo-secret-database-url", "gembo-secret-auth-jwt-secret", "gembo-secret-auth-admin-jwt-secret",
        "gembo-secret-credentials-encryption-key", "gembo-secret-notifications-encryption-key",
        "gembo-secret-transfer-keys-public-key", "gembo-secret-transfer-keys-private-key",
      ] :
      startswith(google_compute_instance.prod.metadata[k], "gembo-")
    ])
    error_message = "The instance must name each secret for the startup script."
  }
}

run "the_stack_starts_with_trading_off" {
  command = apply

  # The order guard's mode and switches are the compose file's: off. Nothing
  # here sets them, and the startup script writes none of them (the owner does,
  # in the first-live checklist, #79).
  assert {
    condition     = !strcontains(google_compute_instance.prod.metadata_startup_script, "ORDER_GUARD")
    error_message = "The startup script must not set the order guard: it stays off until the checklist."
  }

  assert {
    condition     = google_compute_instance.prod.metadata["gembo-exchanges"] == "bybit,binance,okx"
    error_message = "Production reads the three venues it trades on (decision 2 of #158)."
  }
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
