# CI egress (issues #4, #7)

Non-US egress for CI. Bybit and Binance geo-block US IPs; GitHub-hosted runners are
US-only, and there is no sandbox or staging environment, so this is provisioned
directly for a dedicated **non-production** GCP project. Its one user is the live
public-data e2e (`.github/workflows/e2e-live.yml`).

## Decision: Cloud Run Job, not a GCE just-in-time runner

Issue #4 offered two options. This picks the Cloud Run Job:

| | Cloud Run Job (chosen) | GCE JIT runner |
|---|---|---|
| Idle cost | $0 — no container runs between jobs | A VM must boot and register before every job |
| "Gone after the job finishes" | True by construction: the execution ends, the container is torn down | Needs a self-delete step in the startup script, and a failure path if it doesn't run |
| Operational surface | One job resource, one container image | VM image, startup script, JIT registration token handling, teardown on failure |
| How it's invoked | `gcloud run jobs execute`, authenticated from a GitHub-hosted runner via Workload Identity Federation | A hosted runner still has to create and poll the VM the same way |

The tradeoff: the job is a plain container, not a registered GitHub Actions
runner. The workflow runs on a GitHub-hosted (US) runner, authenticates to GCP,
tells Cloud Run to execute the job in `europe-west1`, waits for it, and reads back
its logs. The job itself never touches GitHub Actions state and carries no
exchange or account credentials, only public internet egress.

## What this provisions

- An Artifact Registry Docker repository (`ci-egress`) for the per-commit
  `e2e-public` images, with cleanup rules: the ten newest stay, other versions go
  when they are untagged for a day or older than 30 days.
- A service account (`ci-egress-runner`) with nothing granted on the project
  as a whole except a conditional read of its own logs; see "Sharing the
  project with the private CI" below.
- A log bucket (`ci-egress`) and a sink that routes the job's logs to it.
- A Workload Identity Federation pool and provider for GitHub's OIDC issuer,
  scoped by an attribute condition to `github_repository_owner`/
  `github_repository` (default `zeroclap`/`zeroclap/gembo`) and `main`. No GCP
  key is ever stored as a GitHub secret.
- A Cloud Run Job (`ci-egress-e2e-public`); see below.

## The live public-data e2e

The job runs `e2e-public -mode live` (`backend/cmd/e2e-public/README.md`): a
throwaway Redis plus the real collector and API against the real public endpoints
of one venue per execution, with no credentials. Bybit and Binance refuse US
addresses, so their legs also show that the egress is outside the US.

