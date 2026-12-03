# Non-US egress for CI (issue #4).
#
# Decision: a Cloud Run Job, not a GCE just-in-time runner. A Cloud Run Job
# scales to zero between runs (no VM to boot, register, and tear down), bills
# only for the seconds a job actually executes, and a finished execution
# leaves nothing running — the acceptance criterion "runner is gone after the
# job finishes" holds by construction instead of needing a self-delete step.
# The tradeoff is that the job is a plain container, not a registered GitHub
# Actions runner: the workflow authenticates to GCP from a GitHub-hosted
# runner via Workload Identity Federation (no long-lived key) and tells Cloud
# Run to execute the job, then reads back its logs. The job itself carries no
# exchange or account credentials and no production access — only public
# internet egress from a non-US region.
#
# The project is shared with the private CI (issue #72), which keeps trading
# keys for test accounts in it. So no grant here reaches the project as a
# whole: the runner reaches its own two jobs, its own image repository and its
# own logs, and only a workflow on main can become the runner.

locals {
  # Workload Identity Federation subject/condition inputs. GitHub's OIDC
  # token sets `repository` to the base repository for both `push` and
  # `pull_request` events; fork PRs cannot obtain a token here at all because
  # GitHub refuses to mint one for a job that requests `id-token: write`
  # under a fork-triggered `pull_request` run (not `pull_request_target`).
  # The attribute condition below is defense in depth on top of that.
  #
  # The ref check is the only thing on the GCP side that keeps another branch
  # out. The "ci-egress" GitHub Environment admits main alone, but a workflow
  # on any branch of this repository can simply not use that environment.
  wif_attribute_condition = "assertion.repository_owner == \"${var.github_repository_owner}\" && assertion.repository == \"${var.github_repository}\" && assertion.ref == \"refs/heads/main\""
}

resource "google_project_service" "run" {
  project            = var.project_id
  service            = "run.googleapis.com"
  disable_on_destroy = false
}

resource "google_project_service" "iamcredentials" {
  project            = var.project_id
  service            = "iamcredentials.googleapis.com"
  disable_on_destroy = false
}

resource "google_project_service" "artifactregistry" {
  project            = var.project_id
  service            = "artifactregistry.googleapis.com"
  disable_on_destroy = false
}

# Holds the exchange-probe image used by the Cloud Run Job. Nothing else is
# pushed here.
resource "google_artifact_registry_repository" "ci_egress" {
  project       = var.project_id
  location      = var.region
  repository_id = "ci-egress"
  format        = "DOCKER"
  description   = "exchange-probe image for the non-US egress CI job (issue #4)."
  labels        = var.labels

  depends_on = [google_project_service.artifactregistry]
}

# Identity the Cloud Run Job executes as. It never leaves the project: no
# exchange keys, no production IAM roles.
resource "google_service_account" "runner" {
  project      = var.project_id
  account_id   = "ci-egress-runner"
  display_name = "CI egress probe runner (issue #4)"
}

resource "google_iam_workload_identity_pool" "github" {
  project                   = var.project_id
  workload_identity_pool_id = "github-actions"
  display_name              = "GitHub Actions"
  description               = "Federates GitHub Actions OIDC tokens for the non-US egress CI job. No long-lived keys."

  depends_on = [google_project_service.iamcredentials]
}

resource "google_iam_workload_identity_pool_provider" "github" {
  project                            = var.project_id
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "github"
  display_name                       = "GitHub"

  attribute_mapping = {
    "google.subject"       = "assertion.sub"
    "attribute.repository" = "assertion.repository"
    "attribute.ref"        = "assertion.ref"
  }

  # Restricts token exchange to main of this repository, regardless of what
  # other repositories might later be added to the same GCP project.
  attribute_condition = local.wif_attribute_condition

  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }
}

# Lets only this repository's workflow runs on main (see the provider's
# condition above) impersonate the runner service account — no GitHub Actions
# secret ever holds a GCP key.
resource "google_service_account_iam_member" "wif_binding" {
  service_account_id = google_service_account.runner.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository/${var.github_repository}"
}

# Update, execute and read back its own two jobs, and no other job in the
# project.
resource "google_cloud_run_v2_job_iam_member" "runner_run_developer" {
  for_each = {
    probe = google_cloud_run_v2_job.ci_egress_probe.name
    e2e   = google_cloud_run_v2_job.e2e_public.name
  }

  project  = var.project_id
  location = var.region
  name     = each.value
  role     = "roles/run.developer"
  member   = "serviceAccount:${google_service_account.runner.email}"
}

