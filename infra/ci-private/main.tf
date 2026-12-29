# The runner for private tests (issue #72): a Cloud Run Job that holds the keys
# of the CI test accounts and reaches the venues from one fixed address.
#
# It shares a GCP project with the public CI (infra/ci-egress), so it is kept
# apart inside it: its own service accounts, Workload Identity pool, image
# repository, log bucket and network. Every grant is on one of those resources.
# None is on the project, whose grants lose one instead: see "The default
# compute account" below.
#
# The keys are only as safe as the door to the workflow's account. That account
# cannot read a secret, but it chooses the image the job runs, and the job can
# read them. See "Who can reach the keys" in README.md.

locals {
  # Also the job's name in the log filter. The filter cannot refer to the job
  # itself, because the logs are routed before the job exists.
  name = "ci-private"

  # Names GitHub must match: the approval environment and the workflow file.
  github_environment = "ci-private"
  github_workflow    = "ci-private.yml"

  # Two kinds of run may become the workflow's account (issue #72):
  #   - a job that passed the ci-private environment, which the owner approves;
  #   - ci-private.yml itself running on main, which needs no approval.
  # A fork PR gets no OIDC token at all. GitHub leaves the environment claim
  # out of a job that names no environment, hence has().
  #
  # The first kind rests on the environment having a required reviewer. A job
  # that names an environment which does not exist creates it, with no rules,
  # so the environment comes before this configuration (README, step 1).
  wif_attribute_condition = "assertion.repository_id == \"${var.github_repository_id}\" && assertion.repository == \"${var.github_repository}\" && ((has(assertion.environment) && assertion.environment == \"${local.github_environment}\") || (assertion.ref == \"refs/heads/main\" && assertion.workflow_ref == \"${var.github_repository}/.github/workflows/${local.github_workflow}@refs/heads/main\"))"

  # The variables private-smoke reads each venue's key from
  # (backend/cmd/private-smoke). Each has a secret of its own.
  venue_keys = {
    bybit   = ["CI_BYBIT_API_KEY", "CI_BYBIT_API_SECRET"]
    binance = ["CI_BINANCE_API_KEY", "CI_BINANCE_API_SECRET"]
    okx     = ["CI_OKX_API_KEY", "CI_OKX_API_SECRET", "CI_OKX_API_PASSPHRASE"]
    # The main wallet's address, and the private key of an API wallet made for it.
    aster       = ["CI_ASTER_API_KEY", "CI_ASTER_API_SECRET"]
    hyperliquid = ["CI_HYPERLIQUID_API_KEY", "CI_HYPERLIQUID_API_SECRET"]
    whitebit    = ["CI_WHITEBIT_API_KEY", "CI_WHITEBIT_API_SECRET"]
  }
  # CI_BYBIT_API_KEY is kept in ci-private-bybit-api-key.
  secret_ids = {
    for name in flatten(values(local.venue_keys)) :
    name => "${local.name}-${replace(lower(trimprefix(name, "CI_")), "_", "-")}"
  }
  mounted_keys = flatten([for v in var.venues : local.venue_keys[v]])

  job_log_filter = "resource.type=\"cloud_run_job\" AND resource.labels.job_name=\"${local.name}\""
}

