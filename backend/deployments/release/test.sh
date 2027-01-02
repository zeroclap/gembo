#!/bin/sh
# Runs releases on this machine as the VM does (issue #76): builds them into a
# local registry, deploys one, deploys a newer one with a new migration, rolls
# back, fails a migration, backs the database up and restores it. Then the same
# releases' public stack (issue #393), as its own VM does: deployed, reached
# through its edge, deployed again and rolled back.
#
# Needs Docker with Compose, curl and openssl, and takes ports 5055, 18080 to
# 18083 and 18443, and the subnet of the public stack.
# The stack runs in GEMBO_ENV=prod with random secrets, the order guard off and
# a throwaway Postgres; the market data collector reads Gate's public API.
# CI runs it (.github/workflows/release.yml).
set -eu
release=$(cd "$(dirname "$0")" && pwd)
backend=$(cd "$release/../.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/gembo-release-test.XXXXXX")
vm=$work/vm
publicvm=$work/public-vm
public_project=gembo-release-test-public
prefix=localhost:5055/gembo
registry=gembo-release-test-registry
password=$(openssl rand -hex 16)

arch=$(docker version --format '{{.Server.Arch}}')
export PLATFORM="linux/$arch"
export COMPOSE_PROJECT_NAME=gembo-release-test
export GEMBO_ENV_FILE="$work/gembo.env"
export GEMBO_SETTLE_SECONDS=10