# ---- Logs ---------------------------------------------------------------------
#
# The two jobs' logs are also routed to a bucket of their own, and the runner
# may read that bucket only. A grant on the project's logs would cover every
# other job's too. The workflows must name the bucket and view when they read.

resource "google_logging_project_bucket_config" "ci_egress" {
  project        = var.project_id
  location       = var.region
  bucket_id      = "ci-egress"
  retention_days = 30
  description    = "Logs of the two ci-egress Cloud Run jobs, and nothing else (issue #72)."
}

resource "google_logging_project_sink" "ci_egress" {
  project     = var.project_id
  name        = "ci-egress-jobs"
  destination = "logging.googleapis.com/${google_logging_project_bucket_config.ci_egress.id}"

  # Jobs are named one by one: a pattern could pick up another configuration's
  # job and hand its logs to this runner.
  filter = "resource.type=\"cloud_run_job\" AND (resource.labels.job_name=\"${google_cloud_run_v2_job.ci_egress_probe.name}\" OR resource.labels.job_name=\"${google_cloud_run_v2_job.e2e_public.name}\")"

  unique_writer_identity = true
}

resource "google_project_iam_member" "runner_logs_accessor" {
  project = var.project_id
  role    = "roles/logging.viewAccessor"
  member  = "serviceAccount:${google_service_account.runner.email}"

  # Without the condition this role reads every view in the project.
  condition {
    title      = "ci-egress-logs-only"
    expression = "resource.name == \"projects/${var.project_id}/locations/${var.region}/buckets/${google_logging_project_bucket_config.ci_egress.bucket_id}/views/_AllLogs\""
  }
}

resource "google_cloud_run_v2_job" "ci_egress_probe" {
  project  = var.project_id
  name     = "ci-egress-probe"
  location = var.region
  labels   = var.labels

  # This job is disposable CI infra recreated on every image/config change
  # (see README: "gone after job finishes"); it holds no state worth
  # protecting, so don't block replacement on accidental-deletion guards.
  deletion_protection = false

  template {
    template {
      service_account = google_service_account.runner.email
      timeout         = "${var.job_timeout_seconds}s"
      max_retries     = 0

      containers {
        image = var.runner_image
        args  = var.probe_args

        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }
      }
    }
  }

  depends_on = [google_project_service.run]
}

# ---- Live public-data e2e (issue #7) -----------------------------------------
#
# A second Cloud Run Job, in the same non-US region and as the same service
# account, that runs `e2e-public -mode live`: a throwaway Redis plus the real
# collector and API against the real Bybit public endpoints, no credentials.
#
# The e2e-live workflow builds one image per commit, pushes it to the registry
# above, points this job at it, and executes it, so the run judges exactly the
# commit that triggered it. That needs two permissions beyond the probe job:
# push to this one repository, and act as the runner service account (Cloud Run
# requires actAs on the job's service account to update the job).

resource "google_artifact_registry_repository_iam_member" "runner_writer" {
  project    = var.project_id
  location   = google_artifact_registry_repository.ci_egress.location
  repository = google_artifact_registry_repository.ci_egress.name
  role       = "roles/artifactregistry.writer"
  member     = "serviceAccount:${google_service_account.runner.email}"
}

resource "google_service_account_iam_member" "runner_acts_as_self" {
  service_account_id = google_service_account.runner.name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.runner.email}"
}

resource "google_cloud_run_v2_job" "e2e_public" {
  project  = var.project_id
  name     = "ci-egress-e2e-public"
  location = var.region
  labels   = var.labels

  # Disposable CI infra, like the probe job above.
  deletion_protection = false

  template {
    template {
      service_account = google_service_account.runner.email
      timeout         = "${var.e2e_timeout_seconds}s"
      max_retries     = 0

      containers {
        # Placeholder so the job can be created before the first image exists.
        # The e2e-live workflow replaces it on every run.
        image = var.e2e_placeholder_image

        resources {
          limits = {
            cpu    = "2"
            memory = "2Gi"
          }
        }
      }
    }
  }

  lifecycle {
    # Do not let a later `terraform apply` revert what the workflow's
    # `gcloud run jobs update` set: the image, and gcloud's own name and version.
    ignore_changes = [template[0].template[0].containers[0].image, client, client_version]
  }

  depends_on = [google_project_service.run]
}
