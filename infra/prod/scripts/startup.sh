#!/bin/bash
# The startup script of the production VM (issue #75). It runs as root on every
# boot, the first and each one after a stop, a reboot or a crash, and it is safe
# to run again at any time:
#
#   1. installs Docker and Compose, if they are not there;
#   2. writes /etc/gembo/gembo.env from Secret Manager and the instance's
#      attributes, which is what a release needs (backend/deployments/release);
#   3. deploys the first release, if none has ever been deployed;
#   4. waits for the API, and says whether it answers.
#
# It does not start or restart a service of a release that is deployed: Compose
# brings those back itself after a reboot (restart: unless-stopped), and a
# service that someone stopped on purpose stays stopped. So a reboot needs
# nothing done by hand, and this script cannot restart a service under an open
# position.
#
# Its lines are in the serial console (`make startup-log`) and in
# `journalctl -u google-startup-scripts`. To run it again by hand, for instance
# after adding the values of the secrets: `make reconfigure`.
set -euo pipefail

# The three that a test points somewhere else (scripts/test-startup.sh).
metadata=${GCE_METADATA_URL:-http://metadata.google.internal}/computeMetadata/v1
secrets_url=${SECRET_MANAGER_URL:-https://secretmanager.googleapis.com}
env_file=${GEMBO_ENV_FILE:-/etc/gembo/gembo.env}
root=/opt/gembo

# The part of the env file this script writes, and the lines around it that it
# keeps, such as the order guard's switches that the owner sets by hand (#79).
begin='# >>> managed by startup.sh: rewritten on every boot. Edit outside these lines.'
end='# <<< managed by startup.sh'

say() { echo "gembo-startup: $*"; }
meta() { curl -fsS --max-time 10 -H 'Metadata-Flavor: Google' "$metadata/$1"; }
# An attribute that is not set is empty.
attr() { meta "instance/attributes/$1" 2>/dev/null || true; }

install_docker() {
	if ! docker compose version >/dev/null 2>&1; then
		say "installing Docker from Docker's own repository"
		export DEBIAN_FRONTEND=noninteractive
		apt-get update -qq
		apt-get install -y -qq ca-certificates curl gnupg jq
		install -m 0755 -d /etc/apt/keyrings
		key=$(mktemp)
		curl -fsSL --max-time 30 https://download.docker.com/linux/debian/gpg -o "$key"
		# Docker's published fingerprint. A key that is not that one is not trusted.
		fingerprint=$(gpg --show-keys --with-colons "$key" | awk -F: '/^fpr:/ {print $10; exit}')
		if [ "$fingerprint" != 9DC858229FC7DD38854AE2D88D81803C0EBFCD88 ]; then
			say "Docker's key has the fingerprint '$fingerprint', not the one it publishes: not installing"
			exit 1
		fi
		install -m 0644 "$key" /etc/apt/keyrings/docker.asc
		rm -f "$key"
		codename=$(. /etc/os-release && echo "$VERSION_CODENAME")
		echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian $codename stable" \
			>/etc/apt/sources.list.d/docker.list
		apt-get update -qq
		apt-get install -y -qq docker-ce docker-ce-cli containerd.io docker-compose-plugin
	fi
	command -v jq >/dev/null || apt-get install -y -qq jq
	systemctl enable --now docker
}

# The latest version of a secret, on stdout. Fails, saying why, when it has none;
# an optional one with no version is 3, which the caller speaks for.
secret() {
	local name=$1 optional=${2:-} out code
	out=$(mktemp)
	code=$(curl -sS --max-time 20 -o "$out" -w '%{http_code}' -H "Authorization: Bearer $token" \
		"$secrets_url/v1/projects/$project/secrets/$name/versions/latest:access") || code=000
	if [ "$code" != 200 ]; then
		rm -f "$out"
		if [ "$code" = 404 ] && [ -n "$optional" ]; then
			return 3
		fi
		# On stderr: the caller reads this function's stdout as the value.
		say "secret $name has no value to read (HTTP $code): add one, then run this again" >&2
		return 1
	fi
	jq -er .payload.data "$out" | base64 -d
	rm -f "$out"
}

render_env() {
	local project token pair var attribute optional name value status missing=0 block
	project=$(meta project/project-id)
	token=$(meta instance/service-accounts/default/token | jq -er .access_token)
	block=$(mktemp)

	# The environment variable, and the attribute that names its secret.
	for pair in \
		"DATABASE_URL gembo-secret-database-url" \
		"AUTH_JWT_SECRET gembo-secret-auth-jwt-secret" \
		"AUTH_ADMIN_JWT_SECRET gembo-secret-auth-admin-jwt-secret" \
		"CREDENTIALS_ENCRYPTION_KEY_BASE64 gembo-secret-credentials-encryption-key" \
		"NOTIFICATIONS_ENCRYPTION_KEY_BASE64 gembo-secret-notifications-encryption-key" \
		"TRANSFER_KEYS_PUBLIC_KEY_BASE64 gembo-secret-transfer-keys-public-key optional" \
		"TRANSFER_KEYS_PRIVATE_KEY_BASE64 gembo-secret-transfer-keys-private-key optional"; do
		read -r var attribute optional <<<"$pair"
		name=$(attr "$attribute")
		if [ -z "$name" ]; then
			say "the instance has no attribute $attribute"
			missing=1
			continue
		fi
		status=0
		value=$(secret "$name" "$optional") || status=$?
		if [ "$status" = 3 ] && [ -n "$optional" ]; then
			say "$var is left unset: moves of money stay off"
			continue
		fi
		if [ "$status" != 0 ]; then
			missing=1
			continue
		fi
		# Compose reads a value in single quotes as it is, a $ in it included, and
		# has no way to write a quote in one.
		case $value in
		*\'* | *$'\n'*)
			say "secret $name holds a quote or a line break, which the env file cannot carry"
			missing=1
			continue
			;;
		esac
		printf "%s='%s'\n" "$var" "$value" >>"$block"
	done
	if [ "$missing" != 0 ]; then
		rm -f "$block"
		return 1
	fi

	{
		printf "BACKUP_BUCKET='%s'\n" "$(attr gembo-backup-bucket)"
		printf "GEMBO_API_BIND='%s'\n" "$(attr gembo-api-bind)"
		printf "GEMBO_API_PORT='%s'\n" "$(attr gembo-api-port)"
		# The web app is published where the API is: on the internal address,
		# which only the tunnel reaches (issue #396).
		printf "GEMBO_WEB_BIND='%s'\n" "$(attr gembo-api-bind)"
		printf "GEMBO_WEB_PORT='%s'\n" "$(attr gembo-web-port)"
		exchanges=$(attr gembo-exchanges)
		[ -z "$exchanges" ] || printf "EXCHANGES='%s'\n" "$exchanges"
	} >>"$block"

	install -d -m 0700 "$(dirname "$env_file")"
	tmp=$(mktemp "$env_file.XXXXXX")
	{
		if [ -f "$env_file" ]; then
			awk -v b="$begin" -v e="$end" '$0 == b {skip = 1} !skip {print} $0 == e {skip = 0}' "$env_file"
		fi
		echo "$begin"
		cat "$block"
		echo "$end"
	} >"$tmp"
	chmod 0600 "$tmp"
	mv "$tmp" "$env_file"
	rm -f "$block"
	say "wrote $env_file"
}

deploy_first_release() {
	local version
	if [ -L "$root/current" ]; then
		say "release $(basename "$(readlink -f "$root/current")") is deployed"
		return 0
	fi
	version=$(attr gembo-initial-release)
	if [ -z "$version" ]; then
		say "no release is deployed, and none is named (initial_release): deploy one as backend/deployments/release/README.md says"
		return 0
	fi
	if ! [[ $version =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]]; then
		say "'$version' is not a release name"
		return 1
	fi
	mkdir -p "$root"
	say "unpacking release $version"
	docker run --rm -v "$root:$root" "ghcr.io/zeroclap/gembo-release:$version" ||
		{
			say "cannot unpack $version: is the gembo-release package public (release README, Once, after the first release)?"
			return 1
		}
	"$root/releases/$version/deploy.sh"
}

wait_for_api() {
	local bind port
	bind=$(attr gembo-api-bind)
	port=$(attr gembo-api-port)
	for _ in $(seq 1 36); do
		if curl -fsS --max-time 3 "http://$bind:$port/v1/health" >/dev/null 2>&1; then
			say "the API answers at $bind:$port"
			return 0
		fi
		sleep 5
	done
	say "the API does not answer at $bind:$port: see $root/current/compose.sh ps and logs"
	return 1
}

main() {
	install_docker
	if ! render_env; then
		say "the stack is not started: it needs the values above"
		exit 0
	fi
	deploy_first_release
	if [ -L "$root/current" ]; then
		wait_for_api
	fi
}

# Run, unless a test has sourced this file to call one function.
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
	main
fi
