#!/bin/bash
# Runs inside the container that test-startup.sh starts. It plays the VM's
# startup script against a fake metadata server and Secret Manager.
set -euo pipefail

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null
apt-get install -y -qq curl jq python3 >/dev/null

export FAKE_GCP=/tmp/world.json
export GCE_METADATA_URL=http://127.0.0.1:8099
export SECRET_MANAGER_URL=http://127.0.0.1:8099
export GEMBO_ENV_FILE=/tmp/etc/gembo.env

# The fake's answers: the instance's attributes and the secrets that have a value.
world() {
	cat >"$FAKE_GCP" <<JSON
{"project": "test-project",
 "attributes": {
   "gembo-api-bind": "10.10.0.5", "gembo-api-port": "8080", "gembo-web-port": "8088",
   "gembo-backup-bucket": "test-backups", "gembo-exchanges": "bybit,binance,okx",
   "gembo-initial-release": "${release-v0.1.0}",
   "gembo-secret-database-url": "gembo-database-url",
   "gembo-secret-auth-jwt-secret": "gembo-auth-jwt-secret",
   "gembo-secret-auth-admin-jwt-secret": "gembo-auth-admin-jwt-secret",
   "gembo-secret-credentials-encryption-key": "gembo-credentials-encryption-key",
   "gembo-secret-notifications-encryption-key": "gembo-notifications-encryption-key",
   "gembo-secret-transfer-keys-public-key": "gembo-transfer-keys-public-key",
   "gembo-secret-transfer-keys-private-key": "gembo-transfer-keys-private-key"},
 "secrets": $1}
JSON
}

database_url='postgres://u:p$a$$@host/db?sslmode=require'
jwt='0123456789abcdef0123456789abcdef0123'
admin_jwt='fedcba9876543210fedcba9876543210fedc'
key='AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA='
notify_key='BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB='
everything=$(jq -n --arg d "$database_url" --arg j "$jwt" --arg a "$admin_jwt" --arg k "$key" --arg n "$notify_key" \
	'{"gembo-database-url": $d, "gembo-auth-jwt-secret": $j, "gembo-auth-admin-jwt-secret": $a, "gembo-credentials-encryption-key": $k,
	  "gembo-notifications-encryption-key": $n}')

world '{}'
python3 /scripts/testdata/fake_gcp.py 8099 &
server=$!
trap 'kill $server' EXIT
for _ in $(seq 1 30); do
	curl -fsS -H 'Metadata-Flavor: Google' "$GCE_METADATA_URL/computeMetadata/v1/project/project-id" >/dev/null 2>&1 && break
	sleep 0.2
done

# shellcheck source=../startup.sh
. /scripts/startup.sh
set +e

failures=0
# check DESCRIPTION CONDITION: the condition is shell, evaluated here.
check() {
	if eval "$2"; then
		echo "ok   $1"
	else
		echo "FAIL $1"
		failures=$((failures + 1))
	fi
}

# --- every secret has a value -----------------------------------------------
world "$everything"
render_env >/tmp/out 2>&1
status=$?
check "renders with all five values" '[ "$status" = 0 ] && grep -q wrote /tmp/out'
# shellcheck disable=SC2034 # read by the checks below, through eval
expected=$(printf "DATABASE_URL='%s'" "$database_url")
check "the database URL is single-quoted, its dollars as they are" 'grep -qxF -- "$expected" "$GEMBO_ENV_FILE"'
check "the keys and secrets are written" 'grep -qxF "AUTH_JWT_SECRET='"'$jwt'"'" "$GEMBO_ENV_FILE" && grep -qxF "AUTH_ADMIN_JWT_SECRET='"'$admin_jwt'"'" "$GEMBO_ENV_FILE" && grep -qxF "CREDENTIALS_ENCRYPTION_KEY_BASE64='"'$key'"'" "$GEMBO_ENV_FILE" && grep -qxF "NOTIFICATIONS_ENCRYPTION_KEY_BASE64='"'$notify_key'"'" "$GEMBO_ENV_FILE"'
check "the bucket, bind address and venues are written" 'grep -qxF "BACKUP_BUCKET='"'test-backups'"'" "$GEMBO_ENV_FILE" && grep -qxF "GEMBO_API_BIND='"'10.10.0.5'"'" "$GEMBO_ENV_FILE" && grep -qxF "EXCHANGES='"'bybit,binance,okx'"'" "$GEMBO_ENV_FILE"'
check "the web app's address and port are written" 'grep -qxF "GEMBO_WEB_BIND='"'10.10.0.5'"'" "$GEMBO_ENV_FILE" && grep -qxF "GEMBO_WEB_PORT='"'8088'"'" "$GEMBO_ENV_FILE"'
check "only root can read it" '[ "$(stat -c %a "$GEMBO_ENV_FILE")" = 600 ]'
check "the order guard is not written" '! grep -q ORDER_GUARD "$GEMBO_ENV_FILE"'
check "the transfer keys, which have no value, are left out and said so" '! grep -q TRANSFER_ "$GEMBO_ENV_FILE" && grep -q "TRANSFER_KEYS_PRIVATE_KEY_BASE64 is left unset" /tmp/out'

