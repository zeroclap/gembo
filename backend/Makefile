.PHONY: bench-gate build market-data-collector account-data-collector api public-api admin-api arbitrage-worker position-manager notifier wallet-manager migrate release-test \
        run-market-data-collector run-account-data-collector run-api run-public-api run-admin-api run-arbitrage-worker run-position-manager run-notifier run-wallet-manager \
        tidy lint vet vulncheck test test-cli-contract test-integration test-e2e e2e-public e2e-public-replay-all e2e-public-opportunities e2e-public-build e2e-browser e2e-browser-build clean \
        reconnect-check private-reconnect-check e2e-private e2e-private-build test-private-integration test-private-moves \
        docker-build docker-build-e2e-public docker-build-private-smoke docker-build-e2e-private docker-build-private-flatten \
        docker-build-private-reconnect-check docker-build-private-integration \
        up down

BIN_DIR  := bin
COMPOSE  := deployments/docker-compose.yml

# e2e-public (issue #7). EXCHANGE and MODE are the operator-facing knobs;
# E2E_ARGS passes any other e2e-public flag (see `go run ./cmd/e2e-public -h`).
EXCHANGE   ?= bybit
MODE       ?= live
E2E_ARGS   ?=
E2E_BIN    := $(BIN_DIR)/e2e
COMMIT     := $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)

# ---- local build -------------------------------------------------------

build: market-data-collector account-data-collector api public-api admin-api arbitrage-worker position-manager notifier wallet-manager

market-data-collector:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/market-data-collector ./cmd/market-data-collector

account-data-collector:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/account-data-collector ./cmd/account-data-collector

api:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/api ./cmd/api

# Serves the market data to anyone, with no account (issue #393).
public-api:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/public-api ./cmd/public-api

# Halting and resuming the platform, for staff alone (issue #398).
admin-api:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/admin-api ./cmd/admin-api

arbitrage-worker:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/arbitrage-worker ./cmd/arbitrage-worker

position-manager:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/position-manager ./cmd/position-manager

notifier:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/notifier ./cmd/notifier

# The one process that moves money (issue #384).
wallet-manager:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/wallet-manager ./cmd/wallet-manager

# Applies the database migrations and exits. A release runs it before its
# services start (issue #76).
migrate:
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/migrate ./cmd/migrate

run-market-data-collector: market-data-collector
	./$(BIN_DIR)/market-data-collector

run-account-data-collector: account-data-collector
	./$(BIN_DIR)/account-data-collector

run-api: api
	./$(BIN_DIR)/api

# On a port of its own beside run-api; it uses the same Redis here.
run-public-api: public-api
	SERVER_PORT=$${SERVER_PORT:-8081} ./$(BIN_DIR)/public-api

# On 127.0.0.1:8082 beside run-api, over the same database and Redis.
run-admin-api: admin-api
	./$(BIN_DIR)/admin-api

run-arbitrage-worker: arbitrage-worker
	./$(BIN_DIR)/arbitrage-worker

run-position-manager: position-manager
	./$(BIN_DIR)/position-manager

run-notifier: notifier
	./$(BIN_DIR)/notifier

run-wallet-manager: wallet-manager
	./$(BIN_DIR)/wallet-manager

# ---- quality -----------------------------------------------------------

tidy:
	go mod tidy

vet:
	go vet ./...

# Fails (exit 3) when a known vulnerability is reachable from this module's
# code. CI runs this same target as a required check (issue #8). The version
# is pinned, not @latest, so a new release cannot change a verdict by itself;
# v1.8.0+ needs Go 1.26, which go.mod now requires. Needs network access to
# the module proxy and vuln.go.dev.
GOVULNCHECK_VERSION := v1.10.0

vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

test:
	go test ./...