The workflow builds one image per commit (`backend/deployments/Dockerfile`, target
`e2e-public`) and pushes it to the registry above. Then, for each of Bybit, OKX,
Gate and Binance (issues #27, #28), it points the job at that image and executes
it with `-exchange`, so the Terraform job is the same for every venue and each
verdict is about exactly the commit that triggered it. The job is created with
Google's public sample image, and Terraform ignores later image changes.

**Not implemented: live runs on pull requests.** Issue #7 asks for the live e2e
on PRs that touch exchange, collector or store code. It cannot run there as the
egress job is designed in #4: the job executes a prebuilt image from an
environment that only admits `main`. Running PR code live would need per-PR
images and an environment policy that admits PR branches, which gives PR code
(including from branches in this repository) egress from the project. That is an
owner decision, so the live e2e runs after merge instead (push to `main` and
manual dispatch; the daily schedule was disabled), and the deterministic replay
e2e runs on pull requests in `ci.yml`.

## Who can run it

- The workflow has no `pull_request` trigger, and its first job skips unless
  `github.ref` is `refs/heads/main`. The `ci-egress` GitHub Environment
  (owner-configured, Settings → Environments) admits only protected branches.
- The Workload Identity Federation provider's `attribute_condition` only
  accepts tokens whose `repository_owner`/`repository` claims match this
  repository and whose `ref` is `refs/heads/main`, regardless of what else
  might later be federated into the same project.

Only the second stops another branch of this repository: a workflow there can
leave out `environment: ci-egress` and the `if:`.

## Cost estimate

Estimates, not billing data.

- Cloud Run Job: 2 vCPU, 2 GiB, billed only while an execution runs. The four
  venue legs take a few minutes in all, a few US cents per push to `main` before
  the free tier.
- Artifact Registry: grows with the pushes of the last 30 days, bounded by the
  cleanup rules.
- Workload Identity Federation and IAM: no cost.
- Logging: the job's logs are stored in the `ci-egress` bucket as well as in
  `_Default`, kept 30 days. Far inside the free allowance.

## Setting it up

Agents plan; the owner applies (`ROADMAP.md`, operating constraints). Run this
from `infra/ci-egress/`. Replace `PROJECT_ID` and `BILLING_ACCOUNT_ID` with real
values throughout.

### 1. Create the project and enable billing

```bash
gcloud projects create PROJECT_ID --name="gembo-ci-egress"
gcloud billing projects link PROJECT_ID --billing-account=BILLING_ACCOUNT_ID
gcloud config set project PROJECT_ID
```

### 2. Plan and apply

```bash
terraform init
terraform plan -var="project_id=PROJECT_ID" -out=ci-egress.tfplan
# review the plan, then:
terraform apply ci-egress.tfplan
```

### 3. Create the protected `ci-egress` environment

`gh` has no dedicated environment command; use the API. This repo is public,
so deployment branch policies are free (no GitHub Team/Enterprise needed).
Create this **before** step 4 — environment-scoped variables require the
environment to already exist:

```bash
gh api --method PUT repos/zeroclap/gembo/environments/ci-egress \
  --input - <<'JSON'
{
  "deployment_branch_policy": { "protected_branches": true, "custom_branch_policies": false }
}
JSON
```

That restricts the environment to branches with branch protection — `main`
only, if `main` is the sole protected branch. Confirm in Settings →
Environments → ci-egress in the GitHub UI.

### 4. Wire the outputs into GitHub

These aren't secrets, but they're scoped to the `ci-egress` **environment**
rather than the whole repo, so they stay behind that environment's branch policy:

```bash
gh variable set CI_EGRESS_WORKLOAD_IDENTITY_PROVIDER --env ci-egress \
  --body "$(terraform output -raw workload_identity_provider)" --repo zeroclap/gembo
gh variable set CI_EGRESS_SERVICE_ACCOUNT --env ci-egress \
  --body "$(terraform output -raw service_account_email)" --repo zeroclap/gembo
gh variable set CI_EGRESS_PROJECT_ID --env ci-egress --body "PROJECT_ID" --repo zeroclap/gembo
gh variable set CI_EGRESS_REGION --env ci-egress \
  --body "$(terraform output -raw region)" --repo zeroclap/gembo
gh variable set CI_EGRESS_E2E_JOB_NAME --env ci-egress \
  --body "$(terraform output -raw e2e_cloud_run_job_name)" --repo zeroclap/gembo
gh variable set CI_EGRESS_E2E_IMAGE_REPO --env ci-egress \
  --body "$(terraform output -raw e2e_image_repository)" --repo zeroclap/gembo
```

A job's `if:` condition can't see environment-scoped vars (they only resolve for
steps, after environment protection rules pass), so the workflow's
skip-until-configured guard needs a plain **repository** variable instead:

```bash
gh variable set CI_EGRESS_READY --body true --repo zeroclap/gembo
```

### 5. Verify end to end

Run it once (one leg per venue), then once with a forced failure to see the issue
path:

```bash
gh workflow run e2e-live.yml --repo zeroclap/gembo
```

```bash
gh workflow run e2e-live.yml --repo zeroclap/gembo -f force_failure=true -f report_issue=true
```

The second run executes the job with `-max-ticker-age=1ns`, which must fail, and
opens (or comments on) an issue labelled `e2e-live-failure` with the evidence.
Close that issue afterwards.

## Sharing the project with the private CI (issue #72)

The private CI uses this project too, and keeps trading keys for test accounts
in its Secret Manager. So the public CI's runner is held to its own resources:

| What `ci-egress-runner` can reach | Granted on |
|---|---|
| Update, execute and read Cloud Run jobs (`roles/run.developer`) | `ci-egress-e2e-public` |
| Read logs (`roles/logging.viewAccessor`) | the `ci-egress` bucket's `_AllLogs` view |
| Push images (`roles/artifactregistry.writer`) | the `ci-egress` repository |
| Act as a service account (`roles/iam.serviceAccountUser`) | itself |

Only a workflow of this repository running on `main` can become that account.

A grant added here later belongs on a resource, not on the project. A job
added here whose logs a workflow reads also has to be named in the sink filter.
The job's logs still reach `_Default`, where you read them as before.

To check what the runner holds on the project (the one line expected is
`roles/logging.viewAccessor` with the condition `ci-egress-logs-only`):

```bash
gcloud projects get-iam-policy PROJECT_ID --flatten="bindings[].members" --filter="bindings.members:ci-egress-runner" --format="table(bindings.role,bindings.condition.title)"
```

To check that the provider's condition names `refs/heads/main`:

```bash
gcloud iam workload-identity-pools providers describe github --workload-identity-pool=github-actions --location=global --project=PROJECT_ID --format="value(attributeCondition)"
```