# --- the optional transfer keys, when they have a value ----------------------
world "$(printf '%s' "$everything" | jq '. + {"gembo-transfer-keys-public-key": "pub=", "gembo-transfer-keys-private-key": "priv="}')"
render_env >/tmp/out 2>&1
status=$?
check "transfer keys with a value are written" '[ "$status" = 0 ] && grep -qxF "TRANSFER_KEYS_PUBLIC_KEY_BASE64='"'pub='"'" "$GEMBO_ENV_FILE" && grep -qxF "TRANSFER_KEYS_PRIVATE_KEY_BASE64='"'priv='"'" "$GEMBO_ENV_FILE"'
check "the transfer guard is not written" '! grep -q TRANSFER_GUARD "$GEMBO_ENV_FILE"'
rm -f "$GEMBO_ENV_FILE"
world "$everything"
render_env >/dev/null 2>&1

# --- what the owner adds by hand survives, and nothing is written twice ------
{
	echo "ORDER_GUARD_MODE=dry_run"
	cat "$GEMBO_ENV_FILE"
	echo "ORDER_GUARD_AUTO_CLOSE=true"
} >/tmp/edited
cp /tmp/edited "$GEMBO_ENV_FILE"
render_env >/dev/null 2>&1
render_env >/dev/null 2>&1
check "a line before the block is kept" 'grep -qx ORDER_GUARD_MODE=dry_run "$GEMBO_ENV_FILE"'
check "a line after the block is kept" 'grep -qx ORDER_GUARD_AUTO_CLOSE=true "$GEMBO_ENV_FILE"'
check "the block is there once" '[ "$(grep -c "^# >>> managed" "$GEMBO_ENV_FILE")" = 1 ] && [ "$(grep -c "^DATABASE_URL=" "$GEMBO_ENV_FILE")" = 1 ] && [ "$(grep -c "^# <<< managed" "$GEMBO_ENV_FILE")" = 1 ]'

# --- a new value replaces the old one ----------------------------------------
world "$(jq -n --arg j "$jwt" --arg a "$admin_jwt" --arg k "$key" --arg n "$notify_key" '{"gembo-database-url": "postgres://new@host/db", "gembo-auth-jwt-secret": $j, "gembo-auth-admin-jwt-secret": $a, "gembo-credentials-encryption-key": $k, "gembo-notifications-encryption-key": $n}')"
render_env >/dev/null 2>&1
check "a rotated secret is rewritten" 'grep -qxF "DATABASE_URL='"'postgres://new@host/db'"'" "$GEMBO_ENV_FILE" && ! grep -q "postgres://u:" "$GEMBO_ENV_FILE"'

# --- a secret with no value yet: nothing is written, and it says which -------
rm -f "$GEMBO_ENV_FILE"
world "$(jq -n --arg j "$jwt" '{"gembo-database-url": "postgres://u@host/db", "gembo-auth-jwt-secret": $j}')"
render_env >/tmp/out 2>&1
status=$?
check "a secret with no version fails" '[ "$status" != 0 ]'
check "it names the secret and the status" 'grep -q "gembo-credentials-encryption-key has no value to read (HTTP 404)" /tmp/out'
check "it writes no env file" '[ ! -e "$GEMBO_ENV_FILE" ]'

# --- a value that cannot be quoted is refused -------------------------------
world "$(jq -n --arg k "$key" '{"gembo-database-url": "postgres://u@host/db", "gembo-auth-jwt-secret": "it'"'"'s a quote", "gembo-credentials-encryption-key": $k}')"
render_env >/tmp/out 2>&1
status=$?
check "a value with a single quote is refused" '[ "$status" != 0 ] && grep -q "holds a quote or a line break" /tmp/out && [ ! -e "$GEMBO_ENV_FILE" ]'

# --- the release name is checked before it reaches docker ---------------------
root=/tmp/no-release
release='v1; rm -rf /' world "$everything"
deploy_first_release >/tmp/out 2>&1
status=$?
check "a release name that is not a tag is refused" '[ "$status" != 0 ] && grep -q "is not a release name" /tmp/out'

release='' world "$everything"
deploy_first_release >/tmp/out 2>&1
status=$?
check "no release named: says so and deploys nothing" '[ "$status" = 0 ] && grep -q "none is named" /tmp/out'

mkdir -p /tmp/deployed/releases/v0.9.0
ln -s /tmp/deployed/releases/v0.9.0 /tmp/deployed/current
# shellcheck disable=SC2034 # read by startup.sh, which this file sources
root=/tmp/deployed
deploy_first_release >/tmp/out 2>&1
check "a deployed release is left alone" 'grep -q "release v0.9.0 is deployed" /tmp/out'

# --- Docker comes from Docker's repository, with the key it publishes --------
# Needs the network, and takes a minute. There is no systemd here, so enabling
# the service is a stub.
printf '#!/bin/sh\necho "systemctl $*"\n' >/usr/local/bin/systemctl
chmod +x /usr/local/bin/systemctl
install_docker >/tmp/out 2>&1
status=$?
check "Docker and Compose are installed from Docker's repository" '[ "$status" = 0 ] && docker compose version >/dev/null 2>&1'
if [ "$status" != 0 ]; then
	tail -n 15 /tmp/out
fi
install_docker >/tmp/out 2>&1
check "a second run installs nothing" '! grep -q "installing Docker" /tmp/out'

if [ "$failures" != 0 ]; then
	echo "$failures failed"
	exit 1
fi
echo "all passed"
