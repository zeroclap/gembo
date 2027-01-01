#!/bin/bash
# The startup script of the public VM (issue #393). It runs as root on every
# boot and is safe to run again at any time:
#
#   1. installs Docker and Compose, if they are not there;
#   2. writes /etc/gembo/gembo.env from the instance's attributes. There is no
#      secret on this machine;
#   3. deploys the first release's public stack, if none has ever been deployed;
#   4. waits for public-api, and says whether it answers.
#
# It does not start or restart a service of a release that is deployed: Compose
# brings those back itself after a reboot (restart: unless-stopped).
#
# Its lines are in the serial console and in
# `journalctl -u google-startup-scripts`.
set -euo pipefail

# The ones that a test points somewhere else (scripts/test-startup.sh).
metadata=${GCE_METADATA_URL:-http://metadata.google.internal}/computeMetadata/v1
env_file=${GEMBO_ENV_FILE:-/etc/gembo/gembo.env}
root=${GEMBO_ROOT:-/opt/gembo}

# The part of the env file this script writes, and the lines around it that it
# keeps, such as a limit of public-api that the owner set by hand.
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
		apt-get install -y -qq ca-certificates curl gnupg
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
	systemctl enable --now docker
}

render_env() {
	local domain exchanges tmp
	domain=$(attr gembo-domain)
	exchanges=$(attr gembo-exchanges)
	if ! [[ $domain =~ ^[a-z0-9.-]+$ ]]; then
		say "the instance has no usable domain ('$domain'): the stack is not configured"
		return 1
	fi
	if ! [[ $exchanges =~ ^[a-z0-9,]*$ ]]; then
		say "'$exchanges' is not a list of venues"
		return 1
	fi

	install -d -m 0755 "$(dirname "$env_file")"
	tmp=$(mktemp "$env_file.XXXXXX")
	{
		if [ -f "$env_file" ]; then
			awk -v b="$begin" -v e="$end" '$0 == b {skip = 1} !skip {print} $0 == e {skip = 0}' "$env_file"
		fi
		echo "$begin"
		echo "PUBLIC_DOMAIN=$domain"
		[ -z "$exchanges" ] || echo "EXCHANGES=$exchanges"
		echo "$end"
	} >"$tmp"
	chmod 0644 "$tmp"
	mv "$tmp" "$env_file"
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
	say "unpacking the public release $version"
	docker run --rm -v "$root:$root" "ghcr.io/zeroclap/gembo-public-release:$version" ||
		{
			say "cannot unpack $version: is the gembo-public-release package public (release README, Once, after the first release)?"
			return 1
		}
	"$root/releases/$version/deploy.sh"
}

wait_for_api() {
	for _ in $(seq 1 36); do
		if curl -fsS --max-time 3 "http://127.0.0.1:8080/v1/health" >/dev/null 2>&1; then
			say "public-api answers"
			return 0
		fi
		sleep 5
	done
	say "public-api does not answer: see $root/current/compose.sh ps and logs"
	return 1
}

main() {
	install_docker
	render_env
	deploy_first_release
	if [ -L "$root/current" ]; then
		wait_for_api
	fi
}

# Run, unless a test has sourced this file to call one function.
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
	main
fi
