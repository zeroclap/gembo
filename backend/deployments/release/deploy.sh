#!/bin/sh
# Deploys the release this file is in, at <root>/releases/<version>, of the
# trading stack or of the public one (issue #393). Rolling back is running the
# previous release's copy: <root>/previous/deploy.sh. See README.md.
# GEMBO_SETTLE_SECONDS is how long the services are watched.
set -eu
dir=$(cd -P "$(dirname "$0")" && pwd)
root=$(dirname "$(dirname "$dir")")
version=$(cat "$dir/VERSION")

compose() { "$dir/compose.sh" "$@"; }
fail() {
	echo "deploy $version: $*" >&2
	exit 1
}

# What can fail without touching what is running comes first.
compose config --quiet || fail "the settings are not complete. Nothing was changed"
compose pull --quiet || fail "cannot pull the images. Nothing was changed"
services=$(compose config --services) || fail "cannot list the services. Nothing was changed"
# The public stack has no database, so nothing to migrate.
if echo "$services" | grep -qx migrate; then
	compose run --rm migrate || fail "the migration failed. No service was restarted: see README.md, A failed migration"
fi

compose up --detach --remove-orphans --wait || fail "the services did not start: see $dir/compose.sh logs"

# --wait is content with a container that is up for a moment. A service that
# cannot start exits and is started again, so look twice.
state() {
	for service in $(echo "$services" | grep -vx migrate | sort); do
		id=$(compose ps --all --quiet "$service")
		echo "$service $(docker inspect --format '{{.State.Status}} restarts={{.RestartCount}} since={{.State.StartedAt}}' "$id")"
	done
}
before=$(state)
sleep "${GEMBO_SETTLE_SECONDS:-15}"
after=$(state)
if [ "$before" != "$after" ] || echo "$after" | grep -qv ' running '; then
	echo "$after" >&2
	fail "a service does not stay up: see $dir/compose.sh logs"
fi
api=$(echo "$services" | grep -x -e api -e public-api) || fail "the release has no api"
address=$(compose port "$api" 8080) || fail "the api has no port"
curl -fsS --max-time 5 --retry 5 --retry-delay 2 --retry-all-errors "http://$address/v1/health" >/dev/null ||
	fail "the api does not answer at $address"
# The admin API, where the stack has one (issue #398).
if echo "$services" | grep -qx admin-api; then
	address=$(compose port admin-api 8082) || fail "the admin api has no port"
	curl -fsS --max-time 5 --retry 5 --retry-delay 2 --retry-all-errors "http://$address/v1/health" >/dev/null ||
		fail "the admin api does not answer at $address"
fi
# The web app, where the stack has one (issue #396): a page of it and the API,
# both through its edge, as a browser reaches them.
if echo "$services" | grep -qx web; then
	address=$(compose port edge 8088) || fail "the web app has no port"
	for path in /login /api/v1/health; do
		curl -fsS --max-time 5 --retry 5 --retry-delay 2 --retry-all-errors "http://$address$path" >/dev/null ||
			fail "the web app does not answer at http://$address$path"
	done
fi

if [ -L "$root/current" ]; then
	was=$(cd -P "$root/current" && pwd)
	[ "$was" = "$dir" ] || ln -sfn "$was" "$root/previous"
fi
ln -sfn "$dir" "$root/current"
echo "deploy $version: running"
