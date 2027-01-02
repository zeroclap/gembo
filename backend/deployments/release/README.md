# Releases (issue #76)

A release is one version of everything the production VM runs, and of the
[public host](#the-public-stack-issue-393):

- the image of each service (`notifier` among them, issue #356, and
  `wallet-manager`, issue #384), plus `migrate`, `backup` and the
  [web app](#the-web-app-issue-396) (`web`, issue #396);
- `ghcr.io/zeroclap/gembo-release:<version>`, an image holding
  [`compose.yml`](compose.yml), the web app's [`Caddyfile`](Caddyfile), the
  scripts and `images.env`, which names each of those images **by digest**;
- `ghcr.io/zeroclap/gembo-public-release:<version>`, the same for the public
  stack, with [its own compose file](public/compose.yml) and `Caddyfile`, and the
  `public-api` image.

[`release.yml`](../../../.github/workflows/release.yml) makes them:

| Event | Version |
|---|---|
| merge to `main` | `main-` and the first 12 characters of the commit |
| a tag `v*` on a commit of `main` | the tag |

A version is released once. The workflow has no GCP identity, so CI can write
nothing in the production project.

## Once, after the first release

Make the packages public, so that the VM pulls them without a login: on GitHub,
open each `gembo-*` package, then Package settings → Change visibility → Public.
The repository is public and no image holds a secret.

## What the VM needs

Issue #75 provides it:

- Docker with the Compose plugin, and `curl`;
- to run as the `gembo-vm` service account of [`infra/prod`](../../../infra/prod/README.md),
  which can add to the backup bucket;
- `/etc/gembo/gembo.env`, readable by root only:

| Variable | Value |
|---|---|
| `DATABASE_URL` | Neon's **direct** connection string, not the pooled one: the migrations and `pg_dump` need a session of their own. Postgres 17 or older, which is what the backup image's `pg_dump` reads |
| `AUTH_JWT_SECRET` | at least 32 bytes |
| `AUTH_ADMIN_JWT_SECRET` | at least 32 bytes, a different value: it signs the tokens of the admin API (issue #398) |
| `CREDENTIALS_ENCRYPTION_KEY_BASE64` | 32 bytes in base64 |
| `NOTIFICATIONS_ENCRYPTION_KEY_BASE64` | 32 bytes in base64, a different key: it encrypts the addresses of users' webhooks |
| `BACKUP_BUCKET` | `terraform output backup_bucket` in `infra/prod` |

Optional: `GEMBO_API_BIND` (the address the API is published on, `127.0.0.1` by
default) and `GEMBO_API_PORT` (8080), `EXCHANGES`, `ORDER_GUARD_MODE` with the
`ORDER_GUARD_*` switches, all off by default, and `TRADER_CROSS_MARGIN_EXCHANGES`
(venues whose legs are opened in cross margin, `whitebit` for one with no isolated
margin; `whitebit` by default, `none` to name no venue), and
`NOTIFICATIONS_ALLOWED_NETWORKS` (networks a user's webhook may reach although
they are not public, such as `10.0.0.0/8`; none by default), and
`GEMBO_BROWSER_TRADING` (the browser order switch, issue #396: `false` by
default, so that a browser session sends and arms no order; only the owner turns
it on). Compose reads the file, so put a value that contains `$` in single quotes.

The [web app](#the-web-app-issue-396) takes three more, all optional:
`GEMBO_WEB_BIND` (the address it is published on, `127.0.0.1` by default),
`GEMBO_WEB_PORT` (8088) and `GEMBO_WEB_ORIGINS` (the address it is opened at,
`http://127.0.0.1:18088` by default).

The admin API (`admin-api`, issue #398) halts and resumes the platform,
deletes its market data and serves the order guard's totals over all users, for
staff alone. It is published on `127.0.0.1:8082` (`GEMBO_ADMIN_API_BIND`,
`GEMBO_ADMIN_API_PORT`), so staff reach it through a tunnel to the VM, with
`gembo-admin api add` and `gembo-admin api use` (the
[admin command line](../../../cli/cmd/gembo-admin/README.md), issue #401). A
release adds the `gembo-admin-api` package, which is made public like the
others.

Moving money (issue #384) takes two more, both optional:
`TRANSFER_KEYS_PUBLIC_KEY_BASE64` and `TRANSFER_KEYS_PRIVATE_KEY_BASE64`
(`wallet-manager -generate-key` makes the pair; the API gets the public half
alone and `wallet-manager` the private one). `TRANSFER_GUARD_MODE` (`off` by
default, `dry_run`, `live`) and `TRANSFER_GUARD_INTERNAL_MOVES` (`false`) switch
it on, and `configs/config.yaml` has no ceiling for `prod`, so nothing moves
there until it has one. A release adds the `gembo-wallet-manager` package, which
is made public like the others.

## The web app (issue #396)

`web` is the app of [`frontend/`](../../../frontend/README.md), built for a
release, and `edge` is a Caddy in front of it that sends `/api/` to the API and
everything else to `web`, so that a browser sees one origin. `web` holds no
setting, no secret and no database, and only `edge` is published: on
`GEMBO_WEB_BIND`, which on production is the VM's internal address, so that the
IAP tunnel is the way in.

Open it through a tunnel that ends at `127.0.0.1:18088` on your machine
(`make web-tunnel` in [`infra/prod`](../../../infra/prod/README.md#the-web-app-issue-396)).
That is the address the API takes a browser session from (`GEMBO_WEB_ORIGINS`);
a tunnel that ends elsewhere needs that variable to name it. The tunnel is what
encrypts the traffic: the edge speaks plain HTTP, and browsers keep the
session's `Secure` cookie for a loopback address (Chromium and Firefox do, Safari
does not).

Sign in with a Gembo user, as `gembo` does. The browser order switch is off
unless `GEMBO_BROWSER_TRADING` says otherwise, so a browser session sends and
arms no order; pausing your own trading works.

A release from before the web app has none: rolling back to one removes `web` and
`edge`, and the API stops taking browser sessions.

A release adds the `gembo-web` package, which is made public like the others.

## The public stack (issue #393)

The public host ([`infra/public`](../../../infra/public/README.md)) runs the
stack in [`public/`](public/compose.yml): the collector, the worker,
`public-api`, a Redis that keeps nothing, and a Caddy edge. It has no database
and no secret, so there is nothing to migrate or back up. It is unpacked and
deployed as the trading one is, from `gembo-public-release`, and rolled back the
same way.

Its settings, in `/etc/gembo/gembo.env`:

| Variable | Value |
|---|---|
| `PUBLIC_DOMAIN` | the name of the host, for which the edge gets a certificate (`:80` serves plain HTTP, for a test) |
| `EXCHANGES` | optional: the venues read and shown; every configured one by default |
| `PUBLIC_API_REQUESTS_PER_MINUTE`, `PUBLIC_API_BURST`, `PUBLIC_API_SOCKETS_PER_ADDRESS`, `PUBLIC_API_MAX_SOCKETS` | optional: the limits of `public-api`; see `configs/config.yaml` |

`GEMBO_HTTP_PORT`, `GEMBO_HTTPS_PORT` (80 and 443) and `GEMBO_API_PORT` (8080, on
this machine only) move the published ports.

## Deploy a version

A deploy restarts the trading services, so first check that nothing is open:

```bash
gembo positions list -status pending,opening,open,partially_open,closing
```

Then, on the VM, unpack the release:

```bash
sudo docker run --rm -v /opt/gembo:/opt/gembo ghcr.io/zeroclap/gembo-release:v0.1.0
```

and deploy it:

```bash
sudo /opt/gembo/releases/v0.1.0/deploy.sh
```

`deploy.sh` pulls the images, runs the migration (if the stack has one), starts
the services, waits for those with a health check (the web app is one), watches
them for 15 seconds and asks the API for its health, and the web app for a page
and for the API through its edge. `/opt/gembo/current` then points at this
release and `/opt/gembo/previous` at the one before.

To act on the running release, use its `compose.sh` where you would type
`docker compose`:

```bash
sudo /opt/gembo/current/compose.sh ps
```

## Roll back

```bash
sudo /opt/gembo/previous/deploy.sh
```

Any version unpacked earlier can be deployed again the same way. The database is
not rolled back: the older release finds a newer schema and leaves it alone. That
works because **every migration keeps the release before it working** (AGENTS.md,
Database migrations).

**Entry and exit by rules (issue #362) stop in a release from before them.** It
runs no work order: nothing is entered by rules (a deal armed with rules is not
entered at all), and **exit rules, their stop-loss and their max hold are not
acted on** while it runs. Before rolling back past them, see what waits with
`gembo rules list`, and cancel it with `gembo rules cancel`, or watch those
positions yourself. An order that is left is taken up again when a newer release
is deployed. One whose position was closed in between sends nothing, but it can
stay in `gembo rules list`: cancel it.

If a deploy fails after the migration, because a service does not stay up,
`current` still points at the last release that worked:

```bash
sudo /opt/gembo/current/deploy.sh
```

## A failed migration

The deploy stops before it touches a service. What was running keeps running and
can be restarted.

The migration that failed was undone as a whole, but the database is marked
`dirty` at its version, and a release that has that migration refuses to run it
again. Once the cause is fixed, usually in a new release, mark the database as
the version before the failed one (here 17 failed, so 16):

```bash
sudo /opt/gembo/current/compose.sh run --rm --no-deps --entrypoint sh backup -c 'psql "$DATABASE_URL" -c "UPDATE schema_migrations SET version = 16, dirty = false"'
```

## The execution log

`position-manager` keeps its execution log (issue #362) on the `executions`
volume of the VM, a file a day for a year: a record of why each chunk of an entry
or exit order was or was not sent. It is not in the database or in the backups.
Copy it off before destroying the VM:

```bash
sudo /opt/gembo/current/compose.sh cp position-manager:/var/lib/gembo/executions ./executions
```

## Backups

There are two:

- Neon keeps a history of the database, restored from its console. How far back
  it goes depends on the plan.
- The `backup` service runs `pg_dump` into the bucket when it starts, then every
  24 hours while the VM is up.

**Before stopping the VM**, take one more and see that it says `uploaded`:

```bash
sudo /opt/gembo/current/compose.sh run --rm backup once
```

A dump holds exchange keys as the database does: encrypted, with a key that is
not in it. Without `CREDENTIALS_ENCRYPTION_KEY_BASE64` they cannot be read back.

## Restore

Restore into a new, empty database: a new one in Neon, or a throwaway local one.
Do it from a machine with your own `gcloud` login, because the VM cannot read the
bucket.

```bash
gcloud storage ls -l "gs://$BACKUP_BUCKET"
```

```bash
gcloud storage cp "gs://$BACKUP_BUCKET/gembo-20270101T000000Z.dump" restore/
```

```bash
docker run --rm -v "$PWD/restore:/restore:ro" ghcr.io/zeroclap/gembo-backup:v0.1.0 restore /restore/gembo-20270101T000000Z.dump "$SCRATCH_DATABASE_URL"
```

It prints the schema version and the number of rows in each table, and refuses a
database that already has tables. To make the restored database the production
one, put its URL in the VM's env file and deploy.

## Testing it

[`test.sh`](test.sh) (`make release-test` from `backend/`) plays the VM on your
machine: it builds releases into a local registry, deploys one, opens the web app
through its edge (signs in, and is refused a sign-in from another site and an
order with the switch off), deploys a newer one with a new migration, rolls back,
deploys one whose migration fails, backs up to a stand-in for Cloud Storage and
restores into a scratch database. Then it
plays the public VM: it deploys the public stack, reaches it through the edge,
and deploys and rolls back again. CI runs it before publishing, and on pull
requests that change any of this.

[`build_test.sh`](build_test.sh) runs first and needs no Docker: it checks, with a
stand-in for `docker`, that `build.sh` signs in to the registry before every push
and again for a retry, stops at the image it cannot push, and puts into each
release the images of its own compose file; and that the web image is built with
the Node of `frontend/.nvmrc`.

It does not cover the real VM, Neon or Cloud Storage, or the registry itself:
that a push is accepted is shown only by a release on `main`.
