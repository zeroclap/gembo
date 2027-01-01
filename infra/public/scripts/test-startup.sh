#!/bin/bash
# Checks the public VM's startup script offline: the env file it writes and the
# release it unpacks, with stand-ins for the metadata server and docker. It
# needs bash and nothing else: no Docker, network or cloud.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failures=0

check() {
	if eval "$2"; then
		echo "ok   $1"
	else
		echo "FAIL $1"
		sed 's/^/     /' "$work/out"
		failures=$((failures + 1))
	fi
}

# run FUNCTION: calls it with the attributes in the attr_* variables.
run() {
	: >"$work/docker"
	(
		export GEMBO_ENV_FILE="$work/etc/gembo.env" GEMBO_ROOT="$work/opt"
		# shellcheck source=/dev/null
		. "$here/startup.sh"
		attr() {
			local name=attr_${1//-/_}
			echo "${!name:-}"
		}
		docker() {
			echo "$*" >>"$work/docker"
			mkdir -p "$work/opt/releases/v1"
			printf '#!/bin/sh\necho deployed\n' >"$work/opt/releases/v1/deploy.sh"
			chmod +x "$work/opt/releases/v1/deploy.sh"
		}
		"$1"
	) >"$work/out" 2>&1
}

export attr_gembo_domain=data.example.com attr_gembo_exchanges="" attr_gembo_initial_release=v1
run render_env
status=$?
env_file=$work/etc/gembo.env
check "the env file names the domain" '[ "$status" = 0 ] && grep -qx PUBLIC_DOMAIN=data.example.com "$env_file"'
check "with no venue named, every configured one is read" '! grep -q EXCHANGES "$env_file"'

echo "PUBLIC_API_BURST=90" >>"$env_file"
attr_gembo_exchanges=bybit,okx run render_env
check "a line the owner added is kept" 'grep -qx PUBLIC_API_BURST=90 "$env_file"'
check "the venues are written once" '[ "$(grep -c . <(grep "^EXCHANGES=bybit,okx$" "$env_file"))" = 1 ] && [ "$(grep -c "^PUBLIC_DOMAIN=" "$env_file")" = 1 ]'

attr_gembo_domain='a.example.com; true' run render_env
status=$?
check "a domain that is not one is refused" '[ "$status" != 0 ] && grep -qx PUBLIC_DOMAIN=data.example.com "$env_file"'

run deploy_first_release
status=$?
check "the public release is the one unpacked and deployed" '[ "$status" = 0 ] && grep -q "ghcr.io/zeroclap/gembo-public-release:v1" "$work/docker" && grep -q deployed "$work/out"'

attr_gembo_initial_release='v1; true' run deploy_first_release
status=$?
check "a release name that is not one is refused" '[ "$status" != 0 ] && [ ! -s "$work/docker" ]'

attr_gembo_initial_release="" run deploy_first_release
status=$?
check "with none named, nothing is unpacked" '[ "$status" = 0 ] && [ ! -s "$work/docker" ]'

if [ "$failures" != 0 ]; then
	echo "$failures failed"
	exit 1
fi
echo "all passed"
