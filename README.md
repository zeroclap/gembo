# Gembo

Operator tool for cross-exchange crypto perpetual-futures arbitrage (funding-rate and price-spread). Ingests market data from exchanges via CCXT, normalizes it, stores it in Redis, and serves it over REST/WebSocket. Finds opportunities, opens, holds and closes two-legged positions on Bybit, Binance, OKX and Aster through an order guard, and reports each position's net P&L checked against the venues' own records. The operator works with the `gembo` command line.

> [!WARNING]
> **Pre-production.** Public market data and opportunities are verified for Bybit, Binance, OKX and Gate ([#9](https://github.com/zeroclap/gembo/issues/9)). Trading on Bybit, Binance and OKX has run only on dedicated CI test accounts ([#64](https://github.com/zeroclap/gembo/issues/64)); there is no production environment and no live position yet ([#158](https://github.com/zeroclap/gembo/issues/158)). Aster's trading side is built and has sent no real order yet ([#243](https://github.com/zeroclap/gembo/issues/243)), and neither has Hyperliquid's ([#246](https://github.com/zeroclap/gembo/issues/246)). `position-manager` sends **real market orders** when the [order guard](#order-guard) mode is `live`. As committed the mode is `off`, the only cap profile is the one for CI, and outside `GEMBO_ENV=dev` a binary refuses to start without its secrets. Two P&L questions about funding are open ([#158](https://github.com/zeroclap/gembo/issues/158)). Do not run it with real exchange credentials unless you mean to trade.

**➡️ Current priorities: production setup, on demand ([#158](https://github.com/zeroclap/gembo/issues/158)).** Work is tracked in [GitHub issues](https://github.com/zeroclap/gembo/issues) and [milestones](https://github.com/zeroclap/gembo/milestones).

## Monorepo structure

```
gembo/
├── backend/            Go services
│   ├── cmd/            Entrypoints (one main.go each, see below)
│   ├── internal/       Domain, exchange adapters, services, store, API
│   ├── configs/        config.yaml (no secrets)
│   ├── deployments/    Dockerfile, docker-compose and releases
│   └── Makefile
├── cli/                The gembo operator CLI, a Go module of its own: a client of the API
│   ├── cmd/gembo/      Entrypoint and README
│   ├── internal/       The commands (gembocli)
│   └── Makefile
└── frontend/           Next.js operator workspace, restored under epic #270 (see frontend/README.md)
```

## Binaries (`backend/cmd/`)

| Binary | Purpose | Credentials |
|---|---|---|
| `market-data-collector` | Public markets, tickers, funding rates → Redis | none |
| `arbitrage-worker` | Computes spread and funding opportunities from Redis | none |
| `api` | REST + WebSocket API (JWT auth; Postgres optional for read-only data) | API secret |
| `public-api` | The market data and opportunities for anyone, read-only and rate-limited, from a host of its own ([#393](https://github.com/zeroclap/gembo/issues/393)) | none |
| `admin-api` | The API of staff: halts and resumes the platform ([#398](https://github.com/zeroclap/gembo/issues/398)) | a signing secret of its own; DB |
| `exchange-probe` | Live check of public exchange endpoints and order book depth | none |
| `e2e-public` | Starts Redis + collector + API and verifies the served public market data (live or replay) | none |
| `e2e-browser` | Serves the real API handlers over replayed market data, with one in-memory user, for the browser tests of `frontend/`; sends no order | none |
| `account-data-collector` | Positions, balances, funding payments; each account's keys, wallets, networks and movements; follows the transfers an operator declares | exchange keys (from DB) |
| `position-manager` | **Places real orders** | exchange keys (from DB) |
| `notifier` | Fills each user's inbox of notifications from the database and pushes them to their webhooks; calls no venue | DB |
| `wallet-manager` | **Moves real money** between the wallets and accounts of one venue, when a user confirmed it and the transfer guard is on (off by default); it never withdraws | transfer keys (from DB) |
| `create-user` | Creates an API user in Postgres | DB |
| `delete-user` | Deletes an API user with its credentials and positions; refuses while one is not closed; shows what would go unless `-yes` | DB |
| `ccxt-raw-positions` | Prints raw authenticated positions | exchange keys |
| `reconnect-check` | Cuts the live public ticker streams of Bybit, Binance, Gate and OKX repeatedly and checks that they come back, under the race detector; required before a CCXT upgrade | none |
| `private-smoke` | Read-only check of the CI test accounts: balance, a position and the trade list; prints `ok` or `fail` | CI keys |
| `private-reconnect-check` | The same outage check for each CI account's position stream; sends no order | CI keys |
| `private-integration` | One test per private CCXT call, with **real orders** on the CI test accounts, ending flat | CI keys |
| `e2e-private` | The whole path through `gembo` with **real orders** on the CI test accounts, ending with every account flat | CI keys |
| `private-flatten` | Closes whatever the CI test accounts hold; the emergency command after a failed private run | CI keys |

There are three APIs, each a program of its own: `api` is the trading API, private to its users; `public-api` is for anyone; and `admin-api` is for staff.

`market-data-collector`, `account-data-collector`, `api`, `public-api`, `admin-api`, `arbitrage-worker`, `position-manager`, `notifier` and `wallet-manager` are the services. The others are operator tools, run with `go run ./cmd/<name>` or, for the private ones, by the private CI job, which only the owner starts (see [`infra/ci-private/README.md`](infra/ci-private/README.md)). The ones that send orders do so only on the CI test accounts, under the guard's `ci` caps, and never run by themselves.

The operator CLI, `gembo`, is not in this list: it is a client of the API and lives in a module of its own, `cli/`. It covers the whole API ([#123](https://github.com/zeroclap/gembo/issues/123)): sign-in and named APIs, exchange keys and balances, market data, opportunities and what a trade on one would make, positions and deals, P&L and reconciliation, flatten and health. Build it with `make build` there; see [`cli/cmd/gembo/README.md`](cli/cmd/gembo/README.md). The same module holds `gembo-admin`, staff's command line, a client of the admin API alone; see [`cli/cmd/gembo-admin/README.md`](cli/cmd/gembo-admin/README.md).

Exchanges configured in `backend/configs/config.yaml`: Bybit, OKX, Binance, Gate, Aster, Hyperliquid, Bitget, WhiteBIT. HTX and KuCoin are inactive: their public data adapters are kept in the repository, but no process connects to them ([#244](https://github.com/zeroclap/gembo/issues/244), [#242](https://github.com/zeroclap/gembo/issues/242)). Bitget is public data only ([#247](https://github.com/zeroclap/gembo/issues/247)); trading on it is not built. WhiteBIT's trading side is built and no order has been sent with it ([#337](https://github.com/zeroclap/gembo/issues/337)): it has cross margin only, which is on by default (`trader.cross_margin_exchanges`). Aster and Hyperliquid take a key as two wallets, the main wallet's address and an API wallet's private key ([#243](https://github.com/zeroclap/gembo/issues/243), [#246](https://github.com/zeroclap/gembo/issues/246)). Hyperliquid's contracts settle in USDC and are priced in USDT (HYPE and PURR in USDC): the USDT-priced ones pair with the other venues' USDT contracts, and a total over both coins counts 1 USDC as 1 USDT ([#339](https://github.com/zeroclap/gembo/issues/339)).

## Getting started

Prerequisites: Go 1.26+, Redis 7+, Docker (optional).

```bash
cd backend
cp .env.example .env
export GEMBO_ENV=dev                             # local development only; unset means prod
export AUTH_JWT_SECRET=$(openssl rand -hex 32)   # optional in dev; without it logins end when the api stops
make build                         # market-data-collector, account-data-collector, api, arbitrage-worker, position-manager, notifier, wallet-manager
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
| `api`, `notifier` | `NOTIFICATIONS_ENCRYPTION_KEY_BASE64` is unset, unusable or the same as `CREDENTIALS_ENCRYPTION_KEY_BASE64` |
| `notifier`, `wallet-manager` | `DATABASE_URL` has the development password, or a stored exchange credential is not encrypted |
| `api` | `TRANSFER_KEYS_PRIVATE_KEY_BASE64` is set, or `TRANSFER_KEYS_PUBLIC_KEY_BASE64` is unusable |
| `wallet-manager` | `TRANSFER_KEYS_PRIVATE_KEY_BASE64` is unusable, or unset while the transfer guard is not off |
| all seven service binaries | `GEMBO_ENV` is any other value |

`AUTH_JWT_SECRET` has no default. In `dev`, an `api` without it signs logins with a random secret of its own.

The browser app signs in with a session cookie that the `api` sets and no script can read, and only from the origins named in `GEMBO_WEB_ORIGINS` (`http://localhost:3000` for `npm run dev`); without it nobody can sign in from the browser. `gembo` and scripts sign in with a token. The `api` says which environment it is in `GET /v1/health`, and the app shows it. See [`frontend/README.md`](frontend/README.md#the-session).

A browser session sends and arms no order unless the `api` has the browser order switch on (`GEMBO_BROWSER_TRADING=true`, or `server.browser_trading`), which is off by default. Off, it refuses open, arm, close, change size, add margin, create or change rules, switching a protection on and ending a pause of trading; pausing, previews, cancelling and switching a protection off work, and `gembo` is not affected.

The `docker-compose` stack is for local development and sets `GEMBO_ENV=dev` itself. The operator tools (`create-user` and the others above) do not check it.

## Moving money

Gembo moves a coin between the wallets of an account, and between a master account and its sub-accounts, at Binance, Bybit and OKX. It never withdraws. `wallet-manager` alone sends, with a transfer key of the account that cannot withdraw, and only when a user who may move money (`create-user -can-move-funds`, or `users.can_move_funds`) confirmed it. As committed, it sends nothing: the transfer guard is off. See [`gembo wallets move`](cli/cmd/gembo/README.md#moves-gembo-sends).

| Setting | Where | Default |
|---|---|---|
| Mode: `off`, `dry_run` (check and send nothing) or `live` | `TRANSFER_GUARD_MODE`, or `transfer_guard.mode` in `config.yaml` | `off` |
| Moves inside a venue | `TRANSFER_GUARD_INTERNAL_MOVES`, or `transfer_guard.internal_moves` | off |
| Ceilings, per coin | `transfer_guard.ceilings.<GEMBO_ENV>` in `config.yaml` | a `ci` profile only |
| A user's own limits | `gembo wallets limits set` | none, which moves nothing |
| Keys | `TRANSFER_KEYS_PUBLIC_KEY_BASE64` (`api`), `TRANSFER_KEYS_PRIVATE_KEY_BASE64` (`wallet-manager`); `wallet-manager -generate-key` makes the pair | none |

The order guard's kill switch stops moves too.

## Order guard

`position-manager` is the one process that sends orders and margin calls, and each passes the [order guard](backend/internal/pkg/orderguard/doc.go) first. As committed, it sends nothing.

| Setting | Where | Default |
|---|---|---|
| Mode: `off`, `dry_run` (record what would be sent) or `live` | `ORDER_GUARD_MODE`, or `order_guard.mode` in `config.yaml` | `off` |
| Automatic paths | `ORDER_GUARD_AUTO_CLOSE`, `ORDER_GUARD_REBALANCE`, `ORDER_GUARD_SPREAD_MONITOR`, `ORDER_GUARD_RECONCILE`, `ORDER_GUARD_ARMED_ENTRY`, `ORDER_GUARD_EXIT_ORDER`, `ORDER_GUARD_MARGIN_TOPUP`, `ORDER_GUARD_MARGIN_CLOSE` (`true` or `1`) | all off |
| Caps | `order_guard.caps.<GEMBO_ENV>` in `config.yaml` | a `ci` profile only |

- An open or an increase needs `live`, a cap profile with all six caps, the kill switch clear, its user's trading not paused, and a quote on both venues no older than `quote_quality.max_ticker_age`.
- A reduce-only close needs `live` (and its switch, when it is an automatic one). The kill switch, a pause and the caps never hold it back.
- Switching an automatic path off also stops the closes that path sends.
- `armed_entry` is the one automatic path that opens: an armed deal ([`gembo deals arm`](cli/cmd/gembo/README.md)) enters once its conditions are met. With the switch off, or while the guard would refuse it, the deal waits and sends nothing.
- A deal with [entry and exit rules](cli/cmd/gembo/README.md) enters in chunks under `armed_entry` and exits under `exit_order`, which only reduces. With `exit_order` off, its exit rules, stop-loss and max hold send nothing: close the position yourself.
- With `margin_topup` on, `position-manager` adds margin by itself to a leg that comes close to liquidation, on the positions that opted in ([`gembo positions auto-margin`](cli/cmd/gembo/README.md)), within four caps of its own (`order_guard.caps.<GEMBO_ENV>.margin_topup`). The kill switch does not hold it.
- With `margin_close` on, `position-manager` closes **both** legs of a position that opted in ([`gembo positions margin-close`](cli/cmd/gembo/README.md)) before a venue takes one of them: when margin was not added, or was not enough. It only reduces, so neither the kill switch nor a cap holds it back.
- With no `prod` or `dev` profile, nothing opens there until one is added.
- The daily loss cap sets the kill switch. It stays set until someone resumes.

Size and margin changes answer `202`: `position-manager` carries them out, and the result or the refusal is then on the position.

Open, close, size and margin requests answer `503 position_manager_unavailable` when `position-manager` cannot be asked, for example while it is down or starting. A close then leaves the position as it was, and an open stores none. If Redis fails during the request, whether it arrived is unknown: the message says so, an open keeps its `pending` position, and the position needs checking before trying again.

With `TOKEN` from `POST /v1/auth/login`, show the mode, kill switch, caps and usage:

```bash
curl -s -H "Authorization: Bearer $TOKEN" localhost:8080/v1/order-guard
```

### Stop your own trading

To stop what opens or adds to your own positions, pause your trading (`gembo trading pause`, and `trading resume` to end it; `GET`, `POST` and `DELETE /v1/trading/pause`). Closing and reducing go on, and waiting trades are held until you resume or they expire.

### The platform halt (staff)

The kill switch holds everyone, and only staff set and clear it (`create-user -staff`, or `users.is_staff` in the database), through the admin API (`admin-api`, on `127.0.0.1:8082` by default; `make run-admin-api`). Its client is `gembo-admin`, a program apart from `gembo` (`make build` in `cli/` builds both). A halt has a kind, a message for users, optionally a time trading is expected back and a note for staff, and earlier halts are kept:

```bash
gembo-admin api add staff http://localhost:8082
```

```bash
gembo-admin api use staff
```

```bash
gembo-admin auth login
```

```bash
gembo-admin halt -kind maintenance -message "Back by noon." -back 90m
```

```bash
gembo-admin resume
```

The trading API refuses halt, resume and flush (`403 staff_only`). See [gembo-admin](cli/cmd/gembo-admin/README.md).

### Make targets (`backend/`)

| Target | Description |
|---|---|
| `make build` | Build the service binaries into `bin/` |
| `make <binary>` / `make run-<binary>` | Build / build and run one of `market-data-collector`, `account-data-collector`, `api`, `public-api`, `admin-api`, `arbitrage-worker`, `position-manager`, `notifier`, `wallet-manager` |
| `make test` / `vet` / `lint` / `tidy` | Tests, `go vet`, golangci-lint, `go mod tidy` |
| `make test-cli-contract` | Build the CLI in `../cli` and run it against this backend's real API handlers, never from the test cache |
| `make e2e-public EXCHANGE=bybit [MODE=live\|replay]` | Public market-data e2e; see [`backend/cmd/e2e-public/README.md`](backend/cmd/e2e-public/README.md) |
| `make clean` | Remove build artifacts |
| `make docker-build` / `docker-up` / `docker-down` | Docker images and compose stack |

### Make targets (`cli/`)

| Target | Description |
|---|---|
| `make build` | Build `bin/gembo` and `bin/gembo-admin` |
| `make test` / `vet` / `lint` / `tidy` / `vulncheck` | Tests, `go vet`, golangci-lint, `go mod tidy`, govulncheck; no Redis, Postgres or network needed for the tests |