resource "google_project_service" "apis" {
  for_each = toset([
    "artifactregistry.googleapis.com",
    "cloudresourcemanager.googleapis.com",
    "compute.googleapis.com",
    "iam.googleapis.com",
    "iamcredentials.googleapis.com",
    "logging.googleapis.com",
    "run.googleapis.com",
    "secretmanager.googleapis.com",
    "sts.googleapis.com",
  ])

  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

# ---- The default compute account ----------------------------------------------
#
# GCP gives it roles/editor unless told not to. Editor cannot read a secret, but
# it can create a job that runs as the key reader. Nothing here runs as it. This
# takes the role away, and a later plan proposes it again if the role comes back.
# Destroying it does not give the role back.
#
# The account's address comes from the project number, so it is known when the
# plan is read, and nothing fails if the account has been deleted.

data "google_project" "this" {
  project_id = var.project_id
}

resource "google_project_iam_member_remove" "default_compute_editor" {
  project = var.project_id
  role    = "roles/editor"
  member  = "serviceAccount:${data.google_project.this.number}-compute@developer.gserviceaccount.com"

  depends_on = [google_project_service.apis]
}

# ---- Identities ---------------------------------------------------------------

# What the GitHub workflow acts as: it pushes the image, and updates and runs
# the job. It has no grant on any secret or log.
resource "google_service_account" "workflow" {
  project      = var.project_id
  account_id   = "${local.name}-workflow"
  display_name = "Private CI workflow (issue #72)"

  depends_on = [google_project_service.apis]
}

# What the job runs as. Its only grants are on the nine key secrets.
resource "google_service_account" "job" {
  project      = var.project_id
  account_id   = "${local.name}-job"
  display_name = "Private CI job (issue #72)"

  depends_on = [google_project_service.apis]
}

# A pool of its own. A principal is named by its pool, so a token exchanged
# through the public CI's pool cannot become the workflow account here.
resource "google_iam_workload_identity_pool" "github" {
  project                   = var.project_id
  workload_identity_pool_id = local.name
  display_name              = "Private CI"
  description               = "GitHub Actions OIDC tokens for the private CI only (issue #72)."

  depends_on = [google_project_service.apis]
}

resource "google_iam_workload_identity_pool_provider" "github" {
  project                            = var.project_id
  workload_identity_pool_id          = google_iam_workload_identity_pool.github.workload_identity_pool_id
  workload_identity_pool_provider_id = "github"
  display_name                       = "GitHub"

  attribute_mapping = {
    "google.subject"       = "assertion.sub"
    "attribute.repository" = "assertion.repository"
  }

  attribute_condition = local.wif_attribute_condition

  oidc {
    issuer_uri = "https://token.actions.githubusercontent.com"
  }
}

# Every token the provider lets through, and no other, can become the workflow
# account. The condition above is what narrows it.
resource "google_service_account_iam_member" "wif_binding" {
  service_account_id = google_service_account.workflow.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github.name}/attribute.repository/${var.github_repository}"
}

# ---- What the workflow account may do -----------------------------------------

resource "google_artifact_registry_repository_iam_member" "workflow_writer" {
  project    = var.project_id
  location   = google_artifact_registry_repository.ci_private.location
  repository = google_artifact_registry_repository.ci_private.name
  role       = "roles/artifactregistry.writer"
  member     = "serviceAccount:${google_service_account.workflow.email}"
}

resource "google_cloud_run_v2_job_iam_member" "workflow_run_developer" {
  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_job.ci_private.name
  role     = "roles/run.developer"
  member   = "serviceAccount:${google_service_account.workflow.email}"
}

# Cloud Run requires actAs on a job's service account to update the job.
resource "google_service_account_iam_member" "workflow_acts_as_job" {
  service_account_id = google_service_account.job.name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${google_service_account.workflow.email}"
}

# ---- Keys ---------------------------------------------------------------------
#
# The secrets only, never a version: the owner adds the values by hand, so they
# do not reach Terraform state.

resource "google_secret_manager_secret" "key" {
  for_each = local.secret_ids

  project   = var.project_id
  secret_id = each.value
  labels    = var.labels

  replication {
    auto {}
  }

  depends_on = [google_project_service.apis]
}

resource "google_secret_manager_secret_iam_member" "job_reads_key" {
  for_each = google_secret_manager_secret.key

  project   = var.project_id
  secret_id = each.value.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.job.email}"
}

# ---- Network: one fixed address -----------------------------------------------
#
# All of the job's traffic goes into this network and out through Cloud NAT, so
# the venues see one address, which each key is bound to.

resource "google_compute_network" "ci_private" {
  project                 = var.project_id
  name                    = local.name
  auto_create_subnetworks = false

  depends_on = [google_project_service.apis]
}

resource "google_compute_subnetwork" "ci_private" {
  project = var.project_id
  name    = local.name
  region  = var.region
  network = google_compute_network.ci_private.id
  # /26 is the smallest Cloud Run takes for a job.
  ip_cidr_range = "10.72.0.0/26"
}

resource "google_compute_address" "egress" {
  project      = var.project_id
  name         = "${local.name}-egress"
  region       = var.region
  address_type = "EXTERNAL"
  description  = "The private CI's only public address. Venue keys are bound to it (issue #72)."

  depends_on = [google_project_service.apis]
}

resource "google_compute_router" "ci_private" {
  project = var.project_id
  name    = local.name
  region  = var.region
  network = google_compute_network.ci_private.id
}

