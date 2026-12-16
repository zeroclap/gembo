# Gembo

Operator tool for cross-exchange crypto perpetual-futures arbitrage (funding-rate and price-spread). Ingests market data from exchanges via CCXT, normalizes it, stores it in Redis, and serves it over REST/WebSocket.

> [!WARNING]
> **Not production-ready.** Baseline (2026-11-04, [#1](https://github.com/zeroclap/gembo/issues/1)): arbitrage output is not yet trustworthy, there is no CI, and `position-manager` can place **real market orders** without dry-run, kill switch, or notional caps. Do not run it with real exchange credentials. Since #66 every order passes the [order guard](#order-guard), which is off by default; its proposed caps are not yet confirmed.

**➡️ Direction and current priorities: [ROADMAP.md](ROADMAP.md)** (now: trading on test accounts and production on demand, #64). Work is tracked in [GitHub issues](https://github.com/zeroclap/gembo/issues) and [milestones](https://github.com/zeroclap/gembo/milestones).

## Monorepo structure

```
gembo/
├── backend/            Go services
│   ├── cmd/            Entrypoints (one main.go each, see below)
│   ├── internal/       Domain, exchange adapters, services, store, API
│   ├── configs/        config.yaml (no secrets)
│   ├── deployments/    Dockerfile & docker-compose
│   ├── docs/           PRD (v0.1, superseded as direction by ROADMAP.md)
│   └── Makefile
├── cli/                The gembo operator CLI, a Go module of its own: a client of the API
│   ├── cmd/gembo/      Entrypoint and README
│   ├── internal/       The commands (gembocli)
│   └── Makefile
└── frontend/           Next.js dashboard (frozen: CLI-first, see ROADMAP.md)
```

## Binaries (`backend/cmd/`)

| Binary | Purpose | Credentials |
|---|---|---|
| `market-data-collector` | Public markets, tickers, funding rates → Redis | none |
| `arbitrage-worker` | Computes spread and funding opportunities from Redis | none |
| `api` | REST + WebSocket API (JWT auth; Postgres optional for read-only data) | API secret |
| `exchange-probe` | Live check of public exchange endpoints and order book depth | none |
| `e2e-public` | Starts Redis + collector + API and verifies the served public market data (live or replay) | none |
| `account-data-collector` | Positions, balances, funding payments | exchange keys (from DB) |
| `position-manager` | **Places real orders** | exchange keys (from DB) |
| `create-user` | Creates an API user in Postgres | DB |
| `ccxt-raw-positions` | Prints raw authenticated positions | exchange keys |

The operator CLI, `gembo`, is not in this list: it is a client of the API (positions, order guard halt/resume, flatten, P&L; it signs in with an API login) and lives in a module of its own, `cli/`. Build it with `make build` there; see [`cli/cmd/gembo/README.md`](cli/cmd/gembo/README.md).

Exchanges configured in `backend/configs/config.yaml`: Bybit, OKX, Binance, Gate, HTX, Aster. A KuCoin adapter exists but is not registered.

## Getting started

Prerequisites: Go 1.26+, Redis 7+, Docker (optional).

```bash
cd backend
cp .env.example .env
export GEMBO_ENV=dev                             # local development only; unset means prod
export AUTH_JWT_SECRET=$(openssl rand -hex 32)   # optional in dev; without it logins end when the api stops
make build                         # market-data-collector, account-data-collector, api, arbitrage-worker, position-manager
make run-market-data-collector     # public data only, no credentials
make run-arbitrage-worker
make run-api
go run ./cmd/exchange-probe -exchanges bybit -symbols BTC/USDT:USDT -ws   # with -symbols, the funding check fails unless every symbol has a funding row
go run ./cmd/exchange-probe -depth -symbols BTC/USDT:USDT  # order book depth, impact and latency; see backend/cmd/exchange-probe/README.md
make e2e-public EXCHANGE=bybit     # is Bybit's market data correct and fresh right now? (needs redis-server)
```

Bybit and Binance block US IP addresses.

### Environment

`GEMBO_ENV` is `dev`, `ci` or `prod`. Unset means `prod`. Outside `dev`, a binary refuses to start, naming the setting, when:

| Binary | Refuses when |
|---|---|
| `api` | `AUTH_JWT_SECRET` is unset, under 32 bytes, or the default this repository once shipped |
| `api`, `account-data-collector`, `position-manager` | `CREDENTIALS_ENCRYPTION_KEY_BASE64` is unset or unusable, `DATABASE_URL` has the development password, or a stored exchange credential is not encrypted |
| all five service binaries | `GEMBO_ENV` is any other value |

`AUTH_JWT_SECRET` has no default. In `dev`, an `api` without it signs logins with a random secret of its own.

The `docker-compose` stack is for local development and sets `GEMBO_ENV=dev` itself. The operator tools (`create-user` and the others above) do not check it.

## Order guard

`position-manager` is the one process that sends orders and margin calls, and each passes the [order guard](backend/internal/pkg/orderguard/doc.go) first. As committed, it sends nothing.

| Setting | Where | Default |
|---|---|---|
| Mode: `off`, `dry_run` (record what would be sent) or `live` | `ORDER_GUARD_MODE`, or `order_guard.mode` in `config.yaml` | `off` |
| Automatic paths | `ORDER_GUARD_AUTO_CLOSE`, `ORDER_GUARD_REBALANCE`, `ORDER_GUARD_SPREAD_MONITOR`, `ORDER_GUARD_RECONCILE`, `ORDER_GUARD_ARMED_ENTRY` (`true` or `1`) | all off |
| Caps | `order_guard.caps.<GEMBO_ENV>` in `config.yaml` | a `ci` profile only |

- An open or an increase needs `live`, a cap profile with all six caps, the kill switch clear, and a quote on both venues no older than `quote_quality.max_ticker_age`.
- A reduce-only close needs `live` (and its switch, when it is an automatic one). The kill switch and the caps never hold it back.
- Switching an automatic path off also stops the closes that path sends.
- `armed_entry` is the one automatic path that opens: an armed deal ([`gembo deals arm`](cli/cmd/gembo/README.md)) enters once its conditions are met. With the switch off, or while the guard would refuse it, the deal waits and sends nothing.
- With no `prod` or `dev` profile, nothing opens there until one is added.
- The daily loss cap sets the kill switch. It stays set until someone resumes.

Size and margin changes answer `202`: `position-manager` carries them out, and the result or the refusal is then on the position.

Open, close, size and margin requests answer `503 position_manager_unavailable` when `position-manager` cannot be asked, for example while it is down or starting. A close then leaves the position as it was, and an open stores none. If Redis fails during the request, whether it arrived is unknown: the message says so, an open keeps its `pending` position, and the position needs checking before trying again.

With `TOKEN` from `POST /v1/auth/login`, show the mode, kill switch, caps and usage:

```bash
curl -s -H "Authorization: Bearer $TOKEN" localhost:8080/v1/order-guard
```

Stop everything that opens or increases exposure:

```bash
curl -s -X POST -H "Authorization: Bearer $TOKEN" localhost:8080/v1/order-guard/halt -d '{"reason":"why"}'
```

Allow it again:

```bash
curl -s -X POST -H "Authorization: Bearer $TOKEN" localhost:8080/v1/order-guard/resume
```

Any signed-in user can halt and resume: the API has no roles.

### Make targets (`backend/`)

| Target | Description |
|---|---|
| `make build` | Build the five service binaries into `bin/` |
| `make <binary>` / `make run-<binary>` | Build / build and run one of `market-data-collector`, `account-data-collector`, `api`, `arbitrage-worker`, `position-manager` |
| `make test` / `vet` / `lint` / `tidy` | Tests, `go vet`, golangci-lint, `go mod tidy` |
| `make test-cli-contract` | Build the CLI in `../cli` and run it against this backend's real API handlers, never from the test cache |
| `make e2e-public EXCHANGE=bybit [MODE=live\|replay]` | Public market-data e2e; see [`backend/cmd/e2e-public/README.md`](backend/cmd/e2e-public/README.md) |
| `make clean` | Remove build artifacts |
| `make docker-build` / `docker-up` / `docker-down` | Docker images and compose stack |

### Make targets (`cli/`)

| Target | Description |
|---|---|
| `make build` | Build `bin/gembo` |
| `make test` / `vet` / `lint` / `tidy` / `vulncheck` | Tests, `go vet`, golangci-lint, `go mod tidy`, govulncheck; no Redis, Postgres or network needed for the tests |

