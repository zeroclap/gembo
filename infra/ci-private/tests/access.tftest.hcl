# Who can get at the private CI's keys, logs and network (issue #72), and how the
# job is sized (issue #74). Offline: the provider is mocked, so this needs no
# credentials and changes nothing.
#
#   terraform init -backend=false && terraform test

mock_provider "google" {}

# Values the cloud would assign, fixed so that the assertions can tell the two
# accounts apart.
override_data {
  target = data.google_project.this
  values = {
    number = "123456789012"
  }
}

override_resource {
  target = google_service_account.workflow
  values = {
    email = "ci-private-workflow@test-project.iam.gserviceaccount.com"
    name  = "projects/test-project/serviceAccounts/ci-private-workflow@test-project.iam.gserviceaccount.com"
  }
}

override_resource {
  target = google_service_account.job
  values = {
    email = "ci-private-job@test-project.iam.gserviceaccount.com"
    name  = "projects/test-project/serviceAccounts/ci-private-job@test-project.iam.gserviceaccount.com"
  }
}

override_resource {
  target = google_iam_workload_identity_pool.github
  values = {
    name = "projects/1/locations/global/workloadIdentityPools/ci-private"
  }
}

override_resource {
  target = google_compute_address.egress
  values = {
    address   = "203.0.113.10"
    self_link = "projects/test-project/regions/europe-west1/addresses/ci-private-egress"
  }
}

override_resource {
  target = google_compute_subnetwork.ci_private
  values = {
    id = "projects/test-project/regions/europe-west1/subnetworks/ci-private"
  }
}

override_resource {
  target = google_logging_project_bucket_config.ci_private
  values = {
    id = "projects/test-project/locations/europe-west1/buckets/ci-private"
  }
}

variables {
  project_id = "test-project"
  image      = "example.invalid/private-smoke:test"
}

run "only_an_approved_job_or_the_workflow_on_main_gets_in" {
  command = apply

  assert {
    condition     = google_iam_workload_identity_pool_provider.github.attribute_condition == "assertion.repository_id == \"1444947199\" && assertion.repository == \"zeroclap/gembo\" && ((has(assertion.environment) && assertion.environment == \"ci-private\") || (assertion.ref == \"refs/heads/main\" && assertion.workflow_ref == \"zeroclap/gembo/.github/workflows/ci-private.yml@refs/heads/main\"))"
    error_message = "A run that is neither approved nor ci-private.yml on main could get the workflow account."
  }

  assert {
    condition     = google_service_account_iam_member.wif_binding.service_account_id == google_service_account.workflow.name && google_service_account_iam_member.wif_binding.member == "principalSet://iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/ci-private/attribute.repository/zeroclap/gembo"
    error_message = "GitHub must get the workflow account, through the private CI's own pool."
  }
}

run "workflow_account_is_held_to_its_own_job_repository_and_job_account" {
  command = apply

  assert {
    condition     = google_cloud_run_v2_job_iam_member.workflow_run_developer.name == "ci-private" && google_cloud_run_v2_job_iam_member.workflow_run_developer.role == "roles/run.developer" && google_cloud_run_v2_job_iam_member.workflow_run_developer.member == "serviceAccount:ci-private-workflow@test-project.iam.gserviceaccount.com"
    error_message = "run.developer belongs to the workflow account, on the private job."
  }

  assert {
    condition     = google_artifact_registry_repository.ci_private.repository_id == "ci-private" && google_artifact_registry_repository_iam_member.workflow_writer.repository == google_artifact_registry_repository.ci_private.name && google_artifact_registry_repository_iam_member.workflow_writer.role == "roles/artifactregistry.writer"
    error_message = "The workflow account pushes to the private CI's own repository."
  }

  assert {
    condition     = google_service_account_iam_member.workflow_acts_as_job.service_account_id == google_service_account.job.name && google_service_account_iam_member.workflow_acts_as_job.role == "roles/iam.serviceAccountUser" && google_service_account_iam_member.workflow_acts_as_job.member == "serviceAccount:ci-private-workflow@test-project.iam.gserviceaccount.com"
    error_message = "The workflow account acts as the job account only."
  }
}

