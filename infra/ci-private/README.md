# Private CI runner (issue #72)

A Cloud Run Job that holds the keys of the CI test accounts and reaches the
venues from one fixed address. Today it runs the read-only check,
[`private-smoke`](../../backend/cmd/private-smoke/README.md).

The owner applies it.
[`ci-private.yml`](../../.github/workflows/ci-private.yml) runs it, only when
someone asks: see [The workflow](#the-workflow).

## What it creates

All in the non-production project that [ci-egress](../ci-egress/README.md) uses:

| Resource | Purpose |
|---|---|
| Cloud Run Job `ci-private` | runs the private-test image: one task, no retries |
| Service accounts `ci-private-workflow` and `ci-private-job` | what GitHub acts as, and what the job runs as |
| Workload Identity pool and provider `ci-private` | GitHub's way in, with its own condition |
| Seven Secret Manager secrets | one per key part, created without a value |
| VPC network, subnet, router, Cloud NAT, static IP | the one address the venues see |
| Artifact Registry repository `ci-private` | private-test images |
| Log bucket, sink and `_Default` exclusion | the job's logs, kept apart |

It also removes one grant: `roles/editor` from the project's default compute
service account.

## Who can reach the keys

| Who | What it can do |
|---|---|
| Project owners, and anything using an owner's `gcloud` login | everything |
| `ci-private-job` | read the seven secrets, and nothing else |
| `ci-private-workflow` | push images, update and run the job. It has no grant on a secret or a log, **but it chooses the image the job runs, so whoever becomes it can read the keys through the job** |
| `ci-egress-runner`, the public CI | has no grant on anything here |

So what protects the keys is the way into `ci-private-workflow`. It opens for:

- a job of this repository that passed the `ci-private` GitHub Environment,
  which the owner approves, from any branch;
- `.github/workflows/ci-private.yml` running on `main`, with no approval.

The repository is matched by name and by numeric ID. A fork PR gets no token.

GCP gives a project's default compute service account `roles/editor` unless told
not to. The role cannot read a secret, but it can create a job that runs as
`ci-private-job`, so this configuration removes it. If the role is granted
again, the next `terraform plan` proposes removing it. `terraform destroy` does
not give it back.

Outside this configuration:

- Repository admins can change the environment's rules. That includes anything
  that uses the owner's `gh` login. Agents never approve a deployment.
- The venues limit what a key can do: no withdrawal or transfer permission,
  this address only, and a small balance.

## Runbook

You need `gcloud` (signed in), `terraform`, `docker` and `gh`, and the venue
sub-accounts of issue #72. Set the project once per shell. Its ID goes in no
file of this repository.

```bash
export PROJECT_ID=your-project-id
```

### 1. Create the approval environment first

A job that names an environment which does not exist creates it, **with no
reviewer**. With step 3 applied, any branch could then get in. So create it now:

```bash
gh api --method PUT repos/zeroclap/gembo/environments/ci-private --input - <<JSON
{
  "reviewers": [{ "type": "User", "id": $(gh api user --jq .id) }],
  "prevent_self_review": false,
  "deployment_branch_policy": null
}
JSON
```

Then, in Settings → Environments → `ci-private`, untick **Allow administrators
to bypass configured protection rules**. Check the result:

```bash
gh api repos/zeroclap/gembo/environments/ci-private --jq '{can_admins_bypass, reviewers: [.protection_rules[] | select(.type == "required_reviewers") | .reviewers[].reviewer.login]}'
```

Expect `can_admins_bypass` false and your login. Do not delete the environment,
or remove its reviewer, while the provider exists.

### 2. Check what runs as the default compute account

Step 3 takes `roles/editor` away from
`NUMBER-compute@developer.gserviceaccount.com`. Terraform does not check who
depends on it, so look first:

```bash
gcloud run jobs list --project="$PROJECT_ID" --format="table(metadata.name, spec.template.spec.template.spec.serviceAccountName)"
```

```bash
gcloud run services list --project="$PROJECT_ID" --format="table(metadata.name, spec.template.spec.serviceAccountName)"
```

```bash
gcloud compute instances list --project="$PROJECT_ID" --format="table(name, serviceAccounts[].email)"
```

If gcloud says the Compute Engine API is not enabled, answer no: there are no
instances, and step 3 enables it. No line should show an address ending in
`-compute@developer.gserviceaccount.com`. If one does, stop and give that
workload an account of its own first. Cloud Build can use the account too; this
repository does not use Cloud Build.

### 3. Apply

Run from `infra/ci-private/`. The job is created with a real image, so the
repository that holds it comes first:

```bash
terraform init
terraform apply -target=google_artifact_registry_repository.ci_private -var="project_id=$PROJECT_ID" -var="image=not-pushed-yet"
```

Build `private-smoke` from an up-to-date `main` and push it:

```bash
cd ../../backend
make docker-build-private-smoke
gcloud auth configure-docker europe-west1-docker.pkg.dev
IMAGE="europe-west1-docker.pkg.dev/$PROJECT_ID/ci-private/private-smoke:$(git rev-parse --short HEAD)"
docker tag gembo-private-smoke:latest "$IMAGE"
docker push "$IMAGE"
cd ../infra/ci-private
```

Keep the values in `terraform.tfvars` (git ignores it):

```bash
printf 'project_id = "%s"\nimage      = "%s"\nvenues     = []\n' "$PROJECT_ID" "$IMAGE" > terraform.tfvars
```

Then plan, read the plan and apply. It only adds resources: stop if it would
change or destroy one. One of the additions takes something away:
`google_project_iam_member_remove.default_compute_editor` removes Editor from
the default compute account.

```bash
terraform plan -out=ci-private.tfplan
```

```bash
terraform apply ci-private.tfplan
```

An apply that fails on a permission just after an API or account was created
usually passes a minute later.

Check that the role is gone. This should list no address ending in
`-compute@developer.gserviceaccount.com`:

```bash
gcloud projects get-iam-policy "$PROJECT_ID" --flatten="bindings[].members" --filter="bindings.role=roles/editor" --format="value(bindings.members)"
```

GCP can grant the role a little after the API is enabled, so after the removal.
If it is listed, plan and apply again.

### 4. Check the address, before any key exists

```bash
gcloud run jobs execute ci-private --region=europe-west1 --project="$PROJECT_ID" --wait
```

The execution fails, as it should without keys. Read its lines from the private
bucket; they can take a minute to appear:

```bash
gcloud logging read 'resource.type="cloud_run_job" AND resource.labels.job_name="ci-private"' --project="$PROJECT_ID" --bucket=ci-private --location=europe-west1 --view=_AllLogs --freshness=1h --order=asc --format="value(textPayload)"
```

Expect these four among them. `egress_ip ok` means the job left from the
reserved address:

```
egress_ip ok
bybit credentials fail
binance credentials fail
okx credentials fail
```

Check that none of it reached `_Default`. This should print nothing:

```bash
gcloud logging read 'resource.type="cloud_run_job" AND resource.labels.job_name="ci-private"' --project="$PROJECT_ID" --bucket=_Default --location=global --view=_AllLogs --freshness=1h
```

### 5. Create the keys and store them

At each venue create one key with the permissions listed in issue #72, bound to
this address and no other:

```bash
terraform output -raw egress_ip
```

Store each part from a silent prompt, so that it reaches no file, history or
command line. Define this once:

```bash
store_key() {
  for secret in "$@"; do
    printf '%s: ' "$secret"; read -rs value; echo
    [ -n "$value" ] && printf %s "$value" | gcloud secrets versions add "$secret" --data-file=- --project="$PROJECT_ID"
    unset value
  done
}
```

Then run the line of each venue whose key you have, one at a time:

```bash
store_key ci-private-bybit-api-key ci-private-bybit-api-secret
```

```bash
store_key ci-private-binance-api-key ci-private-binance-api-secret
```

```bash
store_key ci-private-okx-api-key ci-private-okx-api-secret ci-private-okx-api-passphrase
```

### 6. Mount the keys and run the check

In `terraform.tfvars`, list the venues whose keys are all stored, for example
`venues = ["bybit", "binance", "okx"]`. An apply without the list unmounts every
key. Then:

```bash
terraform plan -out=ci-private.tfplan
```

```bash
terraform apply ci-private.tfplan
```

```bash
gcloud run jobs execute ci-private --region=europe-west1 --project="$PROJECT_ID" --wait
```

Read the lines with the command from step 4.

### 7. Set the repository variables

These are identifiers, not secrets. The workflow reads them, and skips its jobs
while `CI_PRIVATE_VENUES` is empty.

```bash
gh variable set CI_PRIVATE_WORKLOAD_IDENTITY_PROVIDER --repo zeroclap/gembo --body "$(terraform output -raw workload_identity_provider)"
gh variable set CI_PRIVATE_SERVICE_ACCOUNT --repo zeroclap/gembo --body "$(terraform output -raw workflow_service_account_email)"
gh variable set CI_PRIVATE_PROJECT_ID --repo zeroclap/gembo --body "$PROJECT_ID"
gh variable set CI_PRIVATE_REGION --repo zeroclap/gembo --body "$(terraform output -raw region)"
gh variable set CI_PRIVATE_JOB_NAME --repo zeroclap/gembo --body "$(terraform output -raw job_name)"
gh variable set CI_PRIVATE_IMAGE_REPO --repo zeroclap/gembo --body "$(terraform output -raw image_repository)"
gh variable set CI_PRIVATE_VENUES --repo zeroclap/gembo --body "$(terraform output -raw venues)"
```

## Later

- **Rotate a key:** store the new value (step 5), run the check, then delete the
  old key at the venue and destroy the old secret version. Enabled versions are
  billed.
- **Shut it off:** delete the keys at the venues. To close GitHub's way in:

  ```bash
  gcloud iam workload-identity-pools providers update-oidc github --workload-identity-pool=ci-private --location=global --project="$PROJECT_ID" --disabled
  ```

  Neither flattens an account. Check each venue for open positions and orders.
- **Change the configuration:** run `terraform init -backend=false && terraform test`
  first. The tests are offline and hold the controls above. CI does not run them.

## The workflow

[`ci-private.yml`](../../.github/workflows/ci-private.yml) builds the image from
the commit under test, pushes it, sets it on the job and runs the job.

Nothing starts by itself: there is no schedule and no run on push.

| Run | Approval |
|---|---|
| Manual run on `main` | none |
| Manual run from another branch, same-repository PR labelled `private-ci` | the `ci-private` environment |
| Fork PR | never runs |

Start a run on `main`:

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main
```

**A pull request does not ask by itself.** Label it when you are ready to
approve its run:

```bash
gh label create private-ci --repo zeroclap/gembo --description "Run the private tests, after approval" --force
```

```bash
gh pr edit NUMBER --repo zeroclap/gembo --add-label private-ci
```

A later push starts nothing: remove the label and add it again. Label a pull
request that touches private code: an adapter's `trading.go` or signing,
`exchanges/factory.go`, `account-data-collector`, `position-manager`,
`private-smoke`, the order guard of issue #66 when it exists, a CCXT upgrade,
or the workflow. Today the image runs `private-smoke` only, so a pass says
nothing about a change to the collector or the position manager.

- **Approve** only code you would give the test keys to. Agents never approve.
- **Do not leave a run waiting for approval.** All runs share one concurrency
  group, so that one runs at a time, and a waiting run already holds it: every
  later run queues behind it, those on `main` included. Approve or reject it.
  Queued runs are kept, not replaced (`queue: max`).
- **The verdict** is the execution's exit status. The public log says no more.
  Read the job's lines with the command of step 4, with a longer `--freshness`
  for an older run.
- **A failed run** only shows as failed. Nothing opens an issue.
- **Known failures:** until the two position reads
  [fail no more](../../backend/cmd/private-smoke/README.md#known-failures),
  every run fails.

Keep these when changing it:

- The file keeps its name. Under another it gets in only through the
  environment.
- A run that needs approval declares `environment: ci-private`. A run on `main`
  that needs none declares no environment.
- One concurrency group, with `cancel-in-progress: false`. Cloud Run itself
  allows overlapping executions.
- It sets the job's image before every execution. It does not override the
  job's arguments, which carry the address check.
- The workflow account gets no grant on the job's logs: a workflow could then
  copy account data into a public log.
- Postgres and Redis for the private tests (issue #73) go inside the image, as
  `redis-server` does for `e2e-public`. The job has 2 vCPU and 2 GiB.
- A run that places orders finishes and flattens well inside
  `job_timeout_seconds` (900 s). Cloud Run kills a task at the limit.

## Cost estimate

About **$4 to $9 a month**, mostly the static address. USD list prices from
Google's pricing pages, read on 2026-12-04:

| Item | Price | Per month |
|---|---|---|
| Static address | $0.005 an hour on Cloud NAT; $0.01 an hour reserved and unused | $3.65 to $7.30 |
| Cloud NAT gateway | $0.0014 an hour for each instance using it | under $0.05 |
| Cloud NAT data | $0.045 a GiB | under $0.05 |
| Cloud Run job, 2 vCPU and 2 GiB | $0.000018 a vCPU-second, $0.000002 a GiB-second | $0 in the free tier; $1.20 for 100 five-minute runs without it |
| Secret Manager | $0.06 an active version, six free | about $0.06 |
| Artifact Registry | $0.10 a GiB, 0.5 GiB free | under $0.50 |
| Cloud Logging | first 50 GiB a project free | $0 |

The range for the address is because the pages do not say which rate applies
while no run is using the gateway.

## Not here yet

- Postgres and Redis in the image, with an encryption key and JWT secret made
  new for each run (issue #73).
- The `ci` cap profile, which needs the guard of issue #66. Nothing here may
  place an order before it.
