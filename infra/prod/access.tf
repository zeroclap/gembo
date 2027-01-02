# Who can reach the production API (issue #75).
#
# Nothing listens on the internet. An operator opens an IAP TCP tunnel to the
# API port of the VM (`make tunnel`) and uses `gembo` through it, or to the web
# app's (`make web-tunnel`, issue #396) and uses it in a browser. Being on the
# operators list gives that and nothing else:
#
#   - the tunnel, to ports 8080 and 8088 and no other (an IAM condition on the
#     grant);
#   - the right to read what the VM is, which `gcloud compute start-iap-tunnel`
#     needs to find it, and nothing that changes it.
#
# The operator has no SSH to the VM (no OS Login role), cannot start or stop it,
# and cannot read a secret or a backup. SSH, `make up` and `make down` are the
# owner's: the project owner role includes them.
#
# Everything an operator is granted is one of the two resources below, and
# `operator_roles` lists the roles of both. tests/access.tftest.hcl holds it to
# exactly those two. A new grant for operators goes in this file and in the test.

resource "google_project_iam_custom_role" "api_tunnel" {
  project     = var.project_id
  role_id     = "gemboApiTunnelUser"
  title       = "Gembo API tunnel user"
  description = "Find the production VM, which opening a tunnel to its API needs. Changes nothing."

  # What `gcloud compute start-iap-tunnel` calls besides the tunnel itself.
  # https://cloud.google.com/iap/docs/using-tcp-forwarding
  permissions = [
    "compute.instances.get",
    "compute.instances.list",
  ]

  depends_on = [google_project_service.vm]
}

resource "google_project_iam_member" "operator_finds_the_vm" {
  for_each = toset(var.operators)

  project = var.project_id
  role    = google_project_iam_custom_role.api_tunnel.name
  member  = "user:${each.value}"
}

resource "google_iap_tunnel_instance_iam_member" "operator_tunnel" {
  for_each = toset(var.operators)

  project  = var.project_id
  zone     = google_compute_instance.prod.zone
  instance = google_compute_instance.prod.name
  role     = "roles/iap.tunnelResourceAccessor"
  member   = "user:${each.value}"

  # IAP can be asked for any port the firewall allows. This limits an operator
  # to the API's and the web app's, so that the SSH rule is not theirs even when
  # it is open. A browser session may do no more than a token may.
  condition {
    title      = "api_and_web_ports_only"
    expression = "destination.port == ${local.api_port} || destination.port == ${local.web_port}"
  }
}
