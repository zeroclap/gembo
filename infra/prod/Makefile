# Start, stop and reach production (issue #75). Run from infra/prod on your own
# machine, with gcloud signed in and GEMBO_PROD_PROJECT set to the project's ID.
# These are not `gembo` commands (decision 6 in #158), and none of them applies
# or destroys anything. scripts/prod.sh has what each does.

.PHONY: up down status tunnel web-tunnel reconfigure startup-log scan test test-startup

# The owner's: start the VM and wait until the API answers; check, back up and
# stop it; see it; run its startup script again; read its log; scan it.
up down status reconfigure startup-log scan:
	@./scripts/prod.sh $@

# Any operator's: open the tunnel to the API, on a local port other than 8080.
tunnel:
	@./scripts/prod.sh tunnel

# Any operator's: open the tunnel to the web app, at 127.0.0.1:18088.
web-tunnel:
	@./scripts/prod.sh web-tunnel

# Offline: the provider is mocked, and prod.sh is run against stand-ins.
test:
	terraform init -backend=false
	terraform test
	./scripts/test-prod.sh

# Needs Docker and a network: the startup script, in a Debian 12 container.
test-startup:
	./scripts/test-startup.sh