# What an event of a deal adds to a position write (issue #210): fails when p50 or
# p95 of UpdatePosition with one event is more than 1 ms over plain, three rounds
# in a row. Needs GEMBO_TEST_DATABASE_URL; without it the test skips.
bench-gate:
	@test -n "$$GEMBO_TEST_DATABASE_URL" || { echo "GEMBO_TEST_DATABASE_URL is required: the gate would skip, not run" >&2; exit 1; }
	GEMBO_BENCH_GATE=1 go test -count=1 -v -run '^TestUpdatePositionWithAnEventStaysFast$$' ./internal/store/postgres/

# The CLI (../cli, a module of its own, issue #114) built and run against this
# backend's real API handlers. These tests are part of `make test`, but go test
# does not see changes outside this module, so a cached result can predate a
# change to ../cli: this target never takes one from the cache, and CI runs it.
# Every such test is named TestGemboCLI.... It fails, where the tests would only
# skip, when ../cli is not in the checkout.
test-cli-contract:
	@test -f ../cli/go.mod || { echo "../cli/go.mod is missing: the contract tests would skip, not run" >&2; exit 1; }
	go test -count=1 -run '^TestGemboCLI' ./internal/service/api/

# Live check of the ticker streams through repeated outages, under the race
# detector (see cmd/reconnect-check/README.md). Takes about 4 minutes, needs
# direct egress to the exchanges (non-US for Bybit and Binance) and cgo. Run it
# before accepting a CCXT release. exitcode=0 leaves the verdict to the command:
# it judges the race reports itself and exits non-zero on the ones that count.
RECONNECT_EXCHANGES ?= aster,binance,bitget,bybit,gate,hyperliquid,okx,whitebit
reconnect-check:
	@mkdir -p $(BIN_DIR)
	rm -f $(BIN_DIR)/reconnect-race.*
	CGO_ENABLED=1 go build -race -o $(BIN_DIR)/reconnect-check ./cmd/reconnect-check
	GORACE="halt_on_error=0 exitcode=0 log_path=$(CURDIR)/$(BIN_DIR)/reconnect-race" \
		./$(BIN_DIR)/reconnect-check -exchanges $(RECONNECT_EXCHANGES)

# The same for the position feed of each CI test account's private stream (issue
# #68, see cmd/private-reconnect-check/README.md). Needs the CI_* keys in the
# environment and direct egress, takes about 3 minutes and sends no order. Run it
# only when the owner says so. PRIVATE_RECONNECT_EXCHANGES narrows it.
PRIVATE_RECONNECT_EXCHANGES ?= bybit,binance,okx,aster,hyperliquid,whitebit
private-reconnect-check:
	@mkdir -p $(BIN_DIR)
	rm -f $(BIN_DIR)/private-reconnect-race.*
	CGO_ENABLED=1 go build -race -o $(BIN_DIR)/private-reconnect-check ./cmd/private-reconnect-check
	GORACE="halt_on_error=0 exitcode=0 log_path=$(CURDIR)/$(BIN_DIR)/private-reconnect-race" \
		./$(BIN_DIR)/private-reconnect-check -exchanges $(PRIVATE_RECONNECT_EXCHANGES)