run "only_the_job_account_reads_the_keys" {
  command = apply

  assert {
    condition = toset([for s in google_secret_manager_secret.key : s.secret_id]) == toset([
      "ci-private-aster-api-key",
      "ci-private-aster-api-secret",
      "ci-private-binance-api-key",
      "ci-private-binance-api-secret",
      "ci-private-bybit-api-key",
      "ci-private-bybit-api-secret",
      "ci-private-hyperliquid-api-key",
      "ci-private-hyperliquid-api-secret",
      "ci-private-okx-api-key",
      "ci-private-okx-api-passphrase",
      "ci-private-okx-api-secret",
      "ci-private-whitebit-api-key",
      "ci-private-whitebit-api-secret",
    ])
    error_message = "There must be one secret for each of the thirteen keys."
  }

  assert {
    condition     = length(google_secret_manager_secret_iam_member.job_reads_key) == 13 && alltrue([for m in google_secret_manager_secret_iam_member.job_reads_key : m.role == "roles/secretmanager.secretAccessor" && m.member == "serviceAccount:ci-private-job@test-project.iam.gserviceaccount.com"])
    error_message = "Every secret is readable by the job account, and only by it."
  }
}

run "default_compute_account_loses_editor" {
  command = apply

  assert {
    condition     = google_project_iam_member_remove.default_compute_editor.project == "test-project" && google_project_iam_member_remove.default_compute_editor.role == "roles/editor" && google_project_iam_member_remove.default_compute_editor.member == "serviceAccount:123456789012-compute@developer.gserviceaccount.com"
    error_message = "With Editor, the default compute account could create a job that runs as the key reader."
  }
}

run "no_key_is_mounted_until_a_venue_is_listed" {
  command = apply

  assert {
    condition     = length(google_cloud_run_v2_job.ci_private.template[0].template[0].containers[0].env) == 0
    error_message = "A secret has no value until the owner adds one, so the job must not refer to it yet."
  }

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].template[0].containers[0].args == tolist(["-expect-ip=203.0.113.10"])
    error_message = "The job must check that it leaves from the reserved address."
  }
}

run "listed_venues_get_their_own_keys_only" {
  command = apply

  variables {
    venues = ["bybit", "okx"]
  }

  assert {
    condition = tomap({ for e in google_cloud_run_v2_job.ci_private.template[0].template[0].containers[0].env : e.name => e.value_source[0].secret_key_ref[0].secret }) == tomap({
      CI_BYBIT_API_KEY      = "ci-private-bybit-api-key"
      CI_BYBIT_API_SECRET   = "ci-private-bybit-api-secret"
      CI_OKX_API_KEY        = "ci-private-okx-api-key"
      CI_OKX_API_SECRET     = "ci-private-okx-api-secret"
      CI_OKX_API_PASSPHRASE = "ci-private-okx-api-passphrase"
    })
    error_message = "Each listed venue's variables must come from its own secrets, and no others are mounted."
  }

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].template[0].containers[0].args == tolist(["-expect-ip=203.0.113.10", "-exchanges=bybit,okx"])
    error_message = "The job must check the address and read the listed venues."
  }
}

run "unknown_venue_is_refused" {
  command = plan

  variables {
    venues = ["gate"]
  }

  expect_failures = [var.venues]
}

run "venue_listed_twice_is_refused" {
  command = plan

  variables {
    venues = ["bybit", "bybit"]
  }

  expect_failures = [var.venues]
}

run "job_leaves_only_from_the_reserved_address" {
  command = apply

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].template[0].vpc_access[0].egress == "ALL_TRAFFIC" && google_cloud_run_v2_job.ci_private.template[0].template[0].vpc_access[0].network_interfaces[0].subnetwork == google_compute_subnetwork.ci_private.id
    error_message = "All of the job's traffic must go into its own subnet."
  }

  assert {
    condition     = google_compute_router_nat.ci_private.nat_ip_allocate_option == "MANUAL_ONLY" && google_compute_router_nat.ci_private.nat_ips == toset([google_compute_address.egress.self_link]) && one(google_compute_router_nat.ci_private.subnetwork).name == google_compute_subnetwork.ci_private.id
    error_message = "The subnet must leave through the reserved address and no other."
  }
}

