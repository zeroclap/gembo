# Production (issues #75, #76)

Terraform for the production GCP project, which is separate from the one CI
uses. Agents write it; the owner applies it. Epic: #158.

One VM runs the whole stack with Docker Compose (both collectors, the API, the
worker, `position-manager`, Redis, the migration, the backup and the web app
with its edge), as a
[release](../../backend/deployments/release/README.md) pinned by digest. The
database is Neon's, outside this project. Nothing is reachable from the
internet: an operator reaches the API through an IAP tunnel and `gembo`, and the
web app through another.

## What it creates

| File | Resources |
|---|---|
| [`backups.tf`](backups.tf) | the backup bucket, and `gembo-vm`, the service account the VM runs as (#76) |
| [`network.tf`](network.tf) | a network and subnet; the reserved public address the venues' allowlists hold; the internal address the API and the web app are published on; firewall rules that admit only IAP's range, on ports 8080, 8088 and 22; the APIs; removes `roles/editor` from the default compute account |
| [`secrets.tf`](secrets.tf) | the Secret Manager secrets without a value, readable by `gembo-vm` |
| [`vm.tf`](vm.tf) | the VM: Debian 12, `e2-medium`, 30 GB, europe-west1, not Spot, shielded, OS Login, no SSH keys |
| [`access.tf`](access.tf) | the operators' tunnels to the API and the web app, and a read-only role to find the VM |
| [`scripts/startup.sh`](scripts/startup.sh) | what the VM does on every boot: installs Docker, writes its env file from the secrets, deploys the first release, waits for the API |

`terraform.tfstate` stays in this directory, on your machine, and is not in git.
**Back it up** (it is what lets the next `apply` know what exists), and keep it
off shared storage: it holds no secret value, but it names the project's
resources.

## Apply

You need the production project with billing enabled, `gcloud` signed in as its
owner, and Terraform 1.9 or later (`tfenv install latest && tfenv use latest`).
The project's ID goes in no file of this repository. Put your settings in a file
that git ignores (`*.tfvars`):

```hcl
# prod.tfvars
project_id      = "<the production project's ID>"
operators       = []                   # Google accounts that may open the API and web app tunnels
initial_release = "main-0123456789ab"  # the release the first boot deploys; see below
```

```bash
terraform init
```

```bash
terraform plan -var-file=prod.tfvars -out=tfplan
```

Read the plan: it adds the network, address, firewall, secrets, VM and roles to
what the backups already made, and removes `roles/editor` from the default
compute account. Then:

```bash
terraform apply tfplan
```

Enabling the Compute API takes a few minutes. If a resource fails because an API
is not ready yet, run the plan and the apply again.

### Then, once

1. **Make the release packages public**, if you have not (see the
   [release README](../../backend/deployments/release/README.md#once-after-the-first-release)):
   the VM pulls them without a login. `initial_release` must name a version that
   has been published (a merge to `main` publishes `main-` and 12 characters of
   the commit).

2. **Create the database** in Neon, in an EU region, and copy its **direct**
   connection string (not the pooled one; Postgres 17 or older).

3. **Add the values.** The VM has booted without them and says so
   (`make startup-log`). The commands take the value from a pipe, so it is not in
   your shell history. The project is `$GEMBO_PROD_PROJECT`:

   ```bash
   export GEMBO_PROD_PROJECT="<the production project's ID>"
   ```

   ```bash
   openssl rand -base64 48 | tr -d '\n' | gcloud secrets versions add gembo-auth-jwt-secret --project "$GEMBO_PROD_PROJECT" --data-file=-
   ```

   The admin API (issue #398) signs its tokens with a secret of its own:

   ```bash
   openssl rand -base64 48 | tr -d '\n' | gcloud secrets versions add gembo-auth-admin-jwt-secret --project "$GEMBO_PROD_PROJECT" --data-file=-
   ```

   ```bash
   openssl rand -base64 32 | tr -d '\n' | gcloud secrets versions add gembo-credentials-encryption-key --project "$GEMBO_PROD_PROJECT" --data-file=-
   ```

   ```bash
   openssl rand -base64 32 | tr -d '\n' | gcloud secrets versions add gembo-notifications-encryption-key --project "$GEMBO_PROD_PROJECT" --data-file=-
   ```

   The two keys that moving money needs are optional (issue #384): without them
   `wallet-manager` sends nothing and no transfer key can be added. Make a pair
   with `go run ./cmd/wallet-manager -generate-key` in `backend/`, and add each
   half as a version of `gembo-transfer-keys-public-key` and
   `gembo-transfer-keys-private-key`. Keep the private one in your password
   manager: without it the transfer keys are added again. The transfer guard
   stays off until you set `TRANSFER_GUARD_MODE` and
   `TRANSFER_GUARD_INTERNAL_MOVES` by hand in the env file, outside the block
   the startup script writes, and `configs/config.yaml` has ceilings for `prod`.

   ```bash
   read -rs -p "Neon direct URL: " url; echo; printf %s "$url" | gcloud secrets versions add gembo-database-url --project "$GEMBO_PROD_PROJECT" --data-file=-; unset url
   ```

   **Keep the encryption key in your password manager** (read it back once with
   `gcloud secrets versions access latest --secret gembo-credentials-encryption-key`).
   The exchange keys and every backup are encrypted with it; without it they
   cannot be read, and Gembo has no other copy. The notifications key encrypts
   the addresses of users' webhooks: without it they are added again.

4. **Start the stack.** The VM runs its startup script again:

   ```bash
   make reconfigure
   ```

   It writes `/etc/gembo/gembo.env`, unpacks `initial_release`, runs the
   migration and starts the services. The VM's service account holds no logging
   role, so the runner's last lines may be a `PermissionDenied` from Cloud
   Logging: that is its own upload of its output failing, after the script has
   finished. The command ends with `finished with exit status 0` when the script
   passed, and fails when it did not. Then:

   ```bash
   make status
   ```

   The order guard is `off`, the compose file's default. Nothing here turns it on:
   that is the first-live checklist (#79).

5. **Look at the project's default network.** Enabling Compute may have created
   one, with rules that admit SSH and RDP from anywhere. They do not touch the VM,
   which is on its own network, but delete them:

   ```bash
   gcloud compute networks list --project "$GEMBO_PROD_PROJECT"
   gcloud compute firewall-rules list --project "$GEMBO_PROD_PROJECT" --filter "network:default"
   ```

   Delete each of that network's rules, then the network itself
   (`gcloud compute firewall-rules delete NAME`, `gcloud compute networks delete default`).

## Start, stop and reach it

Run from this directory, with `GEMBO_PROD_PROJECT` set. These are not `gembo`
commands (decision 6 in #158), and none of them applies or destroys anything:
Terraform creates the environment once, and a stop and a start change nothing in it.

| Command | What it does | Who |
|---|---|---|
| `make up` | Starts the VM, opens a tunnel, waits until the API answers its health check (up to 15 minutes), and prints how long it took | owner |
| `make down` | Asks you to confirm that no position is open and no deal waits to enter, takes a backup on the VM, and stops it. If the backup fails or does not say `uploaded`, the VM stays up | owner |
| `make status` | Whether the VM runs, the release on it, and each service | owner |
| `make tunnel` | Opens the tunnel to the API on `localhost:18081` (`GEMBO_PROD_PORT`; never 8080, so that production is not at the address of a local API) | any operator |
| `make web-tunnel` | Opens the tunnel to the web app on `127.0.0.1:18088` (`GEMBO_PROD_WEB_PORT`; never 3000) | any operator |
| `make reconfigure` | Runs the startup script again: after adding the value of a secret, or changing one | owner |
| `make startup-log` | What the startup script said, from the serial console; needs no SSH | owner |
| `make scan` | Scans the public address from your machine; every port should be filtered | owner |

Using the tunnel:

```bash
gembo api add prod http://localhost:18081
```

```bash
gembo -api prod health
```

### The web app (issue #396)

```bash
GEMBO_PROD_PROJECT=<id> make web-tunnel
```

then open `http://127.0.0.1:18088` and sign in with your Gembo user. Use that
address and not `localhost`: a browser shares cookies between the ports of one
host name, so production's session stays apart from a development server's at
`localhost`. Which release has the app, and the settings, are in the
[release README](../../backend/deployments/release/README.md#the-web-app-issue-396).

**To turn it on for a VM that runs already:** `terraform apply` (it adds the
firewall rule, widens the operators' tunnel to port 8088 and tells the VM the
port), then `make reconfigure` (the env file gets `GEMBO_WEB_BIND` and
`GEMBO_WEB_PORT`), then deploy a release that has the app.

### Before `make down`

Positions are not allowed while production is down (decision 5 in #158), and
nothing may be left waiting to act when it comes back. Nothing enforces it but
you. `make down` prints the commands and waits for `yes`:

```bash
gembo -api prod positions list -status pending,opening,open,partially_open,closing
```

```bash
gembo -api prod deals list -state proposed,armed
```

Both must show nothing; `gembo -api prod flatten` cancels the waiting deals and
closes the positions. With a position open, leave everything running; only the
arbitrage worker may be stopped.

### Stopping single services

On the VM (`gcloud compute ssh gembo-prod --tunnel-through-iap`), where
`compose.sh` is `docker compose` for the release that runs:

```bash
sudo /opt/gembo/current/compose.sh stop arbitrage-worker
sudo /opt/gembo/current/compose.sh start arbitrage-worker
```

A service that was stopped stays stopped across a reboot. Do not stop
`position-manager` or `account-data-collector` with a position open.

### After a reboot, or a stop and a start

Docker starts with the VM and brings the services back itself
(`restart: unless-stopped`), so nothing needs doing. The startup script runs
again: it checks the env file and the API, and says so in the serial console. It
never restarts a service, and it deploys only when no release has ever been
deployed.

### Deploying a version

The release README has deploy, rollback, backups and restore, run on the VM. A
deploy restarts the trading services: check for open positions first.

## Operators

`operators` in `prod.tfvars` is a list of Google accounts, as plain email
addresses. Being on it gives:

- the IAP tunnel to the API's port (8080) and the web app's (8088) and no other
  port, which is an IAM condition on the grant;
- the right to read the VM's description, which `gcloud compute start-iap-tunnel`
  needs to find it.

It gives no SSH (no OS Login role), no start or stop, no secret, no backup. SSH,
`make up` and `make down` are the owner's, which the project owner role already
includes. The owner is not on the list.

An operator needs `gcloud`, and:

```bash
GEMBO_PROD_PROJECT=<id> make tunnel
```

then `gembo api add prod http://localhost:18081`, `gembo -api prod auth login`.
Their `gembo` account is made by `create-user`, as for any API.

## The admin API (issue #398)

Halting and resuming the platform, and the order guard's totals over all users
(`gembo-admin guard totals`), go to `admin-api`, not to the API, with
`gembo-admin`, staff's command line ([its
README](../../cli/cmd/gembo-admin/README.md)). It is
published on the VM's loopback address (`127.0.0.1:8082`), so no firewall rule
and no grant of an operator reaches it: it is the owner's, through SSH.

```bash
gcloud compute ssh gembo-prod --project "$GEMBO_PROD_PROJECT" --tunnel-through-iap -- -N -L 18082:127.0.0.1:8082
```

then, in another terminal:

```bash
gembo-admin api add prod-admin http://localhost:18082
gembo-admin api use prod-admin
gembo-admin auth login
gembo-admin halt show
```

The account needs the staff right (`create-user -staff`, or `users.is_staff`).
Staff who are not the owner would need the port opened to them, which is a
change to `network.tf` and `access.tf` and the owner's decision.

## Cost

An estimate to check against
[Google's calculator](https://cloud.google.com/products/calculator) before relying
on it. The Cloud NAT figures are from [Google's page](https://cloud.google.com/nat/pricing);
the others are list prices as I recall them and were not looked up for this.

| | Running 24/7 | Stopped |
|---|---|---|
| VM `e2-medium`, europe-west1 | about $27 a month | 0 |
| 30 GB `pd-balanced` disk | about $3 | about $3 |
| the public address | $0.005 an hour in use, about $4 | $0.01 an hour reserved and unused, about $7 |
| Secret Manager (7 secrets), the bucket, IAP | cents | cents |
| Network traffic out | small: orders and API calls; market data comes in, which is free | none |
| **Total** | **about $34 a month** | **about $11 a month** |

On demand, the VM costs about $0.03 for each hour it runs, on top of the stopped
figure. Neon's free tier is not included: it gives 100 compute-hours a month, and
a database that never sleeps needs about 180, so 24/7 needs a paid plan (see #75).

Why there is no Cloud NAT: it charges $0.045 for each GiB it processes, in both
directions, and the collectors read market data all day. Binance alone is sized
for 2,000 messages a second on a connection (AGENTS.md), which is tens of GB a
day, so a gateway would cost more than the VM. The venues' allowlists hold the
address on the VM's own interface instead, and the firewall is what keeps the
internet out.

## Acceptance of #75 and #76

Each point of the issues, and what shows it:

| Point | How |
|---|---|
| the stack starts in mode `off` | `gembo -api prod guard` says mode `off` and `position-manager` listening |
| market data checks pass against it | `gembo -api prod health`, then `markets`, `tickers`, `funding-rates` and `opportunities` for BTC and ETH on each venue: each exits 0 with fresh data. (`make e2e-public` starts its own processes and cannot be pointed at a running API.) |
| one `make down` and `make up`, with the time recorded | `make down`, then `make up`, which prints `up: ready in N s`; record N on #75 |
| after a VM reboot the stack is healthy with nothing done by hand | `gcloud compute instances reset gembo-prod --zone europe-west1-b`, then `make status` once it is back |
| nothing is reachable from the internet | `make scan`: every port filtered |
| the operators list grants the tunnel and no SSH | `make test` (offline); and once, with a second Google account on the list, `make tunnel` works and `gcloud compute ssh gembo-prod --tunnel-through-iap` is refused. **Not yet tried: the role's permissions come from Google's documentation** |
| a CI release runs on the VM by version, rolls back, and a backup restores (#76) | the [release README](../../backend/deployments/release/README.md): deploy a version, `previous/deploy.sh`, restore into a scratch database |

## Tests

```bash
make test
```

runs `terraform test` offline (the provider is mocked: no credentials, nothing
changes) over what can reach the VM, what it runs as, who gets the tunnel, and
that the order guard is not set here, then `scripts/test-prod.sh`, which runs
`make down`, `make up` and the rest against stand-ins for `gcloud`. The startup
script has its own, which needs Docker and a network:

```bash
make test-startup   # the startup script, in a Debian 12 container with a fake Secret Manager
```

None of these starts a VM. What they cannot show: that the startup script works
on Google's image (it was run on stock Debian 12), that IAP lets an operator
through, and that the venues accept the address. The acceptance table is where
those are checked.
