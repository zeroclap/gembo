# The public host (issue #393). Run from infra/public. Nothing here applies or
# destroys anything: see README.md.

.PHONY: test

# Offline: the provider is mocked, and the startup script is run against
# stand-ins.
test:
	terraform init -backend=false
	terraform test
	./scripts/test-startup.sh
