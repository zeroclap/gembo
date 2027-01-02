# Who can reach the production API (issue #75): the operators list grants the
# tunnel to the API and no SSH. Offline: the provider is mocked, so this needs
# no credentials and changes nothing.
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
    email = "gembo-vm@test-project.iam.gserviceaccount.com"
  }
}

override_resource {
  target = google_project_iam_custom_role.api_tunnel
  values = {
    name = "projects/test-project/roles/gemboApiTunnelUser"
  }
}

variables {
  project_id = "test-project"
  operators  = ["alice@example.com", "bob@example.org"]
}

run "an_operator_gets_the_tunnel_to_the_api_port_only" {
  command = apply

  assert {
    condition     = length(google_iap_tunnel_instance_iam_member.operator_tunnel) == 2
    error_message = "Each operator needs the tunnel."
  }

  assert {
    condition = alltrue([
      for k, m in google_iap_tunnel_instance_iam_member.operator_tunnel :
      m.role == "roles/iap.tunnelResourceAccessor" &&
      m.member == "user:${k}" &&
      length(m.condition) == 1 &&
      m.condition[0].expression == "destination.port == 8080 || destination.port == 8088"
    ])
    error_message = "The tunnel must be limited to ports 8080 and 8088, the API's and the web app's, so that SSH on port 22 is not an operator's."
  }

  # On the VM, not on the project: the tunnel to any other machine is not theirs.
  assert {
    condition = alltrue([
      for k, m in google_iap_tunnel_instance_iam_member.operator_tunnel :
      m.instance == google_compute_instance.prod.name && m.zone == google_compute_instance.prod.zone
    ])
    error_message = "The tunnel grant must be on the VM."
  }
}

run "an_operator_gets_no_ssh_and_no_control_of_the_vm" {
  command = apply

  # Every grant to an operator is one of the two resources. This lists their roles.
  assert {
    condition     = output.operator_roles == toset(["roles/iap.tunnelResourceAccessor", "projects/test-project/roles/gemboApiTunnelUser"])
    error_message = "An operator must have the tunnel and the lookup of the VM, and nothing else."
  }

  # The lookup is read only, and none of it is login, a change, or a secret.
  assert {
    condition     = toset(google_project_iam_custom_role.api_tunnel.permissions) == toset(["compute.instances.get", "compute.instances.list"])
    error_message = "The lookup role must hold exactly what `gcloud compute start-iap-tunnel` needs to find the VM."
  }

  assert {
    condition = !anytrue([
      for p in google_project_iam_custom_role.api_tunnel.permissions :
      can(regex("osLogin|osAdminLogin|setMetadata|setIamPolicy|instances\\.(start|stop|reset|delete|update|setServiceAccount)|secretmanager|storage|iap\\.tunnelInstances", p))
    ])
    error_message = "The lookup role must not allow login, a change to the VM, a secret or a backup."
  }

  assert {
    condition = alltrue([
      for k, m in google_project_iam_member.operator_finds_the_vm :
      m.role == google_project_iam_custom_role.api_tunnel.name && m.member == "user:${k}"
    ]) && length(google_project_iam_member.operator_finds_the_vm) == 2
    error_message = "Each operator gets the lookup role and no other project role."
  }

  # SSH is open to IAP's range for the owner. It is the port condition above,
  # and the absence of any OS Login grant, that keeps it from the operators.
  assert {
    condition     = join(",", [for a in google_compute_firewall.ssh_from_iap.allow : join("+", a.ports)]) == "22"
    error_message = "SSH stays a rule of its own, so that it can be closed alone."
  }
}

run "no_operators_no_grants" {
  command = apply

  variables {
    operators = []
  }

  assert {
    condition     = length(google_iap_tunnel_instance_iam_member.operator_tunnel) == 0 && length(google_project_iam_member.operator_finds_the_vm) == 0 && length(output.operator_roles) == 0
    error_message = "An empty list must grant nothing."
  }
}

run "an_operator_is_a_plain_email_address" {
  command = plan

  variables {
    operators = ["group:everyone@example.com"]
  }

  expect_failures = [var.operators]
}

run "everyone_is_not_an_operator" {
  command = plan

  variables {
    operators = ["allUsers"]
  }

  expect_failures = [var.operators]
}
