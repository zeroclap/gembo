# Who the public CI's runner is, and what it reaches, in a project it shares
# with the private CI (issue #72). Offline: the provider is mocked, so this
# needs no credentials and changes nothing.
#
#   terraform init -backend=false && terraform test

mock_provider "google" {}

variables {
  project_id = "test-project"
}

run "only_main_can_become_the_runner" {
  command = plan

  assert {
    condition     = google_iam_workload_identity_pool_provider.github.attribute_condition == "assertion.repository_owner == \"zeroclap\" && assertion.repository == \"zeroclap/gembo\" && assertion.ref == \"refs/heads/main\""
    error_message = "A workflow outside main of zeroclap/gembo could get the runner's role."
  }
}

run "runner_develops_its_own_job" {
  command = plan

  assert {
    condition     = toset([for m in google_cloud_run_v2_job_iam_member.runner_run_developer : m.name]) == toset(["ci-egress-e2e-public"])
    error_message = "The runner's run.developer grant is not on exactly its job."
  }
}

run "runner_reads_its_own_logs_only" {
  command = plan

  assert {
    condition     = google_logging_project_sink.ci_egress.filter == "resource.type=\"cloud_run_job\" AND resource.labels.job_name=\"ci-egress-e2e-public\""
    error_message = "The sink must route the ci-egress job by name, and nothing else."
  }

  assert {
    condition     = google_project_iam_member.runner_logs_accessor.role == "roles/logging.viewAccessor" && one(google_project_iam_member.runner_logs_accessor.condition).expression == "resource.name == \"projects/test-project/locations/europe-west1/buckets/ci-egress/views/_AllLogs\""
    error_message = "The runner's log access is not limited to the ci-egress bucket's view."
  }
}

run "registry_keeps_the_newest_images_and_drops_the_rest" {
  command = plan

  assert {
    condition     = one([for p in google_artifact_registry_repository.ci_egress.cleanup_policies : one(p.most_recent_versions).keep_count if p.action == "KEEP"]) == 10
    error_message = "The registry must keep the ten newest images: the job runs one of them."
  }

  assert {
    condition     = toset([for p in google_artifact_registry_repository.ci_egress.cleanup_policies : p.id if p.action == "DELETE"]) == toset(["delete-untagged", "delete-old"])
    error_message = "Without both delete rules the registry grows with every run."
  }
}