run "job_runs_as_its_own_account_and_is_not_retried" {
  command = apply

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].template[0].service_account == "ci-private-job@test-project.iam.gserviceaccount.com"
    error_message = "Only the job account can read the keys, so the job must run as it."
  }

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].task_count == 1 && google_cloud_run_v2_job.ci_private.template[0].template[0].max_retries == 0
    error_message = "A second task or a retry would act twice on the same accounts."
  }
}

run "job_logs_go_to_their_own_bucket_alone" {
  command = apply

  assert {
    condition     = google_logging_project_sink.ci_private.filter == "resource.type=\"cloud_run_job\" AND resource.labels.job_name=\"ci-private\"" && google_logging_project_sink.ci_private.destination == "logging.googleapis.com/projects/test-project/locations/europe-west1/buckets/ci-private"
    error_message = "The job's logs must be routed to its own bucket."
  }

  assert {
    condition     = google_logging_project_exclusion.ci_private.filter == google_logging_project_sink.ci_private.filter
    error_message = "Whatever goes to the private bucket must be kept out of _Default."
  }

  assert {
    condition     = google_cloud_run_v2_job.ci_private.name == "ci-private"
    error_message = "The log filter names the job; they must match."
  }
}

# The job runs e2e-private as well as private-smoke (issue #74): its suites alone
# take up to 45 minutes by default, its cleanup 3 and its start about 4, and it runs Redis,
# Postgres and six processes. A task that Cloud Run kills cannot flatten its
# accounts, so the limit must clear the longest run, and ci-private.yml's
# timeout-minutes (90) must clear the limit.
run "job_has_room_and_time_for_the_longest_private_e2e" {
  command = apply

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].template[0].timeout == "3600s"
    error_message = "The default limit must be an hour: the default e2e-private run needs about 52 minutes."
  }

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].template[0].containers[0].resources[0].limits == tomap({ cpu = "4", memory = "4Gi" })
    error_message = "The job must have the room the stack of e2e-private needs: 4 vCPU and 4 GiB."
  }
}

run "job_limits_can_be_set" {
  command = apply

  variables {
    job_timeout_seconds = 4200
    job_cpu             = "2"
    job_memory          = "3Gi"
  }

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].template[0].timeout == "4200s" && google_cloud_run_v2_job.ci_private.template[0].template[0].containers[0].resources[0].limits == tomap({ cpu = "2", memory = "3Gi" })
    error_message = "The limits must follow the variables."
  }
}

run "job_may_not_outlast_the_workflow" {
  command = plan

  variables {
    job_timeout_seconds = 4201
  }

  expect_failures = [var.job_timeout_seconds]
}

run "job_timeout_too_short_for_a_run_is_refused" {
  command = plan

  variables {
    job_timeout_seconds = 899
  }

  expect_failures = [var.job_timeout_seconds]
}

run "unknown_cpu_is_refused" {
  command = plan

  variables {
    job_cpu = "3"
  }

  expect_failures = [var.job_cpu]
}

run "memory_must_be_written_as_cloud_run_does" {
  command = plan

  variables {
    job_memory = "4GB"
  }

  expect_failures = [var.job_memory]
}

# Every private image gets the address check from the job's own arguments, and
# e2e-private's run flags travel as environment variables of one execution, so
# nothing may be added to the arguments here for a run to replace.
run "job_arguments_are_only_the_address_check_and_the_venues" {
  command = apply

  variables {
    venues = ["bybit", "binance", "okx"]
  }

  assert {
    condition     = google_cloud_run_v2_job.ci_private.template[0].template[0].containers[0].args == tolist(["-expect-ip=203.0.113.10", "-exchanges=bybit,binance,okx"])
    error_message = "The job's arguments must be the address check and the venues, for every private image."
  }

  assert {
    condition     = alltrue([for e in google_cloud_run_v2_job.ci_private.template[0].template[0].containers[0].env : startswith(e.name, "CI_")])
    error_message = "Only the keys are the job's own environment. The run flags (E2E_PRIVATE_*) are set by an execution, so that none can carry over to the next."
  }
}