# Calls real exchange public endpoints, REST and WebSocket, so it needs direct
# network access to them (and non-US egress for Bybit and Binance, which
# geo-block US IPs, issue #4). Never run by `make test` or plain `go test ./...`.
# It rewrites a venue's recorded fixtures only when all of that venue's tests
# pass (issues #5, #27). INTEGRATION_EXCHANGES defaults to every venue that has
# an integration_test.go; narrow it to record or check one:
#   make test-integration INTEGRATION_EXCHANGES=gate
#
# An inactive venue is left out, and refused when it is named: its tests would
# connect to it. The list is that of internal/config/inactive.go, which a test
# holds it to.
INACTIVE_EXCHANGES := htx kucoin
INTEGRATION_EXCHANGES ?= $(filter-out $(INACTIVE_EXCHANGES),$(sort $(patsubst internal/exchanges/%/integration_test.go,%,$(wildcard internal/exchanges/*/integration_test.go))))

test-integration:
	$(if $(filter $(INACTIVE_EXCHANGES),$(INTEGRATION_EXCHANGES)),$(error inactive, not tested against the venue: $(filter $(INACTIVE_EXCHANGES),$(INTEGRATION_EXCHANGES))))
	go test -tags integration -count=1 -v $(foreach e,$(INTEGRATION_EXCHANGES),./internal/exchanges/$(e)/...)

# SENDS REAL ORDERS: makes every private call on the CI test accounts, with one
# order on each (issue #73, see internal/privatelive/README.md). Needs the CI_*
# keys in the environment and the address they are bound to, so it is normally the
# private CI job that runs it. Run it only when the owner says so.
# PRIVATE_INTEGRATION_EXCHANGES narrows it. One venue at a time (-p 1).
PRIVATE_INTEGRATION_EXCHANGES ?= bybit binance okx aster hyperliquid whitebit
test-private-integration:
	go test -tags private_integration -count=1 -v -p 1 -timeout 20m -run '^TestPrivateIntegration$$' \
		$(foreach e,$(PRIVATE_INTEGRATION_EXCHANGES),./internal/exchanges/$(e)/)

# MOVES REAL MONEY (issue #384): moves a little USDT between the wallets, and
# between a master account and a sub-account, of the accounts whose transfer keys
# the MOVES_* variables hold, and back. Run it only when the owner says so. See
# internal/moveslive/README.md.
test-private-moves:
	go test -tags private_moves -count=1 -v -timeout 15m -run '^TestPrivateMoves$$' ./internal/moveslive/

# Process-level negative tests for e2e-public: doctored fixtures (stale feed,
# zero bid, missing BTC, ...) must make the replay e2e fail. Builds its own
# binaries and needs redis-server in PATH. Never run by `make test`.
test-e2e:
	go test -tags e2e -count=1 -timeout 15m -v ./internal/e2epublic/...

lint:
	golangci-lint run ./...

clean:
	rm -rf $(BIN_DIR)

# ---- e2e: public market data (issue #7) ----------------------------------
#
#   make e2e-public EXCHANGE=bybit              live: real exchange, needs non-US egress
#   make e2e-public EXCHANGE=bybit MODE=replay  replay: recorded fixtures, no network
#   make e2e-public-replay-all                  replay every venue that has a recording,
#                                               then all of them together (opportunities)
#   make e2e-public-opportunities               the opportunities of several venues at once
#                                               (issue #238); a replay unless MODE=live
#
# Both need redis-server in PATH and use no exchange or account credentials.
# The replay collector is built with the e2ereplay tag into its own file, so
# nothing under bin/ or in any Docker image can serve recorded data by mistake.

e2e-public-build:
	@mkdir -p $(E2E_BIN)
	go build -trimpath -ldflags="-s -w" -o $(E2E_BIN)/api ./cmd/api
	go build -trimpath -ldflags="-s -w" -o $(E2E_BIN)/market-data-collector ./cmd/market-data-collector
	go build -trimpath -ldflags="-s -w" -o $(E2E_BIN)/arbitrage-worker ./cmd/arbitrage-worker
	go build -trimpath -tags e2ereplay -ldflags="-s -w" -o $(E2E_BIN)/market-data-collector-replay ./cmd/market-data-collector
	go build -trimpath -ldflags="-s -w -X main.commit=$(COMMIT)" -o $(BIN_DIR)/e2e-public ./cmd/e2e-public

e2e-public: e2e-public-build
	./$(BIN_DIR)/e2e-public -exchange $(EXCHANGE) -mode $(MODE) -bin-dir $(E2E_BIN) $(E2E_ARGS)

# Replays every venue that has a recording under
# internal/exchanges/<venue>/testdata/fixtures, so a venue joins the replay gate
# (ci.yml) when its recording is committed, with no edit here. A venue with
# integration tests and no recording must be listed as pending in
# internal/e2epublic/recordings_test.go.
comma := ,
space := $(empty) $(empty)
E2E_REPLAY_EXCHANGES ?= $(filter-out $(INACTIVE_EXCHANGES),$(sort $(patsubst internal/exchanges/%/testdata/fixtures/markets.json,%,$(wildcard internal/exchanges/*/testdata/fixtures/markets.json))))
e2e-public-replay-all: e2e-public-build
	@set -e; for ex in $(E2E_REPLAY_EXCHANGES); do \
		echo "=== e2e-public replay: $$ex"; \
		./$(BIN_DIR)/e2e-public -exchange $$ex -mode replay -bin-dir $(E2E_BIN) $(E2E_ARGS); \
	done
	@$(if $(word 2,$(E2E_REPLAY_EXCHANGES)),echo "=== e2e-public replay: opportunities of $(E2E_REPLAY_EXCHANGES)" && ./$(BIN_DIR)/e2e-public -opportunities -exchanges "$(subst $(space),$(comma),$(E2E_REPLAY_EXCHANGES))" -mode replay -bin-dir $(E2E_BIN) $(E2E_ARGS),echo "=== e2e-public replay: opportunities skipped, they pair two exchanges at least")

