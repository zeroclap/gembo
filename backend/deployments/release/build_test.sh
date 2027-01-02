#!/bin/sh
# Checks how build.sh pushes (issue #76), with a stand-in for docker: it signs in
# before every push and again for a retry, tries a push that fails three times,
# and stops at the image that cannot be pushed. And what goes into each release:
# the public one names its own images alone (issue #393), and the web app is the
# trading one's, built with the Node of frontend/.nvmrc (issue #396). Needs no
# Docker and no network.
# shellcheck disable=SC2034 # status is read by the checks, through eval
set -u
release=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/source" "$work/frontend"
failures=0

# A docker that records each call. The first $work/fail pushes fail the way ghcr's
# did, and "always" makes every one fail. `pull` finds no release, so that a
# version can be built; `image inspect` gives the digest of what was pushed.
cat >"$work/bin/docker" <<'STUB'
#!/bin/sh
echo "docker $1" >>"$WORK/calls"
case "$1" in
pull) exit 1 ;;
push)
	echo "$*" >>"$WORK/pushed"
	left=$(cat "$WORK/fail")
	if [ "$left" = always ]; then
		echo "error from registry: denied" >&2
		exit 1
	fi
	if [ "$left" -gt 0 ]; then
		echo $((left - 1)) >"$WORK/fail"
		echo "error from registry: denied" >&2
		exit 1
	fi
	;;
image)
	echo "${5%:*}@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	;;
build)
	# Keeps what a release image is built from, under its name.
	case "$*" in
	*/release/Dockerfile*)
		for arg; do dir=$arg; done
		tag=$(echo "$*" | sed 's|.*--tag example.test/gembo-\([a-z-]*\):v1 .*|\1|')
		rm -rf "$WORK/context-$tag"
		cp -R "$dir" "$WORK/context-$tag"
		;;
	esac
	;;
esac
exit 0
STUB
chmod +x "$work/bin/docker"

# run FAILS [LOGIN...]: build a release; LOGIN is the sign-in command, if any.
run() {
	echo "$1" >"$work/fail"
	shift
	: >"$work/calls"
	: >"$work/pushed"
	WORK="$work" PATH="$work/bin:$PATH" BACKEND="$work/source" FRONTEND="$work/frontend" GEMBO_PUSH_PAUSE=0 \
		GEMBO_REGISTRY_LOGIN="${1:-}" "$release/build.sh" v1 example.test/gembo >"$work/out" 2>&1
}
check() {
	if eval "$2"; then
		echo "ok   $1"
	else
		echo "FAIL $1"
		sed 's/^/     /' "$work/out"
		failures=$((failures + 1))
	fi
}
count() { grep -c "$1" "$work/calls"; }

login='echo login >>"$WORK/calls"'

run 0 "$login"
status=$?
check "a release is built and pushed" '[ "$status" = 0 ] && [ "$(wc -l <"$work/pushed" | tr -d " ")" = 14 ]'
check "every push is preceded by a sign-in" '[ "$(count login)" = 14 ] && awk "/^docker push/ && prev != \"login\" {bad = 1} {prev = \$0} END {exit bad}" "$work/calls"'
check "the digests of all eleven images of services and of the web app are printed" '[ "$(grep -c "@sha256:" "$work/out")" = 12 ]'
check "the trading release is pushed last" 'tail -1 "$work/pushed" | grep -q "gembo-release:v1"'

# Every image a release's compose file names is in its images.env, and nothing
# else is.
named() { grep -o "GEMBO_IMAGE_[A-Z_]*" "$work/context-$1/compose.yml" | sort -u; }
listed() { sed "s/=.*//" "$work/context-$1/images.env" | sort; }
for name in release public-release; do
	check "$name names the images of its compose file and no other" '[ -n "$(listed $name)" ] && [ "$(named $name)" = "$(listed $name)" ]'
	check "$name carries its scripts" '[ -x "$work/context-$name/deploy.sh" ] && [ -x "$work/context-$name/compose.sh" ] && [ -x "$work/context-$name/install.sh" ] && [ "$(cat "$work/context-$name/VERSION")" = v1 ]'
done
check "the public release has three images and its Caddyfile" '[ "$(listed public-release | wc -l | tr -d " ")" = 3 ] && [ -f "$work/context-public-release/Caddyfile" ]'
check "the trading release does not run public-api" '! grep -q public-api "$work/context-release/compose.yml" "$work/context-release/images.env"'
check "the trading release has the web app and the edge in front of it" 'grep -q "^GEMBO_IMAGE_WEB=" "$work/context-release/images.env" && [ -f "$work/context-release/Caddyfile" ] && ! grep -q "GEMBO_IMAGE_WEB" "$work/context-public-release/images.env"'
frontend=$release/../../../frontend
node=$(cat "$frontend/.nvmrc")
check "both stages of the web image have the Node of .nvmrc" '[ "$(grep -c "^FROM node:$node-alpine@sha256:" "$frontend/Dockerfile")" = 2 ]'

run 2 "$login"
status=$?
check "a push that fails twice is tried again and the release goes on" '[ "$status" = 0 ] && grep -q "attempt 2 of 3" "$work/out" && [ "$(wc -l <"$work/pushed" | tr -d " ")" = 16 ]'
check "each attempt signs in again" '[ "$(count login)" = 16 ]'

run always "$login"
status=$?
check "a push that never works fails the build" '[ "$status" != 0 ]'
check "it says which image" 'grep -q "cannot push example.test/gembo-migrate:v1" "$work/out"'
check "it tried three times and went no further" '[ "$(wc -l <"$work/pushed" | tr -d " ")" = 3 ] && ! grep -q "market-data-collector" "$work/pushed"'

run 0
status=$?
check "with no sign-in command, nothing signs in" '[ "$status" = 0 ] && [ "$(count login)" = 0 ]'

if [ "$failures" != 0 ]; then
	echo "$failures failed"
	exit 1
fi
echo "all passed"
