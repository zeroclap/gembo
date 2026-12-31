# Private CI runner (issue #72)

A Cloud Run Job that holds the keys of the CI test accounts and reaches the
venues from one fixed address. It runs one of five images, chosen by the run:

| Image | What it does |
|---|---|
| `private-smoke` (the default) | the read-only check: balance, position, trades and ledger of each venue, and the account's key, wallets, networks and movements. [README](../../backend/cmd/private-smoke/README.md) |
| `e2e-private` | **real orders** on the test accounts, always ending flat (issue #74). [README](../../backend/cmd/e2e-private/README.md) |
| `private-flatten` | closes whatever the test accounts hold: the emergency command. [README](../../backend/cmd/private-flatten/README.md) |
| `private-reconnect-check` | cuts the connections of each account's position stream and checks that it comes back, under the race detector; no orders (issue #68). [README](../../backend/cmd/private-reconnect-check/README.md) |
| `private-integration` | one test for each private call, with a **real order** on each test account, ending flat (issue #73). [README](../../backend/internal/privatelive/README.md) |

Every image can be narrowed to some of the venues for one run: see
[Choosing the venues of a run](#choosing-the-venues-of-a-run).

The owner applies it.
[`ci-private.yml`](../../.github/workflows/ci-private.yml) runs it, only when
someone asks: see [The workflow](#the-workflow).

## What it creates

All in the non-production project that [ci-egress](../ci-egress/README.md) uses:

| Resource | Purpose |
|---|---|
| Cloud Run Job `ci-private` | runs the private-test image: one task, no retries, 4 vCPU, 4 GiB and an hour by default (see [Size and time](#size-and-time)) |
| Service accounts `ci-private-workflow` and `ci-private-job` | what GitHub acts as, and what the job runs as |
| Workload Identity pool and provider `ci-private` | GitHub's way in, with its own condition |
| Thirteen Secret Manager secrets | one per key part, created without a value |
| VPC network, subnet, router, Cloud NAT, static IP | the one address the venues see |
| Artifact Registry repository `ci-private` | private-test images |
| Log bucket, sink and `_Default` exclusion | the job's logs, kept apart |

It also removes one grant: `roles/editor` from the project's default compute
service account.

## Who can reach the keys

| Who | What it can do |
|---|---|
| Project owners, and anything using an owner's `gcloud` login | everything |
| `ci-private-job` | read the thirteen secrets, and nothing else |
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

If the job already exists from before `e2e-private` was wired, the plan shows
one **in-place change** to `google_cloud_run_v2_job.ci_private` and nothing else:
`timeout` from 900 s to 3600 s, and the limits from 2 vCPU and 2 GiB to 4 vCPU
and 4 GiB. The image is not in the plan: the workflow sets it. Stop if the plan
holds anything else.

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

```bash
store_key ci-private-aster-api-key ci-private-aster-api-secret
```

```bash
store_key ci-private-hyperliquid-api-key ci-private-hyperliquid-api-secret
```

```bash
store_key ci-private-whitebit-api-key ci-private-whitebit-api-secret
```

Aster issues no key and secret. The first of its two is the address of the test
account's **main wallet** (`0x` and 40 hex digits), the second the private key of
an **API wallet** made for it at <https://www.asterdex.com/en/api-wallet>, with
leave to trade futures only and allowed from this address only. Never store the
main wallet's own private key. The account needs a deposit before Aster serves
anything about it, one-way position mode and single-asset margin mode.

Hyperliquid's two are the same: the test account's main wallet address and the
private key of an API wallet made for it at <https://app.hyperliquid.xyz/API>, one
kept for this job alone. The venue binds no key to an address. Its account holds
USDC.

WhiteBIT's key needs leave to read the account and to trade collateral (futures),
and none to withdraw, allowed from this address only. Without leave to read
transfers the ledger holds no transfer rows, and a warning says so. The account
needs USDT in its collateral balance and one-way position mode. It has no testnet,
so it is a real account: keep it small.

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

### 8. Run `e2e-private`

**This sends real orders on the test accounts.** Nothing runs it but you. Before
the first run:

- every venue in `CI_PRIVATE_VENUES` has its keys stored (step 5), and the keys
  are bound to the job's address (`terraform output -raw egress_ip`);
- each account has at least 10 USDT free in its derivatives wallet and holds no
  position (a leftover fails the run and nothing is closed, unless
  `close_leftovers` says so);
- `backend/configs/config.yaml` still holds the `ci` caps you decided (order
  $12, leg $15, venue gross $20, 2 positions, leverage 2): the run is held to
  them and adds none of its own;
- `private-smoke` passes on the job (step 6), and the job has been applied with
  the time and room `e2e-private` needs (step 3, [Size and time](#size-and-time)).

Start a run on `main`. The first one can be small: the cheapest pair, one suite.

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main -f image=e2e-private -f suites=open_close -f pairs=one
```

The inputs are `suites` (`all`, or some of `open_close`, `armed`, `rules`,
`auto_paths`, `topup`, `margin_close`, `negative` and `funding`, separated by commas), `pairs` (`all`, `cover` or `one`), `symbol`
(one market, such as `SOL/USDT:USDT`) and `close_leftovers` (`true` or `false`);
their defaults are the default run: every suite but `topup` and `margin_close`,
every pair, no leftover closed. Those two run only when they are named.
Their meaning is in [the command's README](../../backend/cmd/e2e-private/README.md).
They are refused for any other image. A run from a branch, which you approve in
the `ci-private` environment, takes them the same way (`--ref BRANCH`).

**A funding run** opens a position a minute before a settlement and holds it
through it, so it has to start the right time before one. Settlements are at 00,
04, 08, 12, 16 and 20 UTC. The workflow builds the image for about five minutes
before the job starts, and the run then waits up to ten minutes for a settlement
when `funding` is named, so **start it 7 to 15 minutes before one of those
times**:

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main -f image=e2e-private -f suites=funding -f pairs=cover
```

Without `funding` named, a default run takes a settlement only when one is
within five minutes at the time it reaches that suite, and otherwise reports the
suite as skipped, never as passed.

Watch it from the terminal. The public log shows the flags the run was started
with, the build, and whether the execution passed; nothing the job read:

```bash
gh run list --repo zeroclap/gembo --workflow ci-private.yml --limit 3
gh run watch --repo zeroclap/gembo
```

**Read the result** from the private bucket, with the command of step 4 and a
longer `--freshness` for an older run. A run ends with one line per step, how
each account ended, and a verdict:

```
pass open_close / bybit/okx / funding open (6.0s)
cleanup bybit flat ok (found 0)
cleanup okx flat ok (found 0)
PASS
```

A run that did not pass prints the failing step with its reason, and the last
lines of each service's log. Neither holds a key, an account ID or a balance.
A run that was refused before it sent anything (a missing key, the wrong
address, a leftover) says so and sends nothing.

**If a line says `NOT FLAT`**, or the run ended some other way than with a
verdict (killed at the time limit, out of memory, cancelled), an account may
still hold a position. Close it with the emergency command, which needs nothing
but the keys:

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main -f image=private-flatten
```

Read its lines. Expect `<venue> flat ok` for every venue. A `flat fail` gives no
reason, on purpose: run it again, and look at the account at the venue. Then
look at each account for positions **and open orders**: the emergency command
closes positions only.

Cancelling the workflow run does **not** stop the job, and the next run does not
wait for an execution that GitHub no longer knows about. After a cancel or a
timeout of the workflow, look for one that is still running, and let it end, or
stop it, and then close the accounts as above:

```bash
gcloud run jobs executions list --job=ci-private --region=europe-west1 --project="$PROJECT_ID"
```

```bash
gcloud run jobs executions cancel EXECUTION --region=europe-west1 --project="$PROJECT_ID"
```

Stopping an execution gives its process only a short grace period, far less than
the three minutes its own cleanup is allowed, so it will not flatten.

## Size and time

What `e2e-private` needs of the job, and why the defaults are what they are.

**Time: `job_timeout_seconds` = 3600.** A run ends on its own: the suites have a
deadline, then the cleanup has its own three minutes. The deadline of the default
run (every suite but `topup` and `margin_close`, the six pairs of four venues) is 45 minutes: 26 for the cycles,
six for entry and exit by rules, five for a funding settlement, eight for the
ledgers. With every suite named by flag it is 50. A fifth venue makes ten pairs
and the longest run 58 minutes, so set `job_timeout_seconds` to its ceiling when
five are mounted. A sixth makes fifteen pairs and up to 68 minutes, which the
ceiling does not hold: name at most five with the `venues` input, or use
`pairs=cover`. The job adds about four minutes at its start (up to three of them
waiting for its network, see the address check) and the cleanup three: about 52
minutes for the default run, so an hour leaves a margin of eight minutes, and
**about 57 with every suite but those two named**, which leaves three: set the
ceiling for such a run. Cloud Run kills a task at the limit, and a run that is
killed does not clean up. `topup` named beside others adds 8 minutes and
`margin_close` 4, so name either alone (20 minutes) rather than raise the limit
for it.

The limit has a ceiling, 4200 s, which Terraform enforces. The workflow gives up
after 90 minutes (`timeout-minutes`), 20 of which are for the build and the
push. If the workflow gave up while the job still ran, the next run would start
on accounts that are still in use. Raise both together or neither.

The deadline can be raised for one run with `-deadline` of the command, but the
workflow does not offer it: change the time here first.

**Memory: `job_memory` = 4Gi.** The job's file system is memory too. What was
measured, on 2026-12-09: the stack's `market-data-collector` (all three venues,
public data, about 2,100 tickers in Redis) held at most **252 MiB** over three
minutes, `arbitrage-worker` 28 MiB and Redis 15 MiB, in an Alpine container with
the binaries of this commit built with `CGO_ENABLED=0`. Not measured: the
processes that need a key, which load each venue's markets like the collector
does, Postgres, and the file system. Four processes load markets
(`market-data-collector`, `account-data-collector`, `position-manager` and
`e2e-private`), about 1 GiB; with `api`, the worker, Redis, Postgres and the
files, the stack is **estimated at 1.5 GiB**. A run that is killed for memory
cannot flatten, so the job has more than twice that.

**CPU: `job_cpu` = 4.** This one is a judgment, not a measurement. Six Go
processes, Postgres and Redis start at once and each reads three venues' market
lists, and some checks depend on time: a leg closed at a venue has to be noticed
within two minutes, a funding position is opened a minute before a settlement. A
start short of CPU would show as a failure that is not a bug. Two vCPU may be
enough; it costs a few cents an hour to find out.

After the first run, read what it used and set both down if there is room: in
the console, Cloud Run, the job, Metrics, *Container memory utilization* and
*Container CPU utilization* (the metrics
`run.googleapis.com/container/memory/utilizations` and `.../cpu/utilizations`).
The variables take Cloud Run's own writing: `job_cpu = "2"`, `job_memory = "2Gi"`.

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

| Run | Image | Approval |
|---|---|---|
| Manual run on `main` | the `image` input: `smoke` (default), `e2e-private`, `private-flatten`, `private-reconnect-check` or `private-integration` | none |
| Manual run from another branch | the same | the `ci-private` environment |
| Same-repository PR labelled `private-ci` | `smoke`, always | the `ci-private` environment |
| Fork PR | never runs | |

A run on `main` needs no approval **whichever image it runs**, `e2e-private`
and `private-integration` included: whoever may start a workflow here may start real orders on the test
accounts, within the order guard's `ci` caps. Using the defaults of `e2e-private`
for a label, or asking for approval of it on `main` too, is the owner's decision
and is not made here.

Start a run on `main` (the read-only check):

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main
```

`e2e-private` and `private-flatten` are in [step 8](#8-run-e2e-private). The
workflow checks the flags **before** it builds anything or signs in to GCP, and
refuses a flag for an image that does not take it.

**The forced-outage check of the position streams** (issue #68) places nothing
and takes about 3 minutes once the image is built:

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main -f image=private-reconnect-check
```

It needs no change to the job: it takes the job's arguments like the other images
and fits its time and size (at most 423 MiB under the race detector, measured on
2026-12-09 on all three venues with made-up keys). A pass is the last line,
`private-reconnect-check: PASS`; what else to read is in
[its README](../../backend/cmd/private-reconnect-check/README.md).

**The private integration tests** (issue #73) send **real orders**, one position
on each test account:

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main -f image=private-integration
```

A pass is the last line, `PASS`. What each result line means, and what to do with
the recorded replies, is in
[their README](../../backend/internal/privatelive/README.md).

### Choosing the venues of a run

The `venues` input runs any image on only some of the venues, such as `aster` or
`bybit,okx`. Empty runs every venue the job holds keys for.

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main -f image=private-integration -f venues=aster
```

It can only narrow. A venue's keys reach the job when Terraform mounts them
(step 6), so list every venue whose keys are stored there, set
`CI_PRIVATE_VENUES` to match (step 7), and choose per run. A venue that is not in
that variable fails the run before anything is built, and a name the job does not
hold stops the command before it reads a key. `e2e-private` opens pairs, so it
needs two or more. After a narrowed run that left something open,
`private-flatten` may be narrowed the same way or left to close everything.

**How the choices reach the job.** The job's own arguments carry the address check
(`-expect-ip`) and the venues, and a `gcloud run jobs execute --args` replaces
them. So the workflow does not use it: it gives `PRIVATE_ONLY_VENUES`,
`E2E_PRIVATE_SUITES`, `_PAIRS`, `_CLOSE_LEFTOVERS` and `_SYMBOL`, each when it
applies, as environment overrides of that one execution (`--update-env-vars`), and `e2e-private` reads
them as the defaults of its flags. The job itself is not changed, so nothing
carries over to the next run, and `terraform plan` shows no difference after
one. The workflow account may do this with the `roles/run.developer` it already
has (`run.jobs.runWithOverrides`): no new grant is needed. Every image takes
`-expect-ip` like `private-smoke`, so the address is checked, before any key is
used, whichever image runs.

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
or the workflow. A label always runs `private-smoke`, so a pass says nothing
about a change to the collector or the position manager: for that, start
`e2e-private` yourself from the branch (step 8).

- **Approve** only code you would give the test keys to. Agents never approve.
- **Do not leave a run waiting for approval.** All runs share one concurrency
  group, so that one runs at a time, and a waiting run already holds it: every
  later run queues behind it, those on `main` included. Approve or reject it.
  Queued runs are kept, not replaced (`queue: max`).
- **The verdict** is the execution's exit status. The public log says no more
  than the flags of the run. Read the job's lines with the command of step 4,
  with a longer `--freshness` for an older run.
- **A failed run** only shows as failed. Nothing opens an issue.

Keep these when changing it:

- The file keeps its name. Under another it gets in only through the
  environment.
- A run that needs approval declares `environment: ci-private`. A run on `main`
  that needs none declares no environment.
- One concurrency group, with `cancel-in-progress: false`. Cloud Run itself
  allows overlapping executions.
- It sets the job's image before every execution. It does not override the
  job's arguments, which carry the address check: run flags go as environment
  variables of the execution, and the job never holds one.
- The inputs reach the shell as environment variables, never as part of a
  script, and are matched against a pattern before anything else happens.
- The workflow account gets no grant on the job's logs: a workflow could then
  copy account data into a public log.
- Postgres and Redis for `e2e-private` are inside its image, as `redis-server`
  is for `e2e-public`. The job has 4 vCPU and 4 GiB: see
  [Size and time](#size-and-time).
- A run that places orders finishes and flattens well inside
  `job_timeout_seconds` (3600 s), and the job's limit stays well inside the
  workflow's `timeout-minutes` (90). Cloud Run kills a task at the limit, and
  a workflow that gives up first frees the concurrency group while the job
  still holds the accounts.

## Cost estimate

About **$4 to $9 a month**, mostly the static address. USD list prices from
Google's pricing pages, read on 2026-12-04:

| Item | Price | Per month |
|---|---|---|
| Static address | $0.005 an hour on Cloud NAT; $0.01 an hour reserved and unused | $3.65 to $7.30 |
| Cloud NAT gateway | $0.0014 an hour for each instance using it | under $0.05 |
| Cloud NAT data | $0.045 a GiB | under $0.05 |
| Cloud Run job, 4 vCPU and 4 GiB | $0.000018 a vCPU-second, $0.000002 a GiB-second: $0.00008 a second | $0.12 for a 25-minute `e2e-private` run, $0.22 for the longest, less what the free tier covers; a five-minute `private-smoke` run $0.02 |
| Secret Manager | $0.06 an active version, six free | about $0.06 |
| Artifact Registry | $0.10 a GiB, 0.5 GiB free | under $1: an `e2e-private` image is a few hundred MiB, and ten are kept |
| Cloud Logging | first 50 GiB a project free | $0 |

The range for the address is because the pages do not say which rate applies
while no run is using the gateway.

## Not verified

- No `e2e-private` run has happened: no order has been sent and no key used by
  that code. What the fakes could not show, a first run will: how long each venue
  takes to list a fill, a position and a ledger row, whether the timeouts of the
  command are right, and what the job really uses (step 8, Size and time).
- The job's limits (an hour, 4 vCPU, 4 GiB) rest on the figures in
  [Size and time](#size-and-time). The memory of the processes that need a key,
  and the CPU, were not measured.
- The workflow's new steps have not run on GitHub. They were checked by running
  the script of the first step on 17 combinations of inputs, by `actionlint`, and
  by reading the override string with `gcloud`'s own argument parser.
- Limits of `e2e-private`'s order guard come from `backend/configs/config.yaml`
  (the `ci` profile, issue #66): check them before a run.
