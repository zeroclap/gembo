#!/bin/sh
# What `make up`, `down`, `status`, `tunnel` and the rest do (issue #75), from
# your own machine with gcloud signed in. Never applies or destroys anything:
# Terraform makes the environment once, and these only start, stop and reach it.
#
# Settings, all from the environment:
#   GEMBO_PROD_PROJECT   the production project's ID. Required, and in no file.
#   GEMBO_PROD_ZONE      europe-west1-b
#   GEMBO_PROD_INSTANCE  gembo-prod
#   GEMBO_PROD_PORT      18081, where the tunnel ends on this machine
#   GEMBO_PROD_WEB_PORT  18088, where the web app's tunnel ends on this machine
set -eu

project=${GEMBO_PROD_PROJECT:-}
zone=${GEMBO_PROD_ZONE:-europe-west1-b}
instance=${GEMBO_PROD_INSTANCE:-gembo-prod}
port=${GEMBO_PROD_PORT:-18081}
api_port=8080 # the API's port on the VM (local.api_port in network.tf)
web_port=8088 # the web app's port on the VM (local.web_port in network.tf)
web_local=${GEMBO_PROD_WEB_PORT:-18088}

die() {
	echo "prod: $*" >&2
	exit 1
}
gc() { gcloud --project "$project" "$@"; }
vm_status() { gc compute instances describe "$instance" --zone "$zone" --format='value(status)'; }
# Runs a command on the VM, through IAP. The owner's: operators have no SSH.
on_vm() { gc compute ssh "$instance" --zone "$zone" --tunnel-through-iap --command "$1"; }

[ -n "$project" ] || die "set GEMBO_PROD_PROJECT to the production project's ID"
# A tunnel on 8080 would sit where a local API runs, and a command meant for
# one would reach the other.
[ "$port" != 8080 ] || die "the tunnel ends on a port other than 8080, so that production is never at the address of a local API"

# Opens the tunnel, then asks the API for its health until it answers.
wait_healthy() {
	limit=$1
	log=$(mktemp)
	gcloud --project "$project" compute start-iap-tunnel "$instance" "$api_port" \
		--local-host-port="localhost:$port" --zone "$zone" >"$log" 2>&1 &
	tunnel_pid=$!
	trap 'kill $tunnel_pid 2>/dev/null || true; rm -f "$log"' EXIT INT TERM
	deadline=$(($(date +%s) + limit))
	while :; do
		if reply=$(curl -fsS --max-time 5 "http://localhost:$port/v1/health" 2>/dev/null); then
			echo "$reply"
			return 0
		fi
		if [ "$(date +%s)" -ge "$deadline" ]; then
			echo "the API did not answer within $limit s. The tunnel said:" >&2
			tail -n 5 "$log" >&2
			echo "The VM's own account of it: make startup-log" >&2
			return 1
		fi
		sleep 5
	done
}

up() {
	started=$(date +%s)
	if [ "$(vm_status)" != RUNNING ]; then
		gc compute instances start "$instance" --zone "$zone"
	fi
	wait_healthy 900
	echo "up: ready in $(($(date +%s) - started)) s"
}

down() {
	[ "$(vm_status)" = RUNNING ] || die "the VM is not running"
	cat <<TEXT
Production must hold no position when the VM stops (decision 5 of #158), and
no deal may be waiting to enter. Open the tunnel in another terminal (make
tunnel), sign in, and run both ("gembo flatten" cancels and closes them):

  gembo -api http://localhost:$port positions list -status pending,opening,open,partially_open,closing
  gembo -api http://localhost:$port deals list -state proposed,armed

TEXT
	printf "Do both show nothing? Type yes to take a backup and stop the VM: "
	read -r answer
	[ "$answer" = yes ] || die "not stopping"

	out=$(mktemp)
	trap 'rm -f "$out"' EXIT
	if ! on_vm 'sudo /opt/gembo/current/compose.sh run --rm -T backup once' >"$out" 2>&1; then
		cat "$out"
		die "the backup failed. The VM stays up"
	fi
	cat "$out"
	grep -q 'backup: uploaded' "$out" || die "the backup did not say uploaded. The VM stays up"
	gc compute instances stop "$instance" --zone "$zone"
	echo "down: stopped. The database and the disk stay; the address stays reserved."
}

status() {
	state=$(vm_status)
	echo "$instance: $state"
	if [ "$state" = RUNNING ]; then
		on_vm 'echo "release: $(basename "$(readlink -f /opt/gembo/current)")"; sudo /opt/gembo/current/compose.sh ps' ||
			echo "cannot ask the VM (IAP, or no release yet): make startup-log" >&2
	fi
}

tunnel() {
	cat >&2 <<TEXT
The production API is at http://localhost:$port while this runs.
  gembo api add prod http://localhost:$port
  gembo -api prod health
TEXT
	exec gcloud --project "$project" compute start-iap-tunnel "$instance" "$api_port" \
		--local-host-port="localhost:$port" --zone "$zone"
}

# The web app (issue #396), at a loopback address of this machine. The API takes
# a browser session from that address alone (GEMBO_WEB_ORIGINS of the release,
# which defaults to port 18088).
web_tunnel() {
	[ "$web_local" != 3000 ] ||
		die "the tunnel ends on a port other than 3000, so that production is never at the address of a local web app"
	echo "The production web app is at http://127.0.0.1:$web_local while this runs." >&2
	[ "$web_local" = 18088 ] ||
		echo "The API must know it: GEMBO_WEB_ORIGINS=http://127.0.0.1:$web_local in the VM's env file, then deploy." >&2
	exec gcloud --project "$project" compute start-iap-tunnel "$instance" "$web_port" \
		--local-host-port="127.0.0.1:$web_local" --zone "$zone"
}

# Runs startup.sh again, which is what to do after adding the value of a secret.
# The runner ends by sending its own output to Cloud Logging, which the VM's
# account may not write (it holds no logging role), and it exits non-zero when
# that fails, after the script has succeeded. So the verdict is the line the
# runner prints for the script itself, not its exit status.
reconfigure() {
	out=$(mktemp)
	trap 'rm -f "$out"' EXIT
	on_vm 'sudo google_metadata_script_runner startup' >"$out" 2>&1 || true
	cat "$out"
	grep -Eq 'startup-script exit status 0([^0-9]|$)' "$out" ||
		die "the startup script did not finish with exit status 0 (or the VM could not be reached). make startup-log"
	echo "reconfigure: the startup script finished with exit status 0"
}

startup_log() {
	gc compute instances get-serial-port-output "$instance" --zone "$zone" 2>/dev/null |
		grep 'gembo-startup' | tail -n 40
}

# What the internet can reach: nothing. A scan from outside is an acceptance
# point of #75.
scan() {
	region=${zone%-*}
	address=$(gc compute addresses describe "$instance-egress" --region "$region" --format='value(address)')
	echo "scanning $address, ports 1 to 10000"
	if command -v nmap >/dev/null 2>&1; then
		nmap -Pn -T4 --max-retries 1 -p 1-10000 "$address"
	else
		docker run --rm instrumentisto/nmap -Pn -T4 --max-retries 1 -p 1-10000 "$address"
	fi
}

case ${1:-} in
up | down | status | tunnel | reconfigure | scan) "$1" ;;
web-tunnel) web_tunnel ;;
startup-log) startup_log ;;
*) die "usage: $0 up | down | status | tunnel | web-tunnel | reconfigure | startup-log | scan" ;;
esac
