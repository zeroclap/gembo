# The public host (issue #393)

Terraform for the host that shows Gembo's market data to anyone, with no
account. Agents write it; the owner applies it. Nothing here is applied.

It is a host of its own, in a GCP project of its own, with its own Redis, and it
has **no connection to the trading host**: no peering, VPN or shared secret. It
runs the public stack of a [release](../../backend/deployments/release/README.md):

| Service | What it does |
|---|---|
| `market-data-collector` | reads every configured venue's public market data |
| `arbitrage-worker` | works out the opportunities from it |
| `public-api` | serves them, read-only, to a limit per visitor ([`cmd/public-api`](../../backend/cmd/public-api/main.go)) |
| `redis` | holds what the three share. Nothing is kept on disk |
| `edge` (Caddy) | the only thing the internet reaches: TLS for the domain, `/api/*` to `public-api` |

There is no database, no account, no exchange key and no secret of any kind on
it. The account the VM runs as has no role.

## What it creates

| File | Resources |
|---|---|
| [`network.tf`](network.tf) | a network and subnet, the reserved public address, firewall rules that admit the internet on 80 and 443 and IAP on 22, the APIs, and the removal of `roles/editor` from the default compute account |
| [`vm.tf`](vm.tf) | the VM (Debian 12, `e2-standard-2`, 30 GB, europe-west1, shielded, OS Login) and `gembo-public-vm`, a service account with no role |
| [`scripts/startup.sh`](scripts/startup.sh) | what the VM does on every boot: installs Docker, writes its env file, deploys the first release, waits for `public-api` |

## Apply

You need a new GCP project with billing enabled, `gcloud` signed in as its owner,
Terraform 1.9 or later, and a domain whose DNS you can change. Put your settings
in a file that git ignores (`*.tfvars`):

```hcl
# public.tfvars
project_id      = "<the public project's ID>"
domain          = "data.example.com"
initial_release = "main-0123456789ab" # a published release
```

```bash
terraform init
```

```bash
terraform plan -var-file=public.tfvars -out=tfplan
```

Read the plan, then:

```bash
terraform apply tfplan
```

Then:

1. **Make the release packages public**, if you have not: `gembo-public-release`,
   `gembo-public-api`, and the two the stack shares with the trading one
   (`gembo-market-data-collector`, `gembo-arbitrage-worker`). The VM pulls them
   without a login. See the [release README](../../backend/deployments/release/README.md).
2. **Point the domain** at `terraform output public_ip` with an A record. The
   edge asks for its certificate once the name resolves to it, and tries again
   until then.
3. **Check it:**

   ```bash
   curl https://data.example.com/api/v1/health
   ```

## Operating it

SSH is the owner's, through IAP:

```bash
gcloud compute ssh gembo-public --project "<id>" --zone europe-west1-b --tunnel-through-iap
```

On the VM, `compose.sh` is `docker compose` for the release that runs:

```bash
sudo /opt/gembo/current/compose.sh ps
```

A new version is unpacked and deployed by hand, and rolled back the same way
(there is no database, so nothing is migrated):

```bash
sudo docker run --rm -v /opt/gembo:/opt/gembo ghcr.io/zeroclap/gembo-public-release:v0.1.0
sudo /opt/gembo/releases/v0.1.0/deploy.sh
```

```bash
sudo /opt/gembo/previous/deploy.sh
```

A deploy takes the public side down for some seconds. Nothing else depends on it.

### Limits

`public-api` allows a visitor 300 units a minute and 60 at once, where one thing
costs 1 and every opportunity or ticker costs 10, and 10 live feeds of one
address, 2000 in all. To change them, add the `PUBLIC_API_*` variables to
`/etc/gembo/gembo.env` outside the block the startup script writes, and deploy
again.

### Venues

Every venue the configuration enables is read and shown. `exchanges` in
`public.tfvars` narrows it: after `terraform apply`, write the env file again and
deploy the running release again.

```bash
sudo google_metadata_script_runner startup
sudo /opt/gembo/current/deploy.sh
```

A venue's terms of use may not allow its data to be shown to third parties: issue
#365 has what was found. Showing every venue is the owner's decision (issue
#393).

## Cost

An estimate to check against
[Google's calculator](https://cloud.google.com/products/calculator) before relying
on it. These are list prices as recalled, not looked up for this.

| | A month, running 24/7 |
|---|---|
| VM `e2-standard-2`, europe-west1 | about $55 |
| 30 GB `pd-balanced` disk | about $3 |
| the public address | about $4 |
| the data sent to visitors | about $0.12 a GB, which depends on how many come |

Market data comes in, which is free. Nothing here limits how much is sent out
beyond the limits per visitor, so put a budget alert on the project.

## Tests

```bash
make test
```

runs `terraform test` offline (the provider is mocked) and
[`scripts/test-startup.sh`](scripts/test-startup.sh), which needs nothing but
`bash`. Neither starts a VM. What they cannot show: that the startup script works
on Google's image, that the certificate is issued, and how much of the machine
the collector and the worker use.