# The opportunities arbitrage-worker builds from several venues at once (issue
# #238). It is a replay unless MODE=live is given (MODE otherwise defaults to
# live, for a venue's run). EXCHANGES names the venues (comma-separated); in
# replay it defaults to every venue with a recording, in live it is required and
# the run needs non-US egress like a venue's.
OPPORTUNITIES_MODE = $(if $(filter-out file default,$(origin MODE)),$(MODE),replay)
e2e-public-opportunities: e2e-public-build
	./$(BIN_DIR)/e2e-public -opportunities -mode $(OPPORTUNITIES_MODE) $(if $(EXCHANGES),-exchanges "$(EXCHANGES)") -bin-dir $(E2E_BIN) $(E2E_ARGS)

# ---- e2e: the API the browser tests run against (issue #273) -----------------
#
#   make e2e-browser SESSION_FILE=/tmp/gembo-session.json
#
# Replays every venue that has a recording behind the real collector, worker and
# API handlers, with one user to sign in as, and serves until interrupted. The
# frontend's Playwright tests start it themselves (frontend/playwright.config.ts);
# this target is for running the app against the same data by hand. It needs
# redis-server in PATH, sends no order and holds no exchange credential. Its
# README is cmd/e2e-browser/README.md.
E2E_BROWSER_ARGS ?=

# Only what the harness starts: the replay collector (its own file, see the note
# above e2e-public-build), the worker, and the harness, which serves the API.
e2e-browser-build:
	@mkdir -p $(E2E_BIN)
	go build -trimpath -ldflags="-s -w" -o $(E2E_BIN)/arbitrage-worker ./cmd/arbitrage-worker
	go build -trimpath -tags e2ereplay -ldflags="-s -w" -o $(E2E_BIN)/market-data-collector-replay ./cmd/market-data-collector
	go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/e2e-browser ./cmd/e2e-browser

e2e-browser: e2e-browser-build
	@test -n "$(SESSION_FILE)" || { echo "SESSION_FILE is required: where the sign-in of the run is written" >&2; exit 1; }
	./$(BIN_DIR)/e2e-browser -bin-dir $(E2E_BIN) -session-file $(SESSION_FILE) $(E2E_BROWSER_ARGS)

# ---- e2e: private, real orders on the CI test accounts (issue #74) ------
#
#   make e2e-private                              every suite, every pair
#   make e2e-private E2E_PRIVATE_ARGS="-suites open_close -pairs one"
#
# It sends real orders. It needs the keys of the test accounts in the environment
# (CI_<VENUE>_API_KEY, _SECRET and, for OKX, _PASSPHRASE: the ones private-smoke
# reads), redis-server and Postgres (initdb and postgres in PATH, or -postgres-url).
# Nothing here runs it for you: see cmd/e2e-private/README.md first.
E2E_PRIVATE_ARGS ?=
E2E_PRIVATE_BIN  := $(BIN_DIR)/e2e-private-bin

