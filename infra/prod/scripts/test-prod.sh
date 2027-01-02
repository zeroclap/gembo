#!/bin/sh
# Checks what prod.sh does around a stop and a start (issue #75), with stand-ins
# for gcloud and curl: it asks for confirmation, takes a backup, and stops the
# VM only when the backup says uploaded. Needs no cloud and no Docker.
set -u
dir=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
failures=0

# A gcloud that records each call and answers from files in $work:
#   status   what `instances describe` says
#   ssh      the exit status of `compute ssh`, and ssh.out what it prints
cat >"$work/bin/gcloud" <<'STUB'
#!/bin/sh
echo "$*" >>"$WORK/calls"
case "$*" in
*start-iap-tunnel*) exec sleep 30 ;;
*"instances describe"*) cat "$WORK/status" ;;
*"compute ssh"*) cat "$WORK/ssh.out"; exit "$(cat "$WORK/ssh.status")" ;;
*) : ;;
esac
STUB
cat >"$work/bin/curl" <<'STUB'
#!/bin/sh
echo '{"data":{"status":"ok","environment":"prod"}}'
STUB
chmod +x "$work/bin/gcloud" "$work/bin/curl"

run() { # ANSWER ARGS...
	answer=$1
	shift
	: >"$work/calls"
	printf '%s\n' "$answer" |
		WORK="$work" PATH="$work/bin:$PATH" GEMBO_PROD_PROJECT=test-project "$dir/prod.sh" "$@" >"$work/out" 2>&1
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
stopped() { grep -q 'instances stop' "$work/calls"; }

echo RUNNING >"$work/status"
echo 0 >"$work/ssh.status"
echo 'backup: uploaded gs://b/gembo-1.dump (1234 bytes)' >"$work/ssh.out"

run yes down
check "down stops the VM after a backup that says uploaded" 'stopped && grep -q "sudo /opt/gembo/current/compose.sh run --rm -T backup once" "$work/calls"'
check "down asks about open positions and waiting deals" 'grep -q "positions list -status" "$work/out" && grep -q "deals list -state proposed,armed" "$work/out"'

run no down
check "down stops nothing when the positions check is not confirmed" '! stopped && ! grep -q "compute ssh" "$work/calls"'

run '' down
check "down stops nothing on an empty answer" '! stopped'

echo 1 >"$work/ssh.status"
run yes down
check "down leaves the VM up when the backup fails" '! stopped && grep -q "VM stays up" "$work/out"'

echo 0 >"$work/ssh.status"
echo 'backup: pg_dump failed' >"$work/ssh.out"
run yes down
check "down leaves the VM up when the backup does not say uploaded" '! stopped && grep -q "VM stays up" "$work/out"'

echo 'backup: uploaded gs://b/gembo-2.dump (1 bytes)' >"$work/ssh.out"
echo TERMINATED >"$work/status"
run yes down
check "down says so when the VM is not running" '! stopped && grep -q "not running" "$work/out"'

run '' up
check "up starts a stopped VM and says how long it took" 'grep -q "instances start" "$work/calls" && grep -q "up: ready in" "$work/out"'

echo RUNNING >"$work/status"
run '' up
check "up does not start a VM that runs" '! grep -q "instances start" "$work/calls" && grep -q "up: ready in" "$work/out"'
check "up ends the tunnel on a port other than 8080" 'grep -q "local-host-port=localhost:18081" "$work/calls"'

run '' status
check "status shows the state and asks the VM" 'grep -q "gembo-prod: RUNNING" "$work/out" && grep -q "compute ssh" "$work/calls"'

# The runner exits non-zero when it cannot send its output to Cloud Logging,
# which happened on the first run on the real VM, after the script had passed.
echo 1 >"$work/ssh.status"
printf '%s\n' 'startup-script: gembo-startup: the API answers at 10.10.0.2:8080' \
	'startup-script exit status 0' \
	'Cannot connect to cloud logging, skipping flush: rpc error: code = PermissionDenied' >"$work/ssh.out"
run '' reconfigure
check "reconfigure passes when the script says exit status 0, whatever the runner exits" 'grep -q "finished with exit status 0" "$work/out"'

echo 0 >"$work/ssh.status"
printf '%s\n' 'startup-script: gembo-startup: secret gembo-database-url has no value' 'startup-script exit status 1' >"$work/ssh.out"
run '' reconfigure
check "reconfigure fails when the script says exit status 1, whatever the runner exits" '! grep -q "finished with exit status 0" "$work/out" && grep -q "did not finish" "$work/out"'

printf '%s\n' 'startup-script exit status 10' >"$work/ssh.out"
run '' reconfigure
check "reconfigure does not take exit status 10 for 0" 'grep -q "did not finish" "$work/out"'

echo 255 >"$work/ssh.status"
: >"$work/ssh.out"
run '' reconfigure
check "reconfigure fails when the VM could not be reached" 'grep -q "did not finish" "$work/out"'
echo 0 >"$work/ssh.status"

GEMBO_PROD_PORT=8080 run '' tunnel
check "the tunnel refuses port 8080" 'grep -q "other than 8080" "$work/out" && ! grep -q start-iap-tunnel "$work/calls"'

run '' web-tunnel
check "the web tunnel goes to the web app's port and ends on a loopback address" 'grep -q "start-iap-tunnel gembo-prod 8088" "$work/calls" && grep -q "local-host-port=127.0.0.1:18088" "$work/calls"'

GEMBO_PROD_WEB_PORT=3000 run '' web-tunnel
check "the web tunnel refuses port 3000" 'grep -q "other than 3000" "$work/out" && ! grep -q start-iap-tunnel "$work/calls"'

: >"$work/calls"
printf '' | WORK="$work" PATH="$work/bin:$PATH" GEMBO_PROD_PROJECT='' "$dir/prod.sh" status >"$work/out" 2>&1
check "nothing runs without the project's ID" 'grep -q "GEMBO_PROD_PROJECT" "$work/out" && [ ! -s "$work/calls" ]'

if [ "$failures" != 0 ]; then
	echo "$failures failed"
	exit 1
fi
echo "all passed"
