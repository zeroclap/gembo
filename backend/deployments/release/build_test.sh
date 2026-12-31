#!/bin/sh
# Checks how build.sh pushes (issue #76), with a stand-in for docker: it signs in
# before every push and again for a retry, tries a push that fails three times,
# and stops at the image that cannot be pushed. Needs no Docker and no network.
# shellcheck disable=SC2034 # status is read by the checks, through eval
set -u
release=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/source"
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
	WORK="$work" PATH="$work/bin:$PATH" BACKEND="$work/source" GEMBO_PUSH_PAUSE=0 \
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
check "a release is built and pushed" '[ "$status" = 0 ] && [ "$(wc -l <"$work/pushed" | tr -d " ")" = 10 ]'
check "every push is preceded by a sign-in" '[ "$(count login)" = 10 ] && awk "/^docker push/ && prev != \"login\" {bad = 1} {prev = \$0} END {exit bad}" "$work/calls"'
check "the digests of all nine images of services are printed" '[ "$(grep -c "@sha256:" "$work/out")" = 9 ]'

run 2 "$login"
status=$?
check "a push that fails twice is tried again and the release goes on" '[ "$status" = 0 ] && grep -q "attempt 2 of 3" "$work/out" && [ "$(wc -l <"$work/pushed" | tr -d " ")" = 12 ]'
check "each attempt signs in again" '[ "$(count login)" = 12 ]'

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