e2e-private-build:
	@mkdir -p $(E2E_PRIVATE_BIN)
	@for svc in api admin-api market-data-collector account-data-collector arbitrage-worker position-manager; do \
		go build -trimpath -ldflags="-s -w" -o $(E2E_PRIVATE_BIN)/$$svc ./cmd/$$svc || exit 1; \
	done
	@for cli in gembo gembo-admin; do \
		go build -C ../cli -trimpath -ldflags="-s -w" -o $(abspath $(E2E_PRIVATE_BIN))/$$cli ./cmd/$$cli || exit 1; \
	done
	go build -trimpath -ldflags="-s -w -X main.commit=$(COMMIT)" -o $(BIN_DIR)/e2e-private ./cmd/e2e-private

e2e-private: e2e-private-build
	./$(BIN_DIR)/e2e-private -bin-dir $(E2E_PRIVATE_BIN) $(E2E_PRIVATE_ARGS)

# ---- docker (production/CI) --------------------------------------------

docker-build:
	docker build -f deployments/Dockerfile --target market-data-collector  -t gembo-market-data-collector:latest .
	docker build -f deployments/Dockerfile --target account-data-collector -t gembo-account-data-collector:latest .
	docker build -f deployments/Dockerfile --target api                    -t gembo-api:latest .
	docker build -f deployments/Dockerfile --target public-api             -t gembo-public-api:latest .
	docker build -f deployments/Dockerfile --target admin-api              -t gembo-admin-api:latest .
	docker build -f deployments/Dockerfile --target arbitrage-worker       -t gembo-arbitrage-worker:latest .
	docker build -f deployments/Dockerfile --target position-manager       -t gembo-position-manager:latest .
	docker build -f deployments/Dockerfile --target notifier               -t gembo-notifier:latest .
	docker build -f deployments/Dockerfile --target wallet-manager         -t gembo-wallet-manager:latest .

# Used only by the live e2e job on the non-US egress runner (issue #7,
# .github/workflows/e2e-live.yml). Not part of docker-build/docker-up.
docker-build-e2e-public:
	docker build --platform=linux/amd64 -f deployments/Dockerfile --target e2e-public --build-arg COMMIT=$(COMMIT) -t gembo-e2e-public:latest .

# The read-only check of the CI test accounts (issue #72, see
# cmd/private-smoke/README.md). Not part of docker-build/docker-up.
docker-build-private-smoke:
	docker build --platform=linux/amd64 -f deployments/Dockerfile --target private-smoke -t gembo-private-smoke:latest .

# The private e2e (issue #74, see cmd/e2e-private/README.md) and the command that
# closes what the CI test accounts hold. Not part of docker-build/docker-up.
docker-build-e2e-private:
	docker build --platform=linux/amd64 -f deployments/Dockerfile --target e2e-private --build-context cli=../cli --build-arg COMMIT=$(COMMIT) -t gembo-e2e-private:latest .

docker-build-private-flatten:
	docker build --platform=linux/amd64 -f deployments/Dockerfile --target private-flatten -t gembo-private-flatten:latest .

# `make test-private-integration` as an image, for the private CI job (issue #73).
docker-build-private-integration:
	docker build --platform=linux/amd64 -f deployments/Dockerfile --target private-integration -t gembo-private-integration:latest .

# `make private-reconnect-check` as an image, so that the private CI job, whose
# address the test accounts' keys are bound to, can run it (issue #68). The race
# detector is compiled in, which takes several minutes, and on a machine that is
# not amd64 much longer, since the compiler then runs under emulation.
docker-build-private-reconnect-check:
	docker build --platform=linux/amd64 -f deployments/Dockerfile --target private-reconnect-check -t gembo-private-reconnect-check:latest .

# ---- releases (issue #76) ------------------------------------------------

# Builds releases and runs them on this machine as the production VM does:
# deploy, roll back, a failed migration, backup and restore. Needs Docker; see
# deployments/release/README.md.
release-test:
	./deployments/release/test.sh

# ---- dev: full stack (infra + services) --------------------------------

docker-up:
	docker compose -f $(COMPOSE) up -d --wait

docker-down:
	docker compose -f $(COMPOSE) down