resource "google_compute_router_nat" "ci_private" {
  project                            = var.project_id
  name                               = local.name
  router                             = google_compute_router.ci_private.name
  region                             = var.region
  nat_ip_allocate_option             = "MANUAL_ONLY"
  nat_ips                            = [google_compute_address.egress.self_link]
  source_subnetwork_ip_ranges_to_nat = "LIST_OF_SUBNETWORKS"

  subnetwork {
    name                    = google_compute_subnetwork.ci_private.id
    source_ip_ranges_to_nat = ["ALL_IP_RANGES"]
  }
}

# ---- Images -------------------------------------------------------------------

resource "google_artifact_registry_repository" "ci_private" {
  project       = var.project_id
  location      = var.region
  repository_id = local.name
  format        = "DOCKER"
  description   = "Private-test images, one per tested commit (issue #72)."
  labels        = var.labels

  # An image is pushed per tested commit. A version that either rule keeps
  # stays, so this removes only what is both old and not among the last ten.
  cleanup_policies {
    id     = "keep-recent"
    action = "KEEP"
    most_recent_versions {
      keep_count = 10
    }
  }
  cleanup_policies {
    id     = "delete-old"
    action = "DELETE"
    condition {
      older_than = "2592000s" # 30 days
    }
  }

  depends_on = [google_project_service.apis]
}

# ---- Logs ---------------------------------------------------------------------
#
# The job's logs may hold balances, order IDs and P&L. They go to this bucket
# and, by the exclusion below, not to _Default, which anyone with a project-wide
# read role can read.

resource "google_logging_project_bucket_config" "ci_private" {
  project        = var.project_id
  location       = var.region
  bucket_id      = local.name
  retention_days = 30
  description    = "Logs of the private CI job, and nothing else (issue #72)."

  depends_on = [google_project_service.apis]
}

resource "google_logging_project_sink" "ci_private" {
  project                = var.project_id
  name                   = "${local.name}-job"
  destination            = "logging.googleapis.com/${google_logging_project_bucket_config.ci_private.id}"
  filter                 = local.job_log_filter
  unique_writer_identity = true
}

# A project exclusion applies to the _Default sink only, so the sink above
# still receives these entries.
resource "google_logging_project_exclusion" "ci_private" {
  project     = var.project_id
  name        = "${local.name}-job"
  filter      = local.job_log_filter
  description = "Keeps the private CI job's logs out of _Default (issue #72)."

  depends_on = [google_logging_project_sink.ci_private]
}

# ---- Job ----------------------------------------------------------------------

resource "google_cloud_run_v2_job" "ci_private" {
  project  = var.project_id
  name     = local.name
  location = var.region
  labels   = var.labels

  # Disposable CI infra, like the ci-egress jobs: it holds no state.
  deletion_protection = false

  template {
    task_count = 1

    template {
      service_account = google_service_account.job.email
      timeout         = "${var.job_timeout_seconds}s"
      # A retry could repeat what the first attempt did on an account.
      max_retries = 0

      vpc_access {
        egress = "ALL_TRAFFIC"
        network_interfaces {
          network    = google_compute_network.ci_private.id
          subnetwork = google_compute_subnetwork.ci_private.id
        }
      }

      containers {
        image = var.image

        # The job checks that it leaves from the reserved address before it
        # uses a key. Every private image takes both flags. An execution must not
        # override the args: the workflow gives a run's venues and e2e-private's
        # run flags as environment variables instead (ci-private.yml).
        args = concat(
          ["-expect-ip=${google_compute_address.egress.address}"],
          length(var.venues) > 0 ? ["-exchanges=${join(",", var.venues)}"] : [],
        )

        dynamic "env" {
          for_each = local.mounted_keys
          content {
            name = env.value
            value_source {
              secret_key_ref {
                secret  = google_secret_manager_secret.key[env.value].secret_id
                version = "latest"
              }
            }
          }
        }

        # Room for what e2e-private runs inside the job: Redis, Postgres, five
        # services and itself (issues #73, #74). See the variables.
        resources {
          limits = {
            cpu    = var.job_cpu
            memory = var.job_memory
          }
        }
      }
    }
  }

  lifecycle {
    # Do not let a later `terraform apply` revert what `gcloud run jobs update`
    # set: the image, and gcloud's own name and version.
    ignore_changes = [template[0].template[0].containers[0].image, client, client_version]
  }

  # The job must not exist before its logs are routed, its keys are readable
  # and its traffic has a way out.
  depends_on = [
    google_compute_router_nat.ci_private,
    google_logging_project_exclusion.ci_private,
    google_secret_manager_secret_iam_member.job_reads_key,
  ]
}
