.PHONY: build gembo gembo-admin tidy vet lint vulncheck test clean

BIN_DIR := bin

# ---- local build -------------------------------------------------------

build: gembo gembo-admin

gembo:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/gembo ./cmd/gembo

# Staff's command line, a client of the admin API alone (issue #401).
gembo-admin:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/gembo-admin ./cmd/gembo-admin

# ---- quality -----------------------------------------------------------
# The same checks as ../backend/Makefile, for this module (issue #114). CI's
# "CLI" job runs them.

tidy:
	go mod tidy

vet:
	go vet ./...

# golangci-lint's version is the one CI pins for the backend (ci.yml); the
# default config, as there.
lint:
	golangci-lint run ./...

# Fails (exit 3) when a known vulnerability is reachable from this module's
# code. The version is pinned, not @latest, and is the one ../backend/Makefile
# pins: change them together. Needs network access to the module proxy and
# vuln.go.dev.
GOVULNCHECK_VERSION := v1.10.0

vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# Needs no Redis, Postgres or network. The contract tests that run this CLI
# against the real API handlers are in ../backend (make test-cli-contract).
test:
	go test ./...

clean:
	rm -rf $(BIN_DIR)