cleanup() {
	status=$?
	for dir in "$vm"/releases/*; do
		[ -d "$dir" ] || continue
		[ "$status" = 0 ] || "$dir/compose.sh" logs --tail 40 || true
		"$dir/compose.sh" down --volumes --remove-orphans >/dev/null 2>&1 || true
		break
	done
	for dir in "$publicvm"/releases/*; do
		[ -d "$dir" ] || continue
		[ "$status" = 0 ] || public "$dir/compose.sh" logs --tail 40 || true
		public "$dir/compose.sh" down --volumes --remove-orphans >/dev/null 2>&1 || true
		break
	done
	docker rm --force --volumes "$registry" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# Runs a command as on the public VM: its settings and its stack.
public() { GEMBO_ENV_FILE="$work/public.env" COMPOSE_PROJECT_NAME="$public_project" "$@"; }

step() { printf '\n=== %s\n' "$*"; }
die() {
	echo "FAIL: $*" >&2
	exit 1
}
expect() { # what, got, want
	[ "$2" = "$3" ] || die "$1 is '$2', want '$3'"
}

# build VERSION SOURCE
build() { BACKEND=$2 "$release/build.sh" "$1" "$prefix"; }

# Unpacks a release as the VM does, and adds what stands in for the services
# that production has outside the VM: Neon and Google's APIs.
install() {
	docker run --rm --user "$(id -u):$(id -g)" -v "$vm:/opt/gembo" "$prefix-release:$1"
	cat >"$vm/releases/$1/compose.override.yml" <<YAML
services:
  postgres:
    image: postgres:17-alpine
    environment:
      POSTGRES_USER: gembo
      POSTGRES_PASSWORD: $password
      POSTGRES_DB: gembo
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "gembo", "-h", "127.0.0.1"]
      interval: 2s
      retries: 30
  gcp:
    image: python:3.12-slim
    command: ["python", "-u", "/fake_gcp.py", "/bucket"]
    user: "$(id -u):$(id -g)"
    volumes:
      - $release/testdata/fake_gcp.py:/fake_gcp.py:ro
      - $work/bucket:/bucket
  migrate:
    depends_on:
      postgres:
        condition: service_healthy
  backup:
    environment:
      GCE_METADATA_URL: http://gcp:8000
      GCS_URL: http://gcp:8000
    depends_on:
      postgres:
        condition: service_healthy
      gcp:
        condition: service_started
YAML
}

current() { "$vm/current/compose.sh" "$@"; }
sql() { current exec -T postgres psql -U gembo -d "${2:-gembo}" -XAt -v ON_ERROR_STOP=1 -c "$1"; }
running_image() { docker inspect --format '{{.Config.Image}}' "$(current ps --quiet "$1")"; }
released_image() { # version, variable
	sed -n "s/^$2=//p" "$vm/releases/$1/images.env"
}
linked() { basename "$(cd -P "$vm/$1" && pwd)"; }
healthy() { curl -fsS --max-time 5 --retry 15 --retry-delay 1 --retry-all-errors http://127.0.0.1:18080/v1/health >/dev/null; }
admin() { curl -s --max-time 5 --retry 15 --retry-delay 1 --retry-all-errors "$@"; }

mkdir -p "$vm" "$work/bucket"
cat >"$GEMBO_ENV_FILE" <<ENV
DATABASE_URL=postgres://gembo:$password@postgres:5432/gembo?sslmode=disable
AUTH_JWT_SECRET=$(openssl rand -hex 32)
AUTH_ADMIN_JWT_SECRET=$(openssl rand -hex 32)
CREDENTIALS_ENCRYPTION_KEY_BASE64=$(openssl rand -base64 32)
NOTIFICATIONS_ENCRYPTION_KEY_BASE64=$(openssl rand -base64 32)
BACKUP_BUCKET=test-backups
GEMBO_API_PORT=18080
GEMBO_ADMIN_API_PORT=18083
EXCHANGES=gate
ENV
step "how build.sh pushes"
"$release/build_test.sh"

docker run --detach --name "$registry" --publish 127.0.0.1:5055:5000 registry:2 >/dev/null

step "build release test-1"
build test-1 "$backend"
if build test-1 "$backend" >"$work/again.log" 2>&1; then die "a version was released twice"; fi
grep -q 'already released' "$work/again.log" || die "the second build failed for another reason: $(cat "$work/again.log")"

step "deploy test-1"
install test-1
"$vm/releases/test-1/deploy.sh"
expect "current" "$(linked current)" test-1
expect "the api's image" "$(running_image api)" "$(released_image test-1 GEMBO_IMAGE_API)"
# The admin API is a program of its own, on a port of its own (issue #398).
admin http://127.0.0.1:18083/v1/health | grep -q '"api":"admin"' || die "the admin api does not answer"
expect "the admin api without a token" "$(admin -o /dev/null -w '%{http_code}' -X POST http://127.0.0.1:18083/v1/order-guard/halt)" 401
# wallet-manager starts with no key to move money and the guard off (issue #384),
# and stays up.
sleep 5
expect "wallet-manager" "$(docker inspect --format '{{.State.Status}} {{.RestartCount}}' "$(current ps --quiet wallet-manager)")" "running 0"
first_schema=$(sql 'SELECT version FROM schema_migrations')
sql "INSERT INTO users (email, password_hash) VALUES ('restore@example.test', 'unused')" >/dev/null

step "build and deploy test-2, which brings a migration"
cp -R "$backend" "$work/source-2"
rm -rf "$work/source-2/bin"
echo 'CREATE TABLE release_test (id int);' >"$work/source-2/internal/store/postgres/migrations/900_release_test.up.sql"
build test-2 "$work/source-2"
install test-2
"$vm/releases/test-2/deploy.sh"
expect "current" "$(linked current)" test-2
expect "previous" "$(linked previous)" test-1
expect "the schema version" "$(sql 'SELECT version FROM schema_migrations')" 900
expect "the api's image" "$(running_image api)" "$(released_image test-2 GEMBO_IMAGE_API)"

step "roll back to test-1"
"$vm/previous/deploy.sh" >"$work/rollback.log" 2>&1 || die "rollback failed: $(cat "$work/rollback.log")"
cat "$work/rollback.log"
grep -q 'from a newer release' "$work/rollback.log" || die "the migration step did not say that the schema is newer"
expect "current" "$(linked current)" test-1
expect "previous" "$(linked previous)" test-2
for service in api admin-api position-manager account-data-collector; do
	variable=GEMBO_IMAGE_$(echo "$service" | tr 'a-z-' 'A-Z_')
	expect "the image of $service" "$(running_image "$service")" "$(released_image test-1 "$variable")"
done
expect "the schema version" "$(sql 'SELECT version FROM schema_migrations')" 900

step "a release whose migration fails"
cp -R "$work/source-2" "$work/source-3"
echo 'CREATE TABLE half (id int); SELECT no_such_function();' >"$work/source-3/internal/store/postgres/migrations/901_broken.up.sql"
build test-3 "$work/source-3"
install test-3
started=$(docker inspect --format '{{.State.StartedAt}}' "$(current ps --quiet api)")
if "$vm/releases/test-3/deploy.sh" >"$work/broken.log" 2>&1; then die "a release with a failing migration was deployed"; fi
grep -q 'the migration failed' "$work/broken.log" || die "it failed for another reason: $(cat "$work/broken.log")"
expect "current" "$(linked current)" test-1
expect "the api's start time" "$(docker inspect --format '{{.State.StartedAt}}' "$(current ps --quiet api)")" "$started"
expect "the table half" "$(sql "SELECT coalesce(to_regclass('half')::text, 'absent')")" absent
# What runs can still be restarted.
current restart api position-manager account-data-collector
healthy || die "the api of the running release does not restart"

step "recover: mark the database as the version before, deploy again"
current run --rm --no-deps --entrypoint sh backup -c \
	'psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -c "UPDATE schema_migrations SET version = 900, dirty = false"'
"$vm/releases/test-2/deploy.sh"
expect "current" "$(linked current)" test-2

step "back up"
current logs backup | grep -q 'backup: uploaded' || die "the daily service made no backup when it started"
sleep 1 # a backup is named by the second
current run --rm backup once | tee "$work/backup.log"
name=$(sed -n 's|.*uploaded gs://test-backups/\(gembo-.*\.dump\) .*|\1|p' "$work/backup.log")
[ -s "$work/bucket/$name" ] || die "the backup is not in the bucket"
if current run --rm -e GCS_URL=http://gcp:9 backup once; then die "a backup that was not uploaded succeeded"; fi

step "restore into a scratch database"
current exec -T postgres createdb -U gembo scratch
scratch="postgres://gembo:$password@postgres:5432/scratch?sslmode=disable"
current run --rm --volume "$work/bucket:/restore:ro" backup restore "/restore/$name" "$scratch" | tee "$work/restore.log"
grep -qx 'schema version 900' "$work/restore.log" || die "the restored schema version is wrong"
grep -qx 'users rows: 1' "$work/restore.log" || die "the user did not come back"
expect "the restored user" "$(sql 'SELECT email FROM users' scratch)" restore@example.test
if current run --rm --volume "$work/bucket:/restore:ro" backup restore "/restore/$name" "$scratch"; then
	die "restored over a database that was not empty"
fi

step "the public stack of test-1"
# It has no secret: its settings are these.
cat >"$work/public.env" <<ENV
PUBLIC_DOMAIN=:80
EXCHANGES=gate
GEMBO_API_PORT=18081
GEMBO_HTTP_PORT=18082
GEMBO_HTTPS_PORT=18443
ENV
mkdir -p "$publicvm"
unpack() { docker run --rm --user "$(id -u):$(id -g)" -v "$publicvm:/opt/gembo" "$prefix-public-release:$1"; }
unpack test-1
public "$publicvm/releases/test-1/deploy.sh"
public_current() { public "$publicvm/current/compose.sh" "$@"; }
expect "the public stack's services" "$(public_current config --services | sort | tr '\n' ' ')" \
	"arbitrage-worker edge market-data-collector public-api redis "
expect "public-api's address" "$(public_current port public-api 8080)" 127.0.0.1:18081

step "what a visitor reaches, through the edge"
edge=http://127.0.0.1:18082
get() { curl -fsS --max-time 5 --retry 15 --retry-delay 1 --retry-all-errors "$@"; }
code() { curl -s -o /dev/null -w '%{http_code}' --max-time 5 "$@"; }
get "$edge/api/v1/health" | grep -q '"environment":"prod"' || die "the edge does not reach public-api"
get "$edge/api/v1/exchanges" | grep -q '"gate"' || die "public-api does not serve the venue of the stack"
expect "what is not under /api/" "$(code "$edge/v1/health")" 404
expect "a private route" "$(code "$edge/api/v1/positions")" 404
expect "a private write" "$(code -X POST "$edge/api/v1/auth/login")" 404
# The limit is per visitor, and a visitor cannot name itself: the edge says who
# connected. Every ticker costs 10 of a burst of 60.
limited=no
for i in $(seq 1 12); do
	[ "$(code -H "X-Forwarded-For: 198.51.100.$i" "$edge/api/v1/tickers")" != 429 ] || limited=yes
done
expect "the limit on a visitor who claims to be another each time" "$limited" yes

step "deploy the public stack of test-2, and roll back"
unpack test-2
public "$publicvm/releases/test-2/deploy.sh"
expect "the public current" "$(basename "$(cd -P "$publicvm/current" && pwd)")" test-2
public "$publicvm/previous/deploy.sh"
expect "the public current" "$(basename "$(cd -P "$publicvm/current" && pwd)")" test-1
expect "public-api's image" "$(docker inspect --format '{{.Config.Image}}' "$(public_current ps --quiet public-api)")" \
	"$(sed -n 's/^GEMBO_IMAGE_PUBLIC_API=//p' "$publicvm/releases/test-1/images.env")"

step "PASS: releases deploy, roll back from schema 900 to a build that stops at $first_schema, and restore; the public stack serves through its edge"
