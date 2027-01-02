# AGENTS.md

## Project overview

Gembo is a cryptocurrency exchange monitoring platform. Monorepo with three components:

- **Backend** (`backend/`): Go 1.26, pure `net/http`. Ingests real-time market data from crypto exchanges via CCXT, normalizes into domain models, stores in Redis, serves via REST/WebSocket. Binaries (`backend/cmd/`): `market-data-collector` (public market data), `account-data-collector` (authenticated account data), `api` (HTTP server, the trading and private API), `public-api` (the market data for anyone, with no account, on a host of its own; issue #393), `admin-api` (the API of staff: halting and resuming the platform and deleting its market data; issues #398, #401), `arbitrage-worker` (background jobs), `position-manager` (position management), `notifier` (fills each user's inbox of notifications, issue #356, and pushes them to their webhooks, #358), `wallet-manager` (sends the moves of money users confirmed between the wallets and accounts of one venue, issue #384), `migrate` (applies the database migrations once per release, then exits; issue #76), plus the operator tools that need its internals: `exchange-probe`, `e2e-public`, `e2e-browser`, `e2e-private`, `reconnect-check`, `private-reconnect-check`, `private-smoke`, `private-flatten`, `private-integration`, `liquidation-probe`, `create-user`, `delete-user`, and `ccxt-raw-positions`.
- **CLI** (`cli/`): Go module `github.com/zeroclap/gembo/cli`, the `gembo` operator command line (`cli/cmd/gembo`) and `gembo-admin`, staff's (`cli/cmd/gembo-admin`, issue #401), both with their logic in `cli/internal/gembocli`. Clients of the APIs that link none of the backend's code (issue #114); it is also where the terminal app of #101 would go once that is unfrozen.
- **Frontend** (`frontend/`): TypeScript, Next.js 16 (App Router), React 19, Tailwind v4, shadcn/ui v4. The operator's private browser workspace, restored under epic #270 to cover every operator workflow (see constraint 4 and `frontend/README.md`). A client of the API, as `gembo` is.

Architecture: collectors, API, worker, and position manager are separate processes communicating through Redis (and Postgres for account data, the API, and the position manager). The notifier needs Postgres alone, and `wallet-manager` Postgres and the venues. The two collectors can run independently — `market-data-collector` requires no API keys and fetches markets, tickers, and funding rates; `account-data-collector` requires exchange credentials (read from the `exchange_credentials` table, DB-only; with none stored it waits for the first) and watches positions via WebSocket. Neither it nor `position-manager` needs a restart when a credential changes (issue #148): the collector reads the table every few seconds, and `position-manager` reads a credential each time it takes a client for it. Do not cache a client past a change of its key.

> **Status: this repo is pre-production and under active reconciliation; see the open epics in [GitHub issues](https://github.com/zeroclap/gembo/issues).** Nothing here authorizes execution, production deployment, or private-account access beyond what the owner has approved issue by issue.

### Owner operating constraints (binding)

Changes of direction need the owner's approval in an issue.

1. **Real money.** Production is isolated: a separate GCP project and separate credentials. Agents plan; the owner applies.
2. **API drift is expected.** Every change to exchange or CCXT code ships with an integration test for each API call and an e2e scenario run against the real public APIs.
3. There is no sandbox or staging environment.
4. **CLI and browser; the API decides.** The owner unfroze UI work in epic #270 (recorded here by issue #272): `frontend/` is Gembo's private operator workspace again and is to cover every operator workflow, while `gembo` stays for scripts, CI and direct operator access, and is what the private e2e drives. The unfreeze does not cover #101 (the terminal app) or #158 (production), which stay separate, and it does not turn the browser into an order-sending surface: the screens that open, close or resize a position are built behind a setting that stays off until the owner signs off on #270 (#281, #282); the setting is the API's browser order switch ("Browser order switch" below). The browser decides nothing: sizing, checks, permissions and the order guard stay in the API and `position-manager`. Work on the frontend follows the rules of "Browser (frontend)" below.
5. Code documentation lives next to the code. Reports and other non-product artifacts go in GitHub issues.
6. **Latency matters, within reason.** Measure first. Do not accept large infrastructure or complexity for marginal gains.
7. Tooling: Go, GitHub Issues/Projects/Actions, Copilot CLI agents, GCP + Terraform, and free-tier Postgres (Supabase or similar) during beta.
8. **Gembo has a public side** (epic #390, issue #393). `public-api` shows market data and opportunities to anyone, with no account, from a host and a Redis of its own with no connection to the trading host. It shows every venue the configuration enables, and the price gap chart is public too: when Gembo keeps that history (#389), the public side serves it. Nothing public reads an account or a database, holds a secret or sends anything to a venue but reads of its public market data. Public pages in the web app, sign-up (#307) and selling API access (#264) are not built. See "Public API" below.

## Build & test commands

### Backend (run from `backend/`)

| Command | Purpose |
|---|---|
| `make build` | Build the 9 service binaries (`market-data-collector`, `account-data-collector`, `api`, `public-api`, `admin-api`, `arbitrage-worker`, `position-manager`, `notifier`, `wallet-manager`) |
| `make market-data-collector` | Build the public market data collector only |
| `make account-data-collector` | Build the account data collector only |
| `make api` | Build API only |
| `make public-api` | Build the public API only (issue #393) |
| `make admin-api` | Build the API of staff only (issue #398) |
| `make arbitrage-worker` | Build arbitrage worker only |
| `make position-manager` | Build position manager only |
| `make notifier` | Build the notifier only |
| `make wallet-manager` | Build wallet-manager only |
| `make migrate` | Build the migration command only |
| `make test` | Run all Go tests (`go test ./...`) |
| `make bench-gate` | What a deal event adds to a position write (issue #210): fails when p50 or p95 of `UpdatePosition` with one event is over plain by more than 1 ms in three rounds. Needs `GEMBO_TEST_DATABASE_URL`; CI runs it without `-race` |
| `make test-cli-contract` | Build the CLI (`../cli`) and run it against this backend's real API handlers (`TestGemboCLI...` in `internal/service/api`), never from the test cache. Part of `make test` too, but `go test` does not see a change that touches only `cli/`, so a cached result can predate it; CI runs this target (issue #114). Fails when `../cli` is missing |
| `make test-integration` | Public API integration tests for every venue that has an `integration_test.go` (Aster, Bybit, Binance, Bitget, Gate, Hyperliquid, OKX, WhiteBIT; `-tags integration`); needs direct REST and WebSocket access to the exchanges and non-US egress for Bybit and Binance; rewrites a venue's recorded fixtures only when all of that venue's tests pass. `INTEGRATION_EXCHANGES=gate` narrows it to one venue |
| `make e2e-public EXCHANGE=bybit [MODE=live\|replay]` | Public market-data e2e (issue #7): starts Redis + collector + API with no credentials and checks what the API serves. Default `MODE=live` (non-US egress); `MODE=replay` uses the recorded fixtures. Needs `redis-server`. See `backend/cmd/e2e-public/README.md` |
| `make e2e-public-replay-all` | Replay e2e for every venue that has a recording under `internal/exchanges/<venue>/testdata/fixtures`, then the opportunities run on all of them together (what CI runs) |
| `make e2e-public-opportunities [MODE=replay\|live EXCHANGES=a,b]` | The opportunities of several venues at once (issue #238): starts Redis, the collector, `arbitrage-worker` and the API, and checks every pair of venues has a funding and a spread opportunity for BTC and ETH, and that each row's entry spread, exit spread and book round trip rebuild from its own quotes, and, in replay, that the quotes served are never more than 500 ms behind the collector's at the 95th percentile (issue #249). Replay by default, from each venue's own recording; live needs `EXCHANGES` and non-US egress, and nothing in CI runs it. Needs `redis-server`. See `backend/cmd/e2e-public/README.md` |
| `make test-e2e` | Process-level negative tests for `e2e-public`: doctored fixtures must fail, for every venue with a recording, and for the opportunities run, a doctored recording of a venue must take away that venue's pairs, a worker that exits is a finding, and a worker held to one recompute of each symbol every 2 s must fail the quote lag check (`-tags e2e`; needs `redis-server`) |
| `make e2e-browser SESSION_FILE=FILE` | The API the browser tests run against (issue #273): starts Redis, the replay collector and the worker from the venues' recordings, and serves the real API handlers over them with two in-memory users (the second is for the tests of what one user never receives of another's, issue #275), until interrupted; writes its URL, environment and sign-ins to `FILE` (mode 0600). `-web-origin` names the app's origin, which the API takes a session cookie from. Sends no order, reads no venue, holds no credential. The frontend's Playwright tests start it themselves. Needs `redis-server`. See `backend/cmd/e2e-browser/README.md` |
| `make e2e-browser-build` | Build what `e2e-browser` starts: the replay collector (`e2ereplay` tag, as for `e2e-public`), the worker and the harness |
| `make reconnect-check` | Live ticker streams through repeated forced outages under the race detector (issues #40, #42); about 4 minutes, needs direct egress and cgo. Required before a CCXT upgrade is accepted. `RECONNECT_EXCHANGES=gate` narrows it. See `backend/cmd/reconnect-check/README.md` |
| `make private-reconnect-check` | The same for the position feed of each CI test account's private stream (issue #68): cuts its connections five times and checks that the session is replaced, a socket opens and the REST read goes on; sends no order. Needs the `CI_*` keys, direct egress and cgo, about 3 minutes. Run only when the owner says so. `PRIVATE_RECONNECT_EXCHANGES=okx` narrows it. See `backend/cmd/private-reconnect-check/README.md` |
| `make lint` | Run `golangci-lint run ./...` (default config, no `.golangci.yml`) |
| `make vet` | Run `go vet ./...` |
| `make vulncheck` | Run govulncheck (pinned version, needs network); exits non-zero on any reachable vulnerability. Required in CI |
| `make tidy` | Run `go mod tidy` |
| `make run-market-data-collector` | Build + run the market data collector |
| `make run-account-data-collector` | Build + run the account data collector |
| `make run-api` | Build + run API server |
| `make run-public-api` | Build + run the public API on port 8081, beside `run-api`, over the same Redis |
| `make run-admin-api` | Build + run the API of staff on `127.0.0.1:8082`, beside `run-api`, over the same database and Redis |
| `make run-arbitrage-worker` | Build + run arbitrage worker |
| `make run-position-manager` | Build + run position manager |
| `make run-notifier` | Build + run the notifier |
| `make run-wallet-manager` | Build + run wallet-manager |
| `make docker-build` | Build a Docker image per service binary from `deployments/Dockerfile` |
| `make docker-build-e2e-public` | Build the `e2e-public` image (e2e command + collector + API + `arbitrage-worker` + `redis-server`) used only by the live e2e job on the non-US egress runner (`.github/workflows/e2e-live.yml`, issue #7) |
| `make docker-build-private-smoke` | Build the `private-smoke` image: the read-only check of the CI test accounts: balance, position, trades, ledger, and the account's key, wallets, networks and movements (issues #72, #374). See `backend/cmd/private-smoke/README.md` |
| `make e2e-private` | **Sends real orders** on the CI test accounts (issue #74): starts every service under `GEMBO_ENV=ci`, opens and closes positions with the `gembo` CLI (built from `../cli`), checks what each venue and ledger say, and ends with every account flat. Needs the `CI_*` keys in the environment, `redis-server` and Postgres. Run only when the owner says so. `E2E_PRIVATE_ARGS` passes flags. See `backend/cmd/e2e-private/README.md` |
| `make docker-build-e2e-private` / `docker-build-private-flatten` | Build the `e2e-private` image (every service, `gembo` from `../cli`, Redis and Postgres) and the `private-flatten` image (closes what the test accounts hold with nothing but their keys) |
| `make docker-build-private-reconnect-check` | Build the `private-reconnect-check` image, with the race detector compiled in, so that the private CI can run the check from the address the test accounts' keys are bound to (issue #68) |
| `make test-private-integration` | **Sends real orders** on the CI test accounts (issue #73): one test per private call on Bybit, Binance, OKX, Aster, Hyperliquid and WhiteBIT (`-tags private_integration`), ending flat. Needs the `CI_*` keys and the address they are bound to, so the private CI job normally runs it (`image=private-integration`, built by `make docker-build-private-integration` with `cmd/private-integration` as its runner). Run only when the owner says so. A change to a private call is accepted only with it. See `backend/internal/privatelive/README.md` |
| `make test-private-moves` | **Moves real money** (issue #384): a little USDT between the wallets, and between a master account and a sub-account, of the accounts whose transfer keys the `MOVES_*` variables hold, and back. Run only when the owner says so. See `backend/internal/moveslive/README.md` |
| `make docker-up` / `docker-down` | Full stack via docker-compose |
| `make release-test` | Plays the production VM on this machine (issue #76): builds releases into a local registry, deploys, rolls back, fails a migration, backs up and restores, then plays the public VM (issue #393): deploys the public stack, reaches it through its edge and rolls it back. Needs Docker with Compose, `curl` and `openssl`, and ports 5055, 18080 to 18082 and 18443; compiles every image, so it takes several minutes. See `backend/deployments/release/README.md` |

The operator tools `exchange-probe`, `e2e-public`, `e2e-browser`, `e2e-private`, `reconnect-check`, `private-reconnect-check`, `private-smoke`, `private-flatten`, `private-integration`, `liquidation-probe`, `create-user`, `delete-user`, and `ccxt-raw-positions` are operator utilities run directly with `go run ./cmd/<name>`; they have no `make` targets and no Docker images, except eight. (`liquidation-probe` is run with its own `run.sh`, which builds a throwaway image for it; see below.) (`gembo`, the operator CLI, is not one of them: it lives in `cli/`.) `reconnect-check` has `make reconnect-check`, which builds it with `-race`, and no image; `private-reconnect-check` has `make private-reconnect-check`, the same, and an image (`make docker-build-private-reconnect-check`) for the private CI job. `e2e-public` has make targets (`make e2e-public`, `make e2e-public-opportunities`, `make test-e2e`) and a container image (`make docker-build-e2e-public`), the image solely so the non-US egress CI job (`infra/ci-egress/`) can run it as a Cloud Run Job. `private-smoke` has a container image (`make docker-build-private-smoke`) so that the private CI (`infra/ci-private/`, issue #72) can run it as one. `e2e-private` has `make e2e-private` and an image (`make docker-build-e2e-private`), and `private-flatten` an image (`make docker-build-private-flatten`), for the same job. `private-integration` only runs the compiled private integration tests inside its image (`make docker-build-private-integration`), for that job too; elsewhere they run with `make test-private-integration`. `e2e-browser` has `make e2e-browser` and no image (issue #273). None runs as a long-lived service: `e2e-browser` runs until interrupted, as the fixture of the browser tests, and is never deployed.

The replay collector that `make e2e-public MODE=replay` uses is built with the `e2ereplay` build tag (`internal/exchanges/replay_on.go`) and exists only as `bin/e2e/market-data-collector-replay`. No production build, `make build` target or Docker image may include it; do not add that tag anywhere else. A run of several venues replays each from its own recording, through `GEMBO_E2E_REPLAY_DIR_<ID>`; a venue with none is left out and never served live.

Tests that need PostgreSQL skip unless `GEMBO_TEST_DATABASE_URL` is set to a `postgres://` URL on a server where they may create and drop databases. CI sets it. For a throwaway server: `docker run --rm -p 5432:5432 -e POSTGRES_PASSWORD=throwaway postgres:17-alpine`.

**Running a single test:**
```bash
go test -run TestFunctionName ./internal/path/to/package/...
go test -v -run TestFunctionName ./internal/path/to/package/...  # verbose
go test -run TestSuite/TestCase ./internal/path/to/package/...   # subtests
```

### CLI (run from `cli/`)

| Command | Purpose |
|---|---|
| `make build` | Build `bin/gembo` and `bin/gembo-admin` |
| `make test` / `vet` / `lint` / `tidy` | `go test`, `go vet`, golangci-lint (the version CI pins), `go mod tidy`; need no Redis, Postgres or network |
| `make vulncheck` | govulncheck at the pin of `backend/Makefile` (change both together); exits non-zero on any reachable vulnerability. Required in CI |

CI's `CLI (build, vet, test, tidy, lint)` job runs these. The job is skipped, which GitHub counts as passed, only for a pull request that changes nothing under `cli/` or `.github/`. The two sides do not trigger each other: a change under `cli/` alone does not run the backend jobs, and a change under `backend/` alone does not run the CLI job (its module requires none of the backend). The CLI is an interface to the API, so a contract it needs (a route, a field) is merged before the CLI that uses it, or in the same pull request; a pull request that changes `backend/` runs the backend job, whose contract tests run the CLI as it is in the checkout against the real handlers. The backend job also runs on every push to main, so a CLI change merged without its contract fails there, and not in its own pull request.

### Frontend (run from `frontend/`)

| Command | Purpose |
|---|---|
| `npm ci` | Install from the lockfile, on the Node version of `.nvmrc` |
| `npm run dev` | Dev server at localhost:3000; `GEMBO_API_URL` and `GEMBO_DEV_ORIGINS` say where the API is and which other hostnames may open it (`frontend/README.md`) |
| `npm run build` | Production build, which CI runs |
| `npm run lint` | ESLint (flat config, core-web-vitals + typescript presets) |
| `npm run typecheck` | `tsc --noEmit` |
| `npm run test:unit` | Unit tests of what a screen's words are made of (`lib/**/*.test.ts`), on Node's own test runner |
| `npm run test:e2e` | Browser tests (Playwright, Chromium): starts `backend/cmd/e2e-browser` and the production build of the app against it, runs `frontend/e2e`, stops both. The frame's tests run again on a phone size and in the dark theme. Needs Go and `redis-server`, and sends no order. See `frontend/README.md` |

CI's `Frontend (lint, typecheck)` job runs `npm ci`, lint, typecheck, `npm run test:unit` and `npm run build` for a change under `frontend/` or `.github/`, and `Frontend browser tests (Playwright)` runs `npm run test:e2e` for those and for a change to what the harness is made of (`backend/cmd/e2e-browser`, `backend/internal/e2ebrowser`, `backend/internal/e2epublic`, `backend/internal/e2eprivate`, `backend/internal/service/adminapi`, `backend/internal/service/api`, `backend/internal/pkg/marketapi`, `backend/internal/pkg/envelope`, a venue's recording). Both skip, which GitHub counts as passed, for a pull request that changes none of them; keep the first job's name unchanged, or update the protection rule with it.

## Code style — Go (backend)

### Project layout

- `cmd/` — entrypoints, each with a single `main.go`: `market-data-collector/`, `account-data-collector/`, `api/`, `public-api/`, `admin-api/`, `arbitrage-worker/`, `position-manager/`, `notifier/`, `wallet-manager/`, `migrate/`, plus the CLI tools `exchange-probe/`, `e2e-public/`, `e2e-browser/`, `e2e-private/`, `reconnect-check/`, `private-reconnect-check/`, `private-smoke/`, `private-flatten/`, `private-integration/`, `liquidation-probe/`, `create-user/`, `delete-user/`, `ccxt-raw-positions/`
- `internal/` — private packages: `config/`, `domain/`, `exchanges/` (adapters, e.g. `exchanges/bybit/`, `exchanges/base/`), `service/` (per-binary wiring, e.g. `service/api/`), `store/` (Redis + Postgres; `store/redismarket` is the market data's read side, which `store/redis` embeds), `pkg/` (`pkg/hook/`, `pkg/arbitrage/`, `pkg/orderguard/`, `pkg/ordersize/`, `pkg/depth/`, `pkg/pairbooks/`, `pkg/venueaccounts/`, `pkg/networks/`, `pkg/activity/`, `pkg/guardusage/`, `pkg/marketapi/`, `pkg/envelope/`, `pkg/apitoken/`, `pkg/startup/`)
- `pkg/` (top-level) — shared utilities (e.g., `rediskey`)
- Module path: `github.com/zeroclap/gembo` (the backend's, whatever its directory). The CLI's is `github.com/zeroclap/gembo/cli`, a module of its own in `cli/`: `cmd/gembo/` and `internal/gembocli/`, with its own `go.mod`.

### Imports (strict ordering)

Group imports separated by blank lines: (1) stdlib, (2) third-party, (3) internal (`github.com/zeroclap/gembo/...`).

```go
import (
    "context"
    "fmt"
    "log/slog"

    "github.com/ccxt/ccxt/go/v4"

    "github.com/zeroclap/gembo/internal/domain"
)
```

### Formatting & naming

- Run `gofmt` / `goimports`. No custom formatter config.
- **Filenames**: `snake_case.go` (e.g., `funding_rate.go`, `market.go`)
- **Exported identifiers**: `PascalCase`; **Local variables**: `camelCase`
- **JSON tags**: `snake_case` (e.g., `json:"exchange_id"`, `json:"volume_24h"`)
- **Constants**: grouped at the top of the file, unexported `camelCase` for package-private

### Error handling

- Always wrap with context: `fmt.Errorf("bybit fetch markets: %w", err)`
- Never discard errors silently
- Use the pattern `prefix verb object: %w` for error messages

### Types & financial precision

- All price/volume/fee fields use `shopspring/decimal` (`decimal.Decimal`), serialized as strings in JSON
- Domain models (`internal/domain/`) depend only on stdlib + `shopspring/decimal`
- JSON envelope for REST responses: `{ data, error, ts }`

### Database migrations and releases (issue #76)

A release (`backend/deployments/release/README.md`) runs `cmd/migrate` once before its services start, and rolling one back runs the older build against the newer schema: `RunMigrations` leaves a database that is ahead of the build as it is.

- **Every migration keeps the release before it working.** Add tables, and columns that are nullable or have a default. Drop, rename or tighten something only in a later release, once no released build uses it.
- A migration file is applied as one transaction, which the recovery from a failed one relies on: no `BEGIN`, `COMMIT` or `CREATE INDEX CONCURRENTLY` in it.
- A new service, or a new setting a service needs in production, goes into `deployments/release/compose.yml` too; a new service also into `deployments/release/build.sh`. A service or setting of the public stack goes into `deployments/release/public/compose.yml`. `make release-test` checks the result.
- The web app is in the trading release (issue #396): `web`, built from `frontend/Dockerfile`, behind `edge` (`deployments/release/Caddyfile`), which sends `/api/` to the API so that a browser sees one origin. Only the edge is published, on this machine or, on production, the internal address that the IAP tunnel reaches; the API takes a browser session from `GEMBO_WEB_ORIGINS` alone, the address that tunnel ends at.

### Order sizing

Anything that sizes a new order for a venue (position creation, the size route, `position-manager`) checks it with `internal/pkg/ordersize` first and sends nothing the check refuses (issue #48). The check names the limit that failed (`min_contracts`, `amount_step`, `min_cost`, `min_notional`, `unknown_amount_step`, `no_price`). Never round a size to make it pass. The one floor is a size given in money (`size_type: price`): it has no quantity until it is converted at a price, so each order is floored to a whole number of steps on both venues, which never trades more than was asked for. The preflight and position creation share one decision (`sizeOpen`), so `can_open` agrees with what the server does.

### Order books

A venue's book is read by `FetchOrderBook` (`base.DepthReader`, one public REST call; issue #175) with a `ccxtutil.ContractAPI` instance of its own, so that a long-running process finds a contract listed after its first read, and `internal/pkg/depth` walks it: the average fill and impact of a size, what rests near the best price, and a pair's entry and exit spreads at size. Its package doc has the rules.

- A level's amount is in contracts and every quantity the package takes or gives is in base units. Give it the market's own `ContractSize`: `ordersize.ContractSize` takes an unknown one as 1, which here would read a book 100 or 10,000 times too deep.
- A size the levels do not hold has no price, only a bound. Nothing is extrapolated.
- `OrderBook.Validate` checks the levels. Anything that sizes an order from a book uses `CheckUsable`, which also refuses one with no venue time or one older than `quote_quality.max_book_age`. That limit is longer than the quote's because a venue's time can be that of the book's last change (Binance, Bybit), so a quiet market's fresh book looks old.
- A book is read for the request that needs it and never cached or stored.
- Both books of a pair are read through `internal/pkg/pairbooks`, and whether an open is over its max impact is decided by `pairbooks.OverLimit` (issue #177), so that the API and `position-manager` answer the same way.
- The API reads books for one pair only (`simulate`, `preflight`, and a create with a max impact; issues #176, #177), at 50 levels, both legs in parallel, under a per-venue budget of about a tenth of the venue's IP limit (`budgets` in `internal/pkg/marketapi/books/budget.go`): over it the request is refused with 429, so that a script looping over pairs does not spend the collectors' budget. A venue with a new `FetchOrderBook` needs its budget there. A book that cannot be used gives `depth: null` with the reason, and the costs that need it are null, never computed without it. Thin books only warn in a preflight (`depth.warn_impact_pct`); they change `can_open` only against a max impact the request names.
- `simulate` charges on top of what its spreads already count. The funding simulation counts none of its own: it charges each leg's whole impact (`impact_pct`) both ways, and going in the gap between the two books' middles (`LegDepth.Mid`, from the books walked, not the opportunity's quotes) when the long venue is the dearer. A gap the other way is never counted, since it would pay for the half widths of the entry (issue #202). The spread simulation's two spreads are at the best prices, so it charges only what lies beyond them (`beyond_best_pct`), both ways. Do not add the full impact where a spread is counted: it charges the half widths twice.
- `exchange-probe -depth` prints depth, impact and latency per venue (`backend/cmd/exchange-probe/README.md`).

### Max impact of an open

An open may carry `max_impact_pct` (`slippage_pct` is the older name of the same limit; issue #177): the most, in percent, that the average fill of each order may be from the middle of its book, going in. Without it nothing is refused for depth and `position-manager` reads no book.

- The API refuses the create when the largest order it would send is over the limit (`depth_limit`) or cannot be checked (`depth_unavailable`), and makes no position (`POST /v1/deals` keeps a refused deal). The preflight gives the same answer as `can_open`.
- `position-manager` reads both books again right before each order that opens (the pair of a single open, each portion of a stepped one), before the order guard is asked and before anything is written (`checkMaxImpact`, `internal/service/position-manager/max_impact.go`). A limit that cannot be checked refuses, as a missing cap does. It changes nothing the guard decides.
- **No close reads a book**, but one: an exit chunk of a work order whose rule compares the spread (below, "Entry and exit by rules"). Not an operator's, the reactor's, the spread monitor's, a rollback or reconciliation, nor a stop-loss or max hold: none is held back for depth. (The executor takes one request at a time, so a close asked for during an open waits for it, book reads included.) The exit impact kept on a position is what the books showed at the open, for display only. A size increase takes no limit.
- A new path that opens a position calls the check, and gets `depthChecked: true` in `orderPaths` (`order_guard_test.go`), which runs every path with a thin book.
- Each open order keeps the quoted price and the predicted average fill of the book read before it; `internal/pkg/pnl` sets them beside the fills.

### Market API (issue #393)

The market routes (venues, markets, tickers, funding rates, the opportunity lists, both simulations and the live feed of a pair) are served by the handlers of `internal/pkg/marketapi`, which the private API mounts in its route table (`onMarket`, `internal/service/api/market.go`) and `public-api` mounts too ("Public API" below). There is one copy of them: change a market reply there.

- Nothing in the package may know a user, an account, a key or an order. What is private about a route is added by whoever mounts it: `requireAuth` around a handler, and the session check of an open socket through `Feed.Watch`.
- Whoever builds the handlers names the venues; the package never imports `internal/exchanges`. It reads through its own narrow `Store`, not `store.Store`, which also holds balances. A read it newly needs is added to that interface.
- Order books are an add-on, `marketapi/books`, which holds the per-venue read budget. Without it a simulation takes each leg's best bid and ask as holding the whole size (`arbitrage.BestPrices`), serves `depth: null` and `best_prices_only: true`. The private API always has it.
- `deps_test.go` lists every package of this module that the handlers, and the add-on, may link, and fails on any other, and on a Postgres or sign-in library. Adding to a list is a decision that a program that serves the public may hold that code.
- The private API and these handlers answer in one envelope, `internal/pkg/envelope`.

### Public API (issue #393)

`cmd/public-api` (`internal/service/publicapi`) serves the market routes to anyone, with no account, from a host of its own (`deployments/release/public`, `infra/public`). The browser-facing web pages of #390 are not built.

- **Its route list is short and read-only**, and `TestTheRouteList` holds it: health, venues, markets, tickers, funding rates, both opportunity lists, both simulations and the live feed of a pair. The simulations are `POST` and change nothing. A route added to the private API is not here until it is added to this list, which is a decision that anyone may read it.
- **It can reach nothing private**, by what it links: `cmd/public-api/deps_test.go` lists the packages of this module the binary may hold and fails on any other, and on a Postgres, sign-in or exchange library. It reads Redis through `internal/store/redismarket`, which cannot write, save that a read removes an expired member of a set.
- **It holds no secret.** `publicapi.CheckStartup` refuses, outside `dev`, a database URL, a JWT secret, any encryption or transfer key and any exchange key in its environment.
- **Venues:** the enabled ones of the configuration, which the collector of the public host runs too. A venue it was not given is served by no route (`marketapi.WithListedVenuesOnly`). The owner decided every venue is shown; #365 has what some venues' terms say about showing their data.
- **Best prices only.** It mounts no order book add-on, so a simulation serves `depth: null` and `best_prices_only: true`, and reads nothing from a venue.
- **Limits** (`public_api` in the configuration; a zero or a missing figure is the default, never no limit): a visitor's units a minute and at once, where one thing costs 1, one venue's list 3 and a whole list 10, with a few whole lists read at a time; and the open live feeds of one address and of all. Over a limit is 429 (`rate_limited`, `too_many_sockets`) or 503 (`busy`). The visitor is whoever connected, or, behind a `trusted_proxies` entry, the last address it forwarded that is not a proxy's.
- Replies are the private API's, field for field (`TestThePublicAPIServesTheMarketRoutesAsThisOneDoes`). Nothing is cached yet: every request reads Redis. A cached ranked list and a feed hub are later tasks of #390.
- **Price gap chart:** public (the owner, #393). There is no history yet; #389 must also serve it here, recorded on the public side, since the two hosts share nothing.

### Admin API (issue #398)

There are three APIs, each a program of its own (the owner, #398): `api`, the trading API, private to its users; `public-api`, for anyone; and `admin-api` (`internal/service/adminapi`), for staff. What is staff's is served by `admin-api` alone, and a new staff route goes there, never into the private API.

- **Its route list is short**, and `TestTheRouteList` holds it: health and sign-in for anyone, sign-out for whoever holds a token, and for staff the platform halt, the order guard's totals over all users (`GET /v1/order-guard`, `gembo-admin guard totals`) and the flush of the market data (`DELETE /v1/flush`, issue #401). Each route has its `gembo-admin` command, and none is the browser's.
- **Its client is `gembo-admin`** ("Operator CLI" below), never `gembo`. Health says `api: "admin"`, which `gembo-admin` asks for before it takes a password. Creating and deleting users and giving their rights stay on the server (`create-user`, `delete-user`, the database) until the second step of #401.
- **Staff is read on each request** (`users.is_staff`, set with `create-user -staff` or in the database), so that a right taken away takes effect at once. Signing out is not refused to a user who lost it.
- **A token of one API is not good at another:** its own signing secret (`AUTH_ADMIN_JWT_SECRET`) and audience (`internal/pkg/apitoken`), a bearer token only, no cookie and no browser. It ends the same ways as the private API's (the shared denylist and logout-everywhere).
- **It holds nothing that trades:** `startup.CheckAdminAPI` refuses an encryption, transfer or exchange key and the private API's signing secret, and `cmd/admin-api/deps_test.go` lists what the binary may link. The private API refuses to start with the admin secret.
- It runs on the trading host, over the same database and Redis, and listens on `127.0.0.1:8082` unless told otherwise (`admin_api`, `ADMIN_API_HOST`, `ADMIN_API_PORT`).
- The private API's `POST /v1/order-guard/halt`, `/resume` and `DELETE /v1/flush` are kept only to answer 403 `staff_only` and say what to do. `store.Store` has no `FlushAll`: the admin API alone is given it (`adminapi.MarketData`). Its `GET /v1/order-guard` serves a user the settings, the halt's notice and their own pause, and no figure over all users.

### Platform halt (issue #398)

The kill switch is the platform's halt, set and cleared by staff through the admin API (`gembo-admin halt`, `halt change`, `halt show`, `halt history`, `resume`) and by the order guard's daily loss cap.

- A halt has a kind (`maintenance`, `incident`), a message every user reads (`MaxHaltMessage` bytes, with a suggested text, so that writing one never delays a halt), an expected time back and a note only staff read. `platform_halts` keeps every one of them; the `order_guard` row is what holds orders back.
- **The switch comes first.** A halt takes effect even if its record cannot be written, and a switch found set with no record is recorded as one. Halting while halted changes nothing; `PATCH` changes the message and time, and notifies again only when asked.
- A resume says how many armed deals and entries by rules can open, over all users, and names no user.
- What a user is told never holds the note, a figure of the account or of the platform (`notify.Halted`, `HaltUpdated`, `Resumed`).
- **What a user reads of a halt** is `domain.HaltNotice` (kind, message, since, expected back), never the `PlatformHalt`, which holds the note and who halted. `GET /v1/order-guard` serves it as `halt`, with `trading_paused_at` for the user's own pause, and `gembo` says which of the two stops an order, both when both do.

### Reading opportunities

The list routes (`GET /v1/arbitrage/funding` and `/spread`) read through one `store.ListArbitrage(ctx, store.ArbitrageQuery)` (issues #231 and #232): the store chooses the members of its set of pairs first (`symbol|type|exchangeA|exchangeB`, `ArbitrageQuery.Pick`) and reads and unmarshals only their keys. A symbol's lookup reads about six rows and a page reads its limit, not the store (79 ms and 48 MB a lookup over 6,840 stored rows before, 0.7 ms and 0.5 MB after; `BenchmarkLookupOfOneSymbol`).

- `?symbol=` is that symbol's rows, spelled as the replies spell it. `?limit=` (1 to `maxOpportunityPage`) reads one page, and the reply's `next` is the `after` of the following one, left out on the last. A page comes in the order of the pairs (the members, which do not move when a row is recomputed), never ranked, so that a row stored throughout a read is on one page and only one; the list with no `limit` is ranked as it always was, a tie in the order of the pairs.
- A cursor is a member, not a place in a list: rows stored or removed while a client reads do not move the pages already read. A page may hold fewer rows than its limit (a row expired between the set and its key), and `next` is where the page ended.
- A fake of `store.Store` answers a query with `storetest.SelectArbitrage`, so that it reads what Redis would; `TestTheFakeAnswersAQueryAsRedisDoes` holds the two together. A new reader of opportunities uses the query, never a read of every row.

### Writing opportunities

`arbitrage-worker` stores an opportunity only when something about it changed, removes it when its pair stops qualifying, and publishes each on a channel of its pair (issue #250; its README has the rules).

- A pass stores what it made in one pipeline, through `Store.WriteArbitrage` (`store.ArbitrageBatch`: rows to set, pairs to remove). `SetArbitrage` and `RemoveArbitrage` are a batch of one. A new `store.Store` implementation or fake implements `WriteArbitrage`, in a fake through `storetest.WriteArbitrage`; `TestTheFakeAppliesABatchAsRedisDoes` holds it to Redis.
- A row is written when its `ContentVersion` differs from the one the worker stored, or when `arbitrage_worker.refresh_interval` (default 1 s) has passed since it was stored. An update that changes no input but moves what a stored row carries (the quote times, the last price) marks the symbol for that refresh, so that a stored row is never more than the interval behind its quotes: `max_offer_age_ms` reads those times (`DealBounds.Shortfall`). A change is stored in the pass that finds it, never held to the interval.
- A pair that stops qualifying is removed by the worker: its row, its member of the set of pairs, and a `domain.ArbitrageRemoval` published on its channel. The TTLs (30 s, 120 s) are only a backstop for a dead worker. Do not rely on expiry to remove a row, and outside a test nothing but the worker writes one.
- The channel of a pair and a strategy is `rediskey.ArbitragePairPubSub` (`gembo:arbitrage:updates:<type>:<symbol>:<a>:<b>`, the exchanges in order). There is no channel of every pair: a reader subscribes to the pairs it watches (the API's pair WebSocket; the armed evaluator, #252), and, if it also reads the stored row, subscribes first and reads second, so that nothing written between the two is missed. A reader that holds a row compares `updated_at` (a removal's `removed_at`) before it lets a message replace what it has.
- `updated_at` is when the worker last wrote the row. Read how fresh its quotes are from their own times, never from it.

### Offer identity

An opportunity has a key (`domain.OpportunityKey`: strategy, symbol, direction) and a version, a hash of its terms (`Arbitrage.ContentVersion`; issue #209). The calculators set both with `Identify` before an opportunity is written; whoever else writes one does the same. `TestContentVersionIsPinned` pins the hash of a fixed opportunity: a change to `domain.Arbitrage` or what it holds that alters it bumps the scheme (`v1:` became `v2:` with the exit spread, issue #236), and a field that changes on a recompute without the terms changing is left out of the hash.

A create reads the offer itself with one keyed read and stores it, typed, on the position's deal (`deals.offer_at_create`, with `offer_shown` and `offer_drift`). A position keeps no copy of its offer (issue #213): whatever compares with it, `internal/pkg/pnl` included, is given the deal's. `min_net_apr`, `min_net_spread` and `max_offer_age_ms` are held against that read, never against what the client echoes, and only they refuse: without them a missing or unreadable offer is stored as absent and the create goes on (`internal/service/api/offer.go`). The client's `shown` is kept, labelled, only when its version differs. `gembo` names a row by a `REF`, which it resolves itself; the API only ever receives the key.

### Funding timing

When to enter a funding pair and when to leave it, from the times its legs are really paid (issue #366), is worked out by `internal/pkg/fundingtiming` alone; its package doc has the rules.

- **It informs and decides nothing.** Ranking, `recommended`, `can_open` and every order path are as they are without it, and `position-manager` does not read it. Opening or closing on it would be a new order path and the owner's decision.
- The API works it out as it serves an opportunity (`timing`: list, feed), a position (`funding_timing`) and a preflight (the warning `funding_charge_due`), because it changes with the time alone. It is never stored, and `ContentVersion` leaves it out.
- What is not known gives no advice, never "enter now" or "hold". A payment is shown at its own leg's time and never added to one due at another.
- What a pair really paid at its latest payments (`recent_payments`) is `fundinghistory.Recent`'s, on a simulation and on one position, not on the lists.

### Exit spread and book round trip

Both kinds of opportunity serve what closing right now would cost, next to the entry spread (issue #236; epic #228, from the spike #160).

- `exit_spread` (funding) and `exit_spread_pct` (spread) are `domain.ExitSpreadPct`'s measure, positive a cost, the unit a spread position's target and stop-loss are set in. `book_round_trip_pct` is the entry less the exit, so never above 0: what opening and closing at once loses to the two books' widths, before fees. "Round trip" alone is the round-trip fees. The API serves the book round trip so that no client derives it.
- The formula is written once, `domain.ExitSpreadOf`, which `ExitSpreadPct` and both calculators call, so that an opportunity and the spread monitor cannot disagree. `domain.BookRoundTrip` is the one subtraction. All four are `NullDecimal`: an offer stored before they were served reads null, never 0, and a client shows `—`.
- They are shown and nothing more: ranking, `recommended`, `net_spread_pct`, `net_apr_after_fees`, the simulations and every deal bound are as they were (`TestOpportunityListsAreNotRankedOrRecommendedByTheExitSpread`, `TestExitFiguresAreInNoBoundAndNoNetEdge`). There is no net figure that includes the exit.

### Arbitrage worker

`arbitrage-worker` keeps each venue's markets, tickers and funding rates in memory (`arbitrage.Inputs`), applies the Pub/Sub updates as they arrive, and recomputes only the symbols whose inputs changed, for the pairs of the venues that changed (issue #249; `backend/internal/service/arbitrage-worker/README.md` has the design). There is no debounce timer.

- One code path: `Calculator.Compute` and `SpreadCalculator.Compute` work out the opportunities of one symbol over `Inputs`. `Recompute` (which reads a store) and a reload are that function run over every symbol; never add a second implementation. `TestIncrementalRowsEqualAFullRecompute` fails when the incremental rows differ from a full recompute's.
- A field of a ticker or funding rate that decides an opportunity's terms (what `computePair` or `computeSpreadPair` work a figure out of) must be in the change test of `Inputs.SetTicker` or `SetFundingRate`; otherwise a change of it marks nothing and the row lags until its refresh. A new way an input stops being usable with time alone goes in `Inputs.Aged`, which the 1 s sweep calls.
- Nothing in memory is the system of record or decides an order: a reload from the store rebuilds it. A venue's markets are read at a reload and when an update arrives for a contract the worker holds no market of.
- Writes are still one `SetArbitrage` per row until issue #250 writes only what changed. Until then a symbol whose opportunities were all last computed 10 s ago is recomputed, so that a stored row (30 s for a spread) does not expire while its quotes are still good.
- `e2e-public -opportunities` in replay requires the quotes of the rows it reads to be within 500 ms of the collector's at the 95th percentile (`quote_lag`). A change to the worker's loop, or to what it holds back, is accepted only if it still passes, and a test that the check fails for a worker that holds symbols back (`TestReplayOpportunitiesFailASlowWorker`).

### Deals and the event timeline

Every position has a deal (issue #210; design in #205): a thin row made with it, holding the typed offer it was opened on and the request, and `deal_events`, an append-only record of decisions and of what nothing else sees. Venue facts stay in `orders`, `fills`, `funding_payments` and `ledger_entries` and are referenced, never copied.

- `POST /v1/deals` with `enter: "now"` and `POST /v1/positions` are one handler (`createPosition`, issue #214), so that they cannot answer differently; `gembo positions open` and `deals enter` send the first. A check on an open goes in that function, never in one route's handler. The routes differ only in that the deal one keeps a refusal.
- A refused open is kept as a deal (issue #215): `failed`, end reason `refused`, the offer as read at the time and a `not_sent` event with the rule and the API's code. The API keeps one only for `POST /v1/deals` (`internal/service/api/refused.go`), only for a refusal of the trade (`openRefusal.rule`: size, depth, spread thresholds, offer bounds; a new check in `createPosition` sets it), once per trade, code, request and UTC day, and at most `maxRefusedDealsPerDay` a day (`CreateRefusedDeal`; `deals.refusal_key`). An open `position-manager` does not send ends `refused` in the write that fails it: `UpdatePosition` gives that reason to a failing write with a `not_sent` event and no `rollback`, so never record `not_sent` for something that was sent. A refused deal is counted and named in a report and is in no other figure (`dealtrace.Refused`).
- A deal that has not entered is `proposed` or `armed` (`DealState.Waiting`): it has no position, and is written only by conditional statements (`CancelDeal`, `ExpireDeal`, `EnterArmedDeal`), so that a cancel, an expiry and an entry cannot more than one happen. Whatever enters such a deal changes its state in the same transaction that makes its position. Its events go with `AppendEventsOfDeals`. Nothing makes a proposed one yet, and `origin = strategy:<name>` is reserved for #157.
- A change of a position's status is written with the event that explains it: `UpdatePosition(ctx, p, events...)` is one statement, so the row, the deal's state and the events are stored together or not at all, in one round trip. The state is derived from the status; nothing sets it on a path of its own. Only what changes no position column is appended with `AppendDealEvents` (a feed hold or release, recorded on each change and not on each check; what startup learns of an unknown order; a request the API passed on; an operator's exit snapshot).
- Make events with `internal/pkg/dealevent`, never by hand: it redacts URLs, drops NULs and keeps each payload under the database's cap, so that an event cannot fail the position write it goes with.
- No close waits on a snapshot and no close reads a book. The operator close reads its exit snapshot after `position-manager` has been asked.
- A new order path, or a new write that changes a status, names its events in `orderPaths[].traced` (`order_guard_test.go`), which runs every path under every mode, the kill switch and a stale feed. `position-manager`'s tests fail on any change of status written with no event.
- `make bench-gate` (CI) holds the cost of an event on a position write under 1 ms.
- Deals are read with `ReadDeal`/`ReadDeals` (issues #211, #212): one repeatable-read, read-only transaction, always by user. `internal/pkg/dealtrace` assembles one deal and defines every per-deal figure; `internal/pkg/dealreport` only groups and adds them up, so that `deals show` and `deals report` cannot disagree. A figure the rows do not give is null with its reason, never a zero or an estimate, and the P&L is `position_pnl`'s, not recomputed. A new event kind that a figure reads goes in `dealtrace.EventKinds`, which is all a report reads.

### Execution log

Every decision of an entry or exit order is recorded in the execution log (`internal/pkg/execlog`, issue #362), so that a job can tell what worked without anyone measuring by hand. A later feature that decides to trade logs the same way:

- **One writer.** Records are written by `execlog.Log` alone, from `position-manager`. It goes to the process's log and to a file a day in `trader.execution_log_dir` (`TRADER_EXECUTION_LOG_DIR`, a volume in a release), kept a year. It never fails or holds up a caller.
- **It explains, it does not record.** Orders, fills and the deal's timeline stay in Postgres as what happened; nothing reads the log to decide anything.
- **Joinable:** deal, position, work order, chunk, venues, symbol, and an order's client order ID, on every record.
- **Stable:** field names and `SchemaVersion` are a contract, amounts are decimal strings, an unknown figure is null, times UTC. A field added, removed, renamed or given a new meaning bumps the version (`TestSchemaIsPinned`, `TestEverySampleSetsEveryField`).
- **Bounded:** on a change, plus one summary a period while an order waits, never one a quote.
- **Safe:** no key, balance, account, credential or venue error text; a code of ours says why.

In `dry_run` nothing is sent, and the decisions are logged all the same.

### Armed entry

`POST /v1/deals` with `enter: "when"` arms a deal that `position-manager` opens by itself (issue #216). `internal/service/position-manager/armed.go` says what the evaluator does and does not do, `armed_evaluator.go` what wakes it; `internal/service/api/armed.go` what an arm must state. It evaluates a deal when its pair's offer is written or removed, and still ticks every 2 s (issue #252, task 6 of #240). It is the one automatic path that opens, real money:

- Its guard path is `armed_entry`, off by default, and only the owner decides to switch it on. An armed deal states a minimum edge, a max impact and an expiry of at most 24 h.
- What would keep the open from being sent holds the deal, armed, and is never a reason to end it: the guard (`Guard.Precheck`, which approves nothing), the feed gate, thin books, venue limits. Only a claim spends a deal, and a claimed one is never armed or sent again. In `dry_run` it holds too.
- The evaluator only reads. The claim and the open are the executor goroutine's, so that approvals of opens stay one at a time.
- Nothing kept in memory decides anything: a restart evaluates every armed deal from the database.
- An offer message only causes a look. The evaluator subscribes to the pair channel (`rediskey.ArbitragePairPubSub`) of each armed deal, and on a message of it reads the offer from the store, as the tick does, and checks the deal with `Trader.checkDeal`: the one function the tick calls. A removal is a message too: it finds no offer, and the deal waits; nothing ends a deal but its expiry and an operator. An evaluation of one deal is at most once per `arbitrage_worker.min_symbol_interval` (a message that comes sooner is read when the interval is over).
- A message does not ask again of a deal that something holds. A held deal is left for `armedHoldBackoff` and is asked again by the tick, not by every offer, so that an offer that meets the bounds does not read both venues' books on every message. A deal handed to the executor is no longer watched until the tick lists it again, so no offer hands a deal over twice.
- The tick stays: it lists the armed deals, rebuilds the watched set and the subscription (before it reads the offers, so that none written between is missed), and does what no message does: ends the expired deal of a pair that writes no offer, evaluates a deal armed since the last tick, asks again of a deal whose hold is over, makes up for a message that was missed, and, after a restart, watches nothing until it has run once. What is watched is a copy of the database's list, so a deal cancelled since may be handed over; the executor's claim is one conditional statement and enters nothing.
- A new way to evaluate an armed deal goes through `checkDeal` and gets a row in `orderPaths` (`order_guard_test.go`): "armed entry on an offer" is one.
- A check on an open that the API makes in `createPosition` needs its twin in `whyNotEnter`, or an armed deal will open what an operator could not. The offer bounds are one function for both (`domain.DealBounds.Shortfall`).

### Entry and exit by rules (work orders, issue #362)

A deal can be entered, and exited, by rules on funding and spread, in chunks. A work order (`work_orders`, one active per position) holds its terms and its progress; `internal/service/position-manager/work.go` says what runs it. It opens and closes with nobody asking, real money:

- **Two paths, both off by default, and only the owner turns them on.** An entry chunk is `armed_entry` (`ORDER_GUARD_ARMED_ENTRY`); every order that exits by a rule, a stop-loss or a max hold is `exit_order` (`ORDER_GUARD_EXIT_ORDER`), which only reduces, so that neither the kill switch nor a cap holds it back.
- **The evaluator only reads; the executor sends.** The evaluator wakes on a tick and on a quote of a watched leg and hands over an order once a rule has held for `confirm_for`. The executor, the one goroutine that sends orders, asks everything again at the size of the chunk, claims the chunk with one conditional write and sends it. A claimed chunk is never sent again: a restart counts what it filled, cuts back unequal legs, and ends an interrupted entry.
- **A figure is worked out once**, in `internal/pkg/rulefigures`, which the API shows and `position-manager` acts on, so that they cannot differ. A figure that cannot be told never satisfies a condition.
- **An exit chunk reads the books** when its rule compares the spread, to judge it at the chunk's size: the one close that does (see "Max impact of an open"). A stop-loss, a max hold and an operator's close read none.
- **Whatever closes the position ends its order**, in the write that closes it (`updateWithEventsSQL`), with the close reason; while it is closing the entry stops and the exit rules stay. A new write that closes a position goes through `UpdatePosition`.
- A rules deal states no minimum edge. An evaluator that knows only edges must never enter one: `ListArmedDeals` leaves out a deal with a work order.
- Every decision is in the execution log, and what the rules did is in the deal (`dealtrace`, `deals show`). `e2e-private`'s `rules` suite rebuilds each order from the log alone, so a new way to send or end records it.
- A new way to send by rules gets a row in `orderPaths` (`order_guard_test.go`) and events in the timeline. A new figure or comparison is added to `domain.Rule`, `rulefigures`, the CLI's parser and both wire types together.

### Messages of an entry or exit by rules (issue #371)

What a work order does is told in the user's inbox, in two ways. It only tells: no order waits for a message, is held by one or fails because of one, and neither the evaluator nor the executor reads what was told.

- **What happened** is made by `notifier` from the deal events (`notify.FromEvents`), like the rest of the inbox. `work_ended` carries `domain.WorkSummary` (what filled, at which spread and funding, which rule sent it), and so does the `closed` event when an exit's own close ended the position. Whatever ends a work order or closes a position for one puts the summary there. A cancel before anything was sent is told of a deal with rules alone (`NotifiableEvent.HasRules`).
- **What has not happened** is told by `position-manager`'s rule watcher (`work_watcher.go`), every 5 s: a rule is close, a hold has lasted, a stop-loss or max hold has not closed, the rules cannot be judged. `internal/pkg/rulewatch` decides what is news and has the rules; `internal/pkg/notify/work.go` says it. The watcher holds no exchange client, guard or executor, and must not get one.
- A message is stored with what is remembered of the order (`work_order_watch`) in one transaction (`SaveWorkWatch`), so that a restart repeats nothing. Its dedupe key counts the tellings, and a count is never reset: the inbox drops a key it has.
- A hold is what `holdWork` last recorded in memory, seen again each time the executor finds it, and is told while a rule still holds. A new way to keep an order from sending calls `holdWork` with a reason code, and a reason that will not pass with the market goes in `rulewatch.Stuck` with its words in `notify`. A reason's detail can hold a figure of the account: it goes in a message's `detail` alone.
- **Close warnings are off until a user sets a distance** (`rule_warning_distances`, `GET`/`PUT /v1/rule-warnings`, `gembo notifications rule-warnings`). A rule is judged on the figures at the best prices, not the books: a warning reads none.
- `e2e-private` runs no `notifier` and checks no message.

### Spread monitor

`position-manager`'s spread monitor closes a spread position on its target, stop-loss or max hold (`internal/service/position-manager/spread_monitor.go` says what wakes it). It evaluates a position when a leg gets a quote, and still polls every 2 s (issue #251, task 5 of #240). It is an automatic path that closes, real money:

- A quote only causes a look. The monitor subscribes to the per-symbol ticker channel (`rediskey.TickerSymbolPubSub`) of each leg of the positions it watches, and on a message reads both quotes from the store and judges them with `evaluateSpreadPosition`: the one function the poll calls, with `domain.ExitSpreadPct` and the quote quality policy. A position that cannot be judged is left open and warned about. Exits read tickers, never opportunities, so a close never depends on `arbitrage-worker`.
- At most one evaluation of a position per `arbitrage_worker.min_symbol_interval` (default 100 ms; one key for both). A quote that comes sooner is read when the interval is over, so the one that crosses a threshold is never left to the poll. A close that was asked for and not requested (the feed gate, the guard, a size change) is asked for again by the poll, not by every quote, so a hold that lasts costs what it did before.
- The poll stays: for max hold, which no quote changes, for the warnings, and as the backstop of everything above. It rebuilds what is watched from the database each time, so a position the monitor was never told of is watched, one that closed unheard is dropped, and a subscription that failed is made again. The executor tells the monitor of a position it opened or closed (`Trader.noteSpreadPosition`), so that the subscriptions change at once; a note that is lost costs at most one poll.
- Nothing in memory decides a close. What is watched is a copy of the database's list, a restart watches nothing until its first poll, and `triggerClose` reads the position as it is now before it marks it closing. The feed gate, the guard and the executor (one request at a time) are unchanged, and a position is marked closing under a lock and only if it is open, so that no number of quotes asks for a second close.
- A new way to start a close from quotes goes through `triggerClose`, and gets a row in `orderPaths` with `streamFed: true` (`order_guard_test.go`): "spread monitor on a quote" is one.

### Order guard

Every order and margin call passes `internal/pkg/orderguard` before anything is sent (issue #66); its package doc says what each rule does and what the caps measure.

- `position-manager` is the one process that sends them. The API validates and signals it.
- A private client comes from `exchanges.NewPrivateExchangeFromCredential`, which puts the guard around it. A process that only reads passes a nil guard. Do not build a private adapter anywhere else.
- Say what sends a call with `orderguard.WithPath`. A new automatic path gets its own `Path` and switch, off by default. A call that names no path is refused.
- Anything that opens or increases exposure asks `Guard.Approve` for every leg it is about to send, in one request and before the first is sent, so that a pair goes whole or not at all. The request names the user whose it is (`Request.UserID`), whose pause refuses it ("Pause of trading" below). A reduce-only close asks `AllowReduce` first for the same reason. Neither the kill switch, a pause nor a cap ever holds back a close.
- A refusal is not a venue's failure: record it on the position and leave the position as the venue has it.
- **A user reads every refusal**, in the reply, on the position, in the deal's timeline and in their inbox, and the caps are the platform's. So a refusal never quotes a figure counted over all users (the day's loss, the venue's notional, the number of positions, another's unpriced symbol): it says which cap, and the figures go to the log (`Guard.logPlatformCap`) and to staff (`internal/pkg/guardusage`, `GET /v1/order-guard` of the admin API). A new rule judged on more than the request does the same.
- A new order path gets a row in `orderPaths` (`internal/service/position-manager/order_guard_test.go`), which runs it under every mode, the kill switch and its switches.
- A missing cap refuses; it never means "no limit".

### Pause of trading (issue #398)

Each user can pause their own trading (`trading_pauses`; `GET`, `POST`, `DELETE /v1/trading/pause`; `gembo trading pause|resume|status`). It touches nobody else, and it is apart from the kill switch, which holds everyone: neither one's resume ends the other.

- **The guard enforces it** (`orderguard.RuleTradingPaused`), in `Approve` and `Precheck`, so it holds on every path that opens or adds: an open, each portion of a stepped one, an increase, an armed entry, an entry by rules and putting a leg back. A pause that cannot be read, or a request that names no user, refuses. `AllowReduce` and `ApproveTopUp` do not read it: closing, reducing, stop-losses, exit rules and added margin go on. An order already sent can still fill.
- **Waiting trades are held, not cancelled.** They still expire, and can open after a resume; the reply counts them.
- **The API refuses at once** an open, an arm (with rules or without) and an increase, 409 `trading_paused`, and the preflight says the same. No deal is kept of it: it is the user's own state and no refusal of the trade. A new route that opens or adds calls `refusePaused`.
- Pausing always works from a browser session; resuming is behind the browser order switch, since it can let orders go.
- The screens are a later part of #398. Moves between wallets keep their own pause ("Moves inside a venue").

### Browser order switch (issue #396)

A browser session may send or arm orders only with `server.browser_trading` (`GEMBO_BROWSER_TRADING`) on. It is off by default and only the owner turns it on. `internal/service/api/browser_switch.go` has it:

- Off, the API answers 403 `browser_trading_off`, before it reads the request, to a request that came with the session cookie for: `POST /v1/positions` and `POST /v1/deals`, close, change size, add margin, `POST` and `PUT /v1/work-orders`, `PUT .../margin/auto` and `.../margin/close`, and `DELETE /v1/trading/pause`. A bearer token, which `gembo` signs in with, is not held to it.
- Halt, pausing your own trading, previews and simulations, cancelling a deal or rules, deleting a pending position and switching a protection off stay.
- A new route that changes something is registered with `trading` in `routes.go`, or named with why not in `writesOutsideTheSwitch` (`browser_switch_test.go`), which fails on a route in neither.
- The session reply says what the session may do and why not (`permissions`). The app shows that, and the API's reason for any refusal; it decides nothing.
- It only refuses: with it on, every check, the order guard and `position-manager` are as they are without it. Moving money (issue #384) is not behind it; its switch is a later task of #390.

### Client order IDs

Every order carries a client order ID, and the order is stored with it before it is sent (issue #67). A call that fails after the venue accepted the order leaves Gembo with no venue ID, so the order is asked for by the client ID instead. `internal/service/position-manager/orders.go` has the state machine; `internal/pkg/clientorder` has the ID and each venue's format.

- The ID is derived from position, leg, action and step (`clientorder.ID`), never random, and fits every venue (32 characters, letters and digits). A new venue gets its row in `clientorder`'s formats and a format test.
- Send an order only through `Trader.sendOrder` or `sendRecorded`, which store the `orders` row first, send, and resolve a failed call. A new order path does not call `CreateMarketOrder` or `CloseMarketOrder` itself.
- A failed call is a refusal (`base.ErrOrderRejected`, `base.ErrPositionAlreadyClosed`, or the guard) only when the venue said so. A timeout, a reply that does not parse, a reply with no order ID and a duplicate ID are all unknown: look the order up, retry the lookup, and never resend an order that opens or increases exposure (its guard approval is spent). A reduce-only close is resent once, with the same ID.
- When the venue cannot be asked, the error wraps `base.ErrOrderUnknown`: leave the position as it is and let startup reconciliation (`resolveOrders`) ask again. Do not roll back, retry or fail the position on it.
- An order that changes an open position's size is stored `unapplied` and marked applied in the write that puts its fills on the position (`ApplyFills`), so that a process that stops between the two finds it. A new path that sends one does both. A rebalance first adds what is unapplied (`settleOrders`) and sends nothing while an order's result is unknown, and it never takes the other leg below what the changed leg holds (issue #368).
- What an order filled goes on the position when the venue says the order ended, whether or not its leg went through (issue #369). One whose result is unknown is counted only once the venue says what it did.
- A write that moved no contracts writes only what it has to say (`noteOnPosition`), never the position as it was read: a close asked for meanwhile must stand (issue #370).
- `base.OrderError` classifies the call; a venue's duplicate-ID code goes in its adapter (`duplicateCode`). Check the duplicate before `isPositionAlreadyClosed`: Bybit and OKX type both as `InvalidOrder`.
- Each venue's `FetchOrderByClientID` returns `base.ErrOrderNotFound` only when the venue says it has no such order; a lookup that failed is not that.

### Fills and P&L

`position-manager` records the venue trades behind each position and stores its P&L; the API serves it (issue #69). `internal/pkg/pnl` computes it; its package doc has the rules and what it cannot see.

- P&L comes from the venue's trades, never from what an order reply said: a Binance futures order states no fee.
- Every order that is sent gets an `orders` row holding the venue's order ID, or its fills are never collected.
- Nothing is estimated: a missing fill or a fee with no recorded price makes the report incomplete and is named in its issues.

`position-manager` also reads each venue's own ledger (Bybit's transaction log, Binance's and Aster's income, OKX's bills) and records each account's equity, and the API compares the two with the P&L (issue #70). `internal/pkg/reconcile` does the comparing and its package doc has the rules.

- A ledger row is stored once per account; a ledger is claimed as read for a span only when every page of it came back, so a comparison over a span that was not read says so instead of treating a missing row as zero.
- A row that matches no position is shown as unowned, never dropped: the balance moved by it. One that is a deposit, withdrawal or transfer the venue lists is shown as `moved` instead (`movements.go`), each movement for one row at most. It changes no verdict.
- A new venue's ledger reader needs a recorded reply file, a canned-reply test for each call and a `reconciletest.Run` test beside the others in its package.

### Accounts, keys and wallets (issue #374)

Phase 1 of #344: Gembo shows each account at a venue, what its keys may do, what every wallet holds, by which networks a coin can go, and what moved. **It moves no money**, and nothing here may. Phase 2 (below) plans and follows the moves the operator makes by hand, under the same rule. Only phase 3 ("Moves inside a venue") moves money, and nothing leaves a venue: a withdrawal is a later phase, with a decision of the owner's.

- **An account is not its key.** `venue_accounts` is one row per user, venue and the venue's own id (`venue_uid`), and a credential points to it. The id is account data: never in a log, an error or a check, and the API serves its last four characters. A key of another account is refused in place of a stored one (`checkReplacedKey`, `internal/service/api/venue_accounts.go`), because positions and the ledger refer to the credential. `same_account` is the operator's word for a venue that cannot tell, and never overrides one that does.
- **A read-only key is in a table of its own** (`venue_account_keys`), which no trading process reads. It is stored only when the venue says it can neither trade, move nor withdraw; a permission the venue does not state refuses it. Never let one reach `NewPrivateExchangeFromCredential`.
- **Reads go through `exchanges.NewAccountReader`**, which hides the adapter, so that whoever holds one can send nothing. Its interface, `base.AccountReader`, has no call that changes anything at a venue, and must not get one: `Addresses` does not even make the venue create an address.
- **Unknown is never zero.** A wallet that was not read has a problem and no amounts, is in no total, and the reply says `complete: false` and what is missing. A permission, a fee or a minimum that is not stated is null. A period of movements counts as read only when every page of it came back (`venue_movement_spans`); a gap stays a gap.
- **A network is known by its name at the venue, and a coin on it by more than its name** (`internal/pkg/networks`, issue #382): USDT and USDC by the issuer's contract in the table (a row is added only with the contract from the issuer's own list), a network's own coin only when the venue states no contract, and any other coin only when the contracts two venues state are one. One that is not matched is never a route, and its address is marked.
- **A coin's deposit address is read when it is needed.** `account-data-collector` reads USDT, USDC, the coins an account holds (20 at most) and those a user asked about (`store.WalletStore.WantCoin`), a few networks at a time, so that a long read holds no balance back.
- What can be done with an account, or why not, is `venueaccounts.Capabilities` alone. A client shows it and works nothing out.
- `account-data-collector` reads it all (`wallets.go`) with clients, goroutines and a request budget per venue of its own (`walletBudgets`), so that nothing it does can hold up the position feed. Keep it apart.
- A venue is covered by implementing `base.AccountReader`, with canned replies for each call, and is listed in `venueaccounts.Covered`. `private-smoke` and the private integration tests then read it (`internal/exchanges/base/accountcheck`). WhiteBIT is not covered: its API states neither whose a key is nor what it may do.
- The browser has no screen for it yet (task 9 of #344).

### Activity list (issue #344)

`GET /v1/wallets/activity` (`gembo wallets history`) is everything that changed the accounts' balances: every move, and each day's trading of each account. It is made on each request from the stored movements and ledger rows by `internal/pkg/activity`, whose package doc has the rules; it asks no venue, and nothing decides anything from it.

- **A join is never a guess.** A withdrawal and a deposit, or the two sides of a transfer between accounts, are one row only when they fit each other and nothing else. Where more than one fits, none is joined and each names the others. Without a shared transaction id, transfer id or destination address nothing is joined. A new venue whose records fit in another way gets its rule there, with a row in `activity_test.go`.
- **A ledger row that is a listed move is that move's**, not trading's (`reconcile.SplitMoved`), and two keys of one account read one ledger, whose rows count once. A balance change that no move explains is `other`, apart from the trading result.
- **Unknown is never zero.** The value counts USDT and USDC one to one and is null for any other coin, a fee no venue states is null, and `gaps` names every account, kind and period that was not read whole.
- Where a move came from is `origin`: `exchange`, unless it is a step of a followed transfer, whose origin and `transfer_id` the row then has; whatever sends a move adds its own. What it was for (`venue_movements.purpose`) is the one thing a user writes, on every side of the row, and reading a movement again leaves it.
- A list asks for 30 days unless it says from when, and for 366 at most: it reads every ledger row of its days.
- A ledger row is deleted with its credential (issue #70), so the trading rows of a removed key go with it.

### Transfers and rebalance (issue #382)

Phase 2 of #344. An operator plans a move (`GET /v1/transfers/plan`), makes it at the venues, and Gembo follows it until it arrives; and a user sets what share of a coin each venue should hold, and is told what would fix a drift. **Nothing here sends anything to a venue or asks one anything:** all of it is worked out from what `account-data-collector` stored. A move Gembo sends is one of these transfers with a `send`, under the rules of "Moves inside a venue".

- **A plan is all or nothing** (`internal/pkg/moveplan`). A balance that is not known, a wallet read too long ago, a free amount that is not stated, or no verified network gives no plan and says why. A move the operator declares (`Declared`) is followed whatever the balances say by now, since it may have left already, and what is wrong with its route is a note.
- **A match is never a guess** (`internal/pkg/tracking`). A venue's record is a transfer's only when account, kind, coin, amount, time and whatever address or transaction id it states fit, and nothing else does; more than one is `candidates`, taken by none until the operator names one (`POST /v1/transfers/{id}/match`). Of two transfers on the same terms the older takes it, since it makes no difference. A record is one transfer's. `confirm` is the operator's word, for a venue that lists no arrival, and is shown as such (`proof`).
- **One function follows** (`tracking.Follow`), which the API runs when it serves a transfer and `account-data-collector` every minute. It changes transfers under the user's lock (`store.TransferStore.ChangeTransfers`); every change of one goes through it.
- **A venue's need is one figure** (`internal/pkg/marginneed`): the margin of the positions held, what is left of entry orders and armed deals, and the buffer. A need that cannot be told is unknown, never zero. What a new kind of commitment holds of an account is added there.
- **A rebalance suggests and never moves** (`internal/pkg/rebalance`; its package doc has the rules). It suggests nothing for a coin while a targeted venue's wallet or need is unknown, and never a move that takes a venue below its need. It opens nothing: each move is one the operator may plan.
- Transfers and settings are each user's: every read and write names the user.
- The browser has no screen for them yet (task 13 of #344).

### Moves inside a venue (issue #384)

Phase 3 of #344. Gembo moves a coin between the wallets of an account, and between a master account and its sub-accounts, at **Binance, Bybit and OKX**. **It moves real money**, and nothing leaves a venue: no code here withdraws, and `base.InternalMover` has no call that could.

- **`wallet-manager` is the one process that sends**, and the one that can open a transfer key (`internal/service/wallet-manager`). The API plans, shows and records a user's confirmation (`/v1/moves`); it holds no key that moves money and calls no venue that could. The database is the queue: no Redis, no port.
- **A transfer key is its own key**, never the trading or a read-only one, and is refused as a trading key too (the API keeps a hash of the API key to tell). It is stored only when the venue says it cannot withdraw and, except on OKX, cannot trade, spot included; one the venue says can move nothing is refused. It is kept in a table no trading process reads (`venue_transfer_keys`), sealed to a public key (`internal/pkg/transferkey`). Only `wallet-manager` imports `transferkey/unseal` and holds `TRANSFER_KEYS_PRIVATE_KEY_BASE64`; `startup.Check` refuses it in the API, and tests hold both. An account that money is moved from is one user's.
- **A move is sent only when all of these say so**: the transfer guard (`internal/pkg/transferguard`: `off` by default, only the owner turns it `live` with `internal_moves`), the user may move money (`users.can_move_funds`, set by the operator with `create-user`), a platform ceiling of the coin for this `GEMBO_ENV` and the user's own limits (one move, a day, a destination a day, under way; **a missing figure refuses**), no kill switch, no pause of the user's, and a confirmation not older than 15 minutes. All are asked again before every call but the ceilings and limits, which are of the whole move: they are asked, and its amount counted, when a call is claimed and nothing of the move has left or may have, so that a limit does not stop a move half way. `dry_run` sends nothing.
- **A call is never sent twice.** It is claimed under the user's lock, with the caps, approved by the guard for that very move, and sent once. A lost answer, a crash or a timeout is asked about (`FindMove`), and stays `unknown` when the venue does not tell; only the operator's word (`transfers resolve`) makes it planned again, with the same client id. A call the venue refused is another one, with another id, when the move is continued. A refusal is only what `base.MoveError` says is one.
- **Money leaves a trading wallet only by the account's own key**, and only what keeps the account's need (`marginneed`, with the buffer) there, from a read made just before. A need that cannot be told refuses; `wallet-manager` has no price, so margin that only a price tells is unknown. A wallet with something on it being done (`AccountsBusy`) waits.
- **Who sends** is `moves.Sender`: a wallet step uses the account's own key; between master and sub the least powerful one the venue takes, so Binance the master's alone. A sub-account the master's key names is checked against the master's list first. The API and `wallet-manager` answer from one package (`internal/pkg/moves`), and a confirmation names the digest of the calls it was shown.
- A move to two sub-accounts is two calls through the master. One that stops half way says where the money is (`transfers show`) and is continued.
- The status of a sent transfer comes from its calls, never from a venue's records; `tracking` only links those records to it, for the activity list. What a person says of a transfer made by hand (`match`, `confirm`) is refused for it.
- Every call of a move is in the transfer (`send.steps` and `send.events`) and in the user's inbox when it is done, stopped, failed or unknown.
- A change to what moves money is accepted only with canned replies for each call, the crash tests of `manager_test.go` against a venue that loses replies, and, on a real venue, `make test-private-moves`, which the owner runs. A new venue gets `base.InternalMover` and a row in `exchanges.MoveVenues` and `venueaccounts.Movers` (a test holds them equal).
- The browser has no screen for it (task 19 of #344).

### Liquidations

The position feed says only that contracts are gone. Whether the venue took them (a liquidation or an auto-deleveraging) is read from its trades, after the fact, by a client that can send nothing: no order waits for it or is decided by it (issue #221). `internal/service/position-manager/liquidation.go` has when it looks and what it cannot see.

- `FetchTrades` asked for every trade of a symbol returns the venue's own orders too and marks them (`base.Trade.Forced`). Bybit: `execType` `BustTrade`/`AdlTrade` (CCXT asks for `Trade` only, so each is a request of its own) and `createType` `CreateByLiq`. OKX: the fill's `subType` 100-107 and 125-128. Binance: the trade list does not say, so `/fapi/v1/forceOrders` is read beside it. Aster: the same, at `/fapi/v3/forceOrders` (not yet seen on a real account). Hyperliquid: the fill carries `liquidation`, on both of its sides, so it counts only when `liquidatedUser` is the account. A new private venue marks them too.
- A real liquidation of each of the three was read on 2026-12-17 (DOGE on throwaway positions, 50x or 75x), and `TestRecordedLiquidation` in each adapter reads its recorded replies. Bybit lists it only under `execType=BustTrade`, with `createType` `CreateByTakeOver_PassThrough` and no `orderLinkId`; OKX's fill has `subType` 106 and the order `category` full_liquidation; Binance's is a reduce-only IOC limit named `autoclose-...` in `forceOrders`, and its trade has a fee of 0. An auto-deleveraging cannot be provoked and has not been seen: its values (`AdlTrade`, `subType` 125-128, `autoCloseType=ADL`) are the venues' documented ones.
- `positions.liquidations` is written by `RecordLiquidation` alone. A leg taken whole makes the close reason `liquidated`, which the store applies in SQL, so a writer holding an older copy cannot undo it.

### Margin transfers (issue #352)

Adding margin to a leg is a tracked action, sent only by `position-manager` (`internal/service/position-manager/margin_transfer.go`). It is asked for by an operator, or, for a position that opted in and while its path is on, made by itself (below).

- A transfer is stored (`margin_transfers`) before it is sent, claimed `requested` to `sending` by a conditional update, and sent once. **It is never sent again**: a restart looks for one that was being sent and leaves it `unknown` when the venue does not show it.
- What the call answered is not taken for what the venue did. `done` is a fresh read of the position showing the margin (`marginrisk.Added`, which never takes a move of the price for a transfer); `failed` is a venue's refusal (`base.IsRefusal`), the guard's, or a call that never left; anything else is `unknown`. A venue's `TransferIsolatedMargin` wraps what fails before the request is sent in `base.ErrNotSent`.
- After an `unknown` transfer the API takes another on that leg only when the request names it (`after_unknown`).
- Margin requests have their own lane, so none waits behind an open or a close. The lane writes the position's error message and no other column: a close or a size change asked for meanwhile stands. Keep it so.
- The API refuses a negative amount and a leg on cross margin.
- The amount for a distance, and what an amount is expected to do, are `marginrisk.Needed` and `After`, served by `GET .../margin/preview`. The API does that arithmetic; a client shows it and sends the amount it was given.
- How far a leg is from liquidation is `marginrisk.Judge`, served by the position list and show routes (`long_risk`, `short_risk`), never stored and never worked out by a client. A leg it cannot judge has no distance and says why: never show or treat one as safe. It informs the operator, who is also warned (below); nothing acts on it.

### Liquidation warnings (issue #360)

`position-manager`'s risk watcher (`risk_watcher.go`) judges every held leg of the open and partly open positions every 5 s with `marginrisk.Judge` and puts what is news in the user's inbox. `internal/pkg/riskwatch` decides what is news and has the rules: once per level (warn, urgent, half of urgent), clear after 5 minutes at a tenth above warn, unknown after 2 minutes, levels smaller in proportion above 2x.

- **It only warns.** The watcher holds no exchange client, guard or executor, so it can send no order and move no margin, and nothing waits for it. The one automatic action on a distance is margin top-up (below), which is another goroutine with its own `Path`; any other would be a new path, with its own switch and owner's decision.
- What was told of a leg (`position_risk_watch`) is stored in one transaction with the notifications (`SaveLegWatch`), so that a restart repeats nothing and a warning that was not stored is not taken as told.
- A leg that cannot be judged is told as such, never taken for one that is clear. The one exception to telling is a long leg at 1x on its own margin, which has no liquidation price to state.
- The levels are each user's (`liquidation_levels`, `GET`/`PUT /v1/liquidation-warnings`, `gembo notifications liquidation-warnings`), 30 % and 15 % with none set. Only distances are warned about: no figure predicts a liquidation, since the phase before found such rules right 17 to 51 % of the time (issue #352).

### Automatic margin top-up (issue #377)

`position-manager`'s topper (`topup.go`) adds isolated margin by itself to a leg that is under its position's trigger distance, to put it back to the target. It moves real money, and three things must all say so:

- **Its guard path is `margin_topup` (`ORDER_GUARD_MARGIN_TOPUP`), off by default, and only the owner turns it on.** The position's user opts it in (`margin_topups`, `GET`/`PUT`/`DELETE /v1/positions/{id}/margin/auto`, `gembo positions auto-margin`). And the guard's four top-up caps are set: of one transfer, of a leg and of an account in a UTC day, and the free balance left (`order_guard.caps.<env>.margin_topup`). A missing one refuses a top-up and **nothing else**: they are not in `MissingCaps`. `ci` has small ones and `prod` no profile, so it tops nothing up.
- A transfer goes only with an approval (`Guard.ApproveTopUp`, spent by `TransferIsolatedMargin` on that path), and through the same store, lane and send as an operator's (`sendTransfer`), marked `source = auto`. **It is never sent again.**
- The kill switch does not hold it: adding margin lowers the risk of exposure that is there. `dry_run` sends nothing.

What it does:

- A quote and the stored liquidation price only raise a candidate; a fresh read of the venue's position and balance decides the need and the amount, so a stale feed does not hold it. A leg that cannot be judged is given nothing.
- The amount is the smallest of what the target needs (`marginrisk.Needed`), the transfer cap, what is left of the leg's and account's day, and the free balance less the reserve; `internal/pkg/margintopup` has the arithmetic, the waits (30 s after a done one; 5 minutes doubling to an hour after a failed one) and what is remembered.
- One at a time per account; a position opening, closing or changing size is left alone, and so is a leg with a transfer in flight. A transfer that may or may not have been made holds its leg until the user opts in again, naming it.
- A leg that needs margin and gets none is told once per reason per episode (`margin.blocked`), and a transfer that was made is told (`margin.added`); both come from deal events. The day's caps are summed from `margin_transfers` of source `auto` that did not fail, so a restart forgets nothing.
- Running it on a venue is the owner's (`e2e-private`'s `topup` suite, which runs only when named).

### Closing before a liquidation (issue #379)

`position-manager`'s closer (`margin_close.go`) closes a position by itself before a venue takes one of its legs. It sends real orders, so two things must both say so:

- **Its guard path is `margin_close` (`ORDER_GUARD_MARGIN_CLOSE`), off by default, and only the owner turns it on.** The position's user opts it in (`margin_closes`, `GET`/`PUT`/`DELETE /v1/positions/{id}/margin/close`, `gembo positions margin-close`), apart from automatic top-up; with both, the level that closes is under the trigger that adds margin, and both `PUT`s hold to it.
- It only reduces, so neither the kill switch nor a cap holds it back. The guard `off` or in `dry_run` does.

What it does, every 2 seconds:

- A stored figure and a quote only raise a candidate; a fresh read of the venue decides (`internal/pkg/marginclose`). A figure that is not known never closes anything. The venue's mark alone closes at once; a quote alone has to stay past the level for 3 s. It does not wait for the position feed.
- **It never closes one leg by itself.** The other leg is read too; unread, or empty at the venue or on the record, nothing is sent and the user is told.
- The position is marked closing under the reason `liquidation_risk` and the close is the one any request makes (`executeClose`, under `PathMarginClose`, also after a restart). The executor takes it before anything not started, **also between the portions of a stepped open**, which goes on afterwards (`closeUrgent`). A new loop in the executor that sends several orders calls it between them.
- A close that failed is not sent again, and a margin transfer under way on the leg is waited for at most 20 s.
- Why a due position was not closed is told once for each reason of an episode (`margin.close_blocked`, critical), from `margin_close_blocked` deal events. The close itself is in the execution log (`margin_close`, and its two orders) and the timeline.
- Running it on a venue is the owner's (`e2e-private`'s `margin_close` suite, which runs only when named).

### Notifications (issue #356)

Each user's inbox is the `notifications` table: what happened to them, kept in Postgres (design in #350). `internal/pkg/notify` says what a message holds. `notifier` reads the deal events every second, stores what they make, numbers every notification and removes those a year old; one pass is one transaction, so it can be killed at any moment.

- A title, a body and the data may be shown or sent anywhere: venues, symbols, ids and the figures the message is about. Never a key, an account's name or id, an email, a balance or a venue's error text. Such a text goes in `detail`, redacted, which never leaves the inbox.
- What happens to a position is told from its deal events, in `notify.FromEvents`: no order path raises a notification, and none waits for one or fails because of one. A new event kind that a user should hear of gets its case there and a row in `events_test.go`.
- A leg that a venue holds less of than Gembo records is written as `leg_lost` by the position reactor (`legLost`, `reactor.go`), with the write it makes of the position anyway, once for what is left. It only records: nothing is sent or held back because of it. An order whose result is unknown can be what took the contracts, so its text says nothing of who did.
- Anything else is raised with `notify.Raise`, or, when the change it reports is a write of the Postgres store, in that transaction, after `notify.Prepare` and in a savepoint that cannot fail the write (`StartHalt` and `EndHalt`, which announce a halt and a resume to every user, are the example).
- A dedupe key is unique per user: raising twice stores one, and a repeating check puts in the key what makes it news again.
- Only a numbered notification is listed. One pass at a time numbers them, so a reader that asks for what is after the last number it saw misses none.
- `deal_events.notified_at` says what was read, not an id cursor: an event can commit after one with a higher id.

What joins the inbox is pushed to the user's destinations (issue #358; `internal/service/notifier/delivery.go`). The webhook is the one kind (`internal/pkg/webhook`); Pushover, Slack and Discord formats, a browser page, Telegram and mobile push are designed in #350 and not built.

- The queue is `notification_deliveries`: a row per notification and destination, added by the transaction that numbers the notification, so none is queued twice or missed. A delivery is claimed, sent outside any transaction and recorded. Delivery is at least once: a sender that dies leaves a claim that runs out, and the message is sent again with the same id. Never make it at most once, and never send inside a transaction.
- A destination has one send under way at a time, `critical` first and then the oldest. A message waiting to be tried again is not overtaken by others of its severity. An answer's `Retry-After` holds the whole destination; 410 switches it off and tells the user through the others; an event more than 24 h old is listed and not pushed.
- A new channel implements `notifier.Sender` and is registered in `cmd/notifier`; it gets only `title`, `body`, `data` and ids, never `detail`, and at a `minimal` destination not even those.
- **A receiver is never an internal address.** `webhook.Policy` judges the address when a destination is added and again at each connect, after the name is resolved, so a name cannot be pointed inward afterwards. Redirects are not followed and a reply's body is not kept. A private receiver is allowed by `notifications.allowed_networks` in the server's configuration alone, never through the API; plain `http` and this machine only in `dev` and `ci`.
- A webhook's address and signing secret are secrets: stored encrypted with `NOTIFICATIONS_ENCRYPTION_KEY_BASE64`, a key of its own, so that `notifier` never holds the key to exchange credentials. The API serves only the host and the last four characters, and no error or log holds the address. `gembo` asks for it without echo and takes it from no argument.

### Private e2e

`cmd/e2e-private` (logic in `internal/e2eprivate`, issue #74) is the one place that sends real orders on purpose, and only on the CI test accounts, only with the order guard's `ci` caps, only when the owner runs it. Read `cmd/e2e-private/README.md` before changing it.

- Everything it asks of Gembo it asks with the built `gembo` binary (`GemboCLI`, issue #119), from the health check and the sign-in to the market data it selects from: `-api`, `-json`, the exit status as the verdict, secrets on stdin, and a config directory of its own. A new step uses a command too, and adds the command to `cli/` if there is none. The stack runs `admin-api` too, and the run halts and resumes through it with the built `gembo-admin`. The API is called directly only for the one open under the kill switch that `gembo` will not ask for, and by the cleanup, which must not depend on the program under test. The driver is tested with the built binary against the real handlers (`TestGemboCLIDriverOfTheE2E...` in `internal/service/api`).
- It sends nothing itself that opens exposure: positions are opened through the API and `position-manager`, so every order passes the guard. What it does at a venue itself (reads, the one leg it closes to test the reactor, the cleanup) is reduce-only and goes through `orderguard.NewCloseOnly`, which cannot open or increase exposure whatever it is asked.
- The `rules` suite (issue #362) enters and exits by rules. No market is made to move: a rule is made to hold or not by its limit, and an order is stopped half way by the leg cap. A change to the work orders is checked against the fake's engine (`rules_world_test.go`), which must behave as `position-manager` does.
- It ends with every account flat, also after a failed step, the deadline or an interrupt, and says so loudly when it cannot (`private-flatten` is the manual way). An account found open at the start fails the run and is not closed, unless `-close-leftovers` says so.
- Its checks read the venue with the account's own key, not only Gembo's records or what `gembo` printed. A suite that is named by flag and cannot run fails; one that is not named is skipped, never counted as a pass.
- The processes under test never see the test accounts' keys: they are stored with `gembo credentials add`, as an operator would.
- A change to it is tested against the fake world in `internal/e2eprivate/world_test.go`, with a test that breaks one thing and expects the step that checks it to fail and the accounts to end flat.

`cmd/liquidation-probe` (issue #221) is the one other place that sends real orders on purpose, and it departs from the rules above in two ways the owner chose: it may run on an account that is not a CI test account (keys in a git-ignored `.env`, see its README), and it holds positions at up to 75x, which no `ci` cap allows, to make a venue liquidate them. It still sends every order through the order guard, with caps of its own (one position, $10 a leg, the leverage asked for), refuses an account holding more than $25 free or any open position, checks the liquidation price is near the entry before it waits, and ends flat or says `NOT FLAT`. Only the owner runs it, and never while a private CI run is going on the same accounts.

### Operator CLI

`cli/cmd/gembo` (logic in `cli/internal/gembocli`, issues #71 and #114, a module of its own: `github.com/zeroclap/gembo/cli`) is a thin client of the API: it has no database, Redis or venue access and sends no order itself, so what it causes passes the API and then the guard. Keep it that way. Its `go.mod` requires nothing from the backend, and no `internal/exchanges`, `internal/store`, `internal/pkg/orderguard`, `internal/service`, CCXT, Redis or Postgres package is in `go list -deps` of the binary; `internal/gembocli/deps_test.go` checks both. It reads the API's replies into types of its own (`internal/gembocli/wire.go`), holding only the fields a command reads, as it reads the guard's JSON with local types; it does not import `internal/domain`. Add a field there with the JSON name and type the backend's `internal/domain` gives it, and a constant with the same value: the backend's `TestGemboCLIWireTypesMatchTheDomain` and `TestGemboCLIWireConstantsMatchTheDomain` (`internal/service/api/gembocli_wire_test.go`) compare them, and fail on a name, a type or a value that differs and on one that has no counterpart. Add a command only with a test against the fake API in `internal/gembocli`; one that reads a route the contract tests do not reach also gets one in `internal/service/api/gembocli_contract_test.go`, which runs the built binary against the real handlers (name it `TestGemboCLI...`, so that CI's uncached run picks it up). With `-json` a command that fails before it has printed anything prints `{"error": {...}}` on stdout, with the API's code and status when it answered (`e2e-private` reads it). A command that looks up one pair's opportunity reads the rows of its symbol (`readRows`, `?symbol=`), never the list of every pair of every venue, which grows with the markets (issue #203): only a command that needs every row (the list, a REF) reads it, and it reads it a page at a time (`eachOpportunity`, `?limit=` and `?after=`, issue #231), so that no reply of any kind is over `maxResponseBytes` and a list of any size can be read. A page is not ranked, so the CLI ranks what it read (`rankRows`), in the order the API gives its list; the backend's `TestGemboCLIRanksAsTheAPIDoes` holds the two together. A new command that needs every row uses `eachOpportunity`; none sends a request for the whole list. Which API a run goes to is decided in one place, `chooseAPI` (`target.go`, issue #113): `-api` (a name or an address), else the current API that `gembo api use` stores; with neither nothing is sent, and no address is assumed. Since that can send an order to production without the operator naming it: a run that takes the current API says so on stderr before it does anything; a command that asks before it sends names the API in the question, and one that changes something names it in its output; a command line printed as a hint is built with `app.command`, so that it keeps the `-api` of the run. No environment variable chooses the API or signs a run in. Its sign-in is `gembo auth login` (issue #108), for a script too (`-password-stdin`), which keeps the API's token per API address (never per name) in a private file in the user's config directory. A password is never read from a flag or the environment, and neither is an exchange key (`credentials add`, issue #130): its key, secret and passphrase are asked for without echo, or read from stdin with `-secrets-stdin`, and appear in no output, error or file. A token is sent only to the API it was issued by, and plain `http` is refused except to this machine. Only `internal/console`, which the two `main`s call, imports a terminal library (to read the password without echo); `internal/gembocli` stays free of it. See `cli/cmd/gembo/README.md`.

**`gembo-admin` is staff's command line** (`cli/cmd/gembo-admin`, issue #401; its README has the rules): what is staff's is done there and nowhere else, so a command that only staff may run goes into `adminProgram` (`program.go`), never into `gemboProgram`. It is the same package as `gembo`, so the client, sign-in and output are one copy, and the rules above hold for both, `deps_test.go` checking the two binaries. Its named APIs and sessions are files of its own (`admin-config.json`, `admin-sessions.json`), so that nothing `gembo` was told to use is read, and `auth login` refuses an address that is not the admin API's before it asks for a password. It has no command of trading. `gembo halt`, `resume`, `flush` and `guard totals` send nothing and name the `gembo-admin` command (`moved.go`); they go after one release.

**Every API route has a `gembo` command and a browser entry point, or a stated reason for each** (issues #123, #141, #272). The routes are the table in `backend/internal/service/api/routes.go`, the one place to register one; the admin API has a table of its own, whose test names each route's `gembo-admin` command. Each client has three lists in `route_coverage_test.go` beside it, and a route is on exactly one of them for each client, so that `make test` fails on a route that is on none of a client's lists or on two, and on a listed route that is no longer registered. A pull request that adds a route:

- **gembo:** adds its command (covered), or puts the route on the pending list and in #123's checklist. A route only the web UI needs goes on the not-counted list instead.
- **Browser:** adds its screen and a browser test in `frontend/e2e` that completes it and checks its outcome, and lists it as covered with the screen and the test (the test must exist: a route is covered when an operator can complete it in the browser, not when a screen calls it); or puts it on the browser's pending list with the issue that will; or puts it on the browser's not-counted list with the reason. A route the browser should not have (a secret it should not hold, an operator's repair that is not a step of a trade) is the third kind, and goes there only once the owner has confirmed it on #270 (`proposedCLIOnly` marks one that is still a proposal). No proposal is open: the owner kept credential entry and P&L recompute in the browser, and halt, resume and flush are staff's, not the browser's (#398, #401). Credential entry is covered by #276. P&L recompute is pending under #283.

`browser_workflows_test.go` accounts for what is not a route (waits, flatten, `-watch`, the `api` commands): every command of the table in `cli/cmd/gembo/README.md` has a row with the task of #270 that gives the browser its path, or the reason it stays with `gembo`, and a row whose command is gone fails. Add a command's row when you add the command; like the CLI's other contract tests, a pull request that changes only `cli/` finds out on main. The rule does not end with #270: the pending list is empty when the last task is done, and stays the place a new route is accounted for.

### Interfaces & constructors

- Define interfaces at the point of use — accept interfaces, return concrete structs
- Exchange interface (`internal/exchanges/base/exchange.go`): `ID()`, `Run()`, `Markets()`, `Tickers()`, `FundingRates()`
- Constructor named `New` (not `NewClient`). Use functional options: `type Option func(*Client)`, `With*` helpers

### Concurrency patterns

- `errgroup` for goroutine lifecycle (`golang.org/x/sync/errgroup`)
- Buffered channels (size 256) for streaming pipelines (`chan domain.Ticker`)
- Context-based cancellation throughout; exponential backoff with `math.Phi` multiplier
- Structured logging via `log/slog` with fields: `"exchange"`, `"symbol"`, `"error"`, `"backoff"`

### HTTP & infrastructure

- Pure `net/http` with `http.ServeMux` (Go 1.22+ method-based routing). No framework.
- Build flags: `-trimpath -ldflags="-s -w"`
- Redis keys namespaced via `pkg/rediskey`: `gembo:<exchange>:<type>:<symbol>`

### Public WebSocket streams

CCXT's Go client does not recover a broken connection reliably and races on its own state (issues #40, #42), so the Aster, Bybit, Binance, Bitget, Gate, HTX, Hyperliquid, KuCoin, OKX and WhiteBIT adapters follow these rules:

- Subscriptions run under `internal/exchanges/base/wsfeed`. A session is one fresh CCXT instance (`wsfeed.NewSession`); a failed, quiet or stalled one is thrown away with the calls blocked on it, never reconnected. Do not call a public `Watch*` on the adapter's long-lived instance, and do not call `Close` on a session instance (`wsfeed.Discard` releases it).
- One instance holds one WebSocket URL. Split symbols by URL (`ccxtutil.BySettle`, OKX's shards, Binance's price and book streams).
- Markets are loaded once, with `ccxtutil.MarketLoader`, before anything runs concurrently, and shared with each session instance by `SetMarketsFromExchange`.

Binance's top of book is the first subscription that is not a CCXT instance (issue #267; Aster's is the second, below): each contract's `<symbol>@bookTicker` stream is read by a small WebSocket client of our own, `internal/exchanges/binance/bookstream.go`, because the aggregate `!bookTicker` that CCXT reads sends a symbol at most once every 5 s (every quote up to 5 s behind the market) and CCXT's multi-symbol watch leaks goroutines. A connection is still a `wsfeed` session: one that fails, goes quiet or stalls is thrown away and a new one opened, never reconnected.

- The contracts, ranked by 24 h volume, are dealt round robin over as many connections as keep each under its budget (`WithBookConnectionBudget`, 2,000 messages a second by default at 10 a second a contract, so 200 contracts; `planBookShards`). Binance closes a connection that falls behind, which was measured from about 3,000 a second (issue #267), so the budget is a setting and a change to it is checked with `exchange-probe -cadence` and `make reconnect-check RECONNECT_EXCHANGES=binance`.
- Dial the connections 400 ms apart, and subscribe in requests of at most 50 streams, four a second at most (Binance disconnects a connection over 10 incoming messages a second). Use `/public/ws`; the legacy `/ws` is announced for removal. Replace a connection before its 24 h are up. Dial through `http.ProxyFromEnvironment`, which `reconnect-check`'s proxy relies on.
- The reader never waits for whoever takes the books: it keeps the newest book of each contract and the taker drains them (`bookConn.next`), because a slow reader is what gets a connection closed. Each book is stamped with when it was read.

KuCoin (issue #242) works around two faults of CCXT's Go client, which its package doc describes; keep both until a CCXT release is shown to fix them. `FetchMarkets` and `LoadMarkets` return no contracts and no error, so markets are read with `FetchContractMarkets` and set on the instance (`loadContractMarkets`, also for each `ContractAPI` instance). CCXT panics, in the goroutine that reads the socket, on any KuCoin error message (a subscription over the venue's rate or its 400 topics a connection), which ends the process: every instance is built with `guardMessages`, which turns that panic into a failed connection, and subscriptions go 100 a connection, 150 ms apart. Its quotes and sizes come from `tickerV2` and its last price and 24 h volume from a REST poll of every contract; its `change_24h` is not verified and is null.

Aster (issue #243) is the second venue whose top of book is read by a client of our own (`internal/exchanges/aster/bookstream.go`), and it needs far less than Binance's: its aggregate `!bookTicker` is documented as real time and measured to be (5 min on 2026-12-18: 582 contracts at 4,828 messages a second on one connection, each contract's messages and changes the same as on its own `<symbol>@bookTicker`, no close), so one connection and one `SUBSCRIBE` carry every contract. CCXT cannot (4.5.92): it has no call for the aggregate, and `WatchBidsAsks` and `WatchTickers` subscribe to each symbol's own stream in one request, on a connection that takes 200. The same rules hold: the connection is a `wsfeed` session, the reader never waits for whoever takes the books (`bookConn.next`), and a frame is stamped with its event time. Aster says frames can arrive out of order in a busy hour, so the connection keeps the newest by event time and update id and drops an older one (`out_of_order`), even after the newer was taken. Prices, volumes and the 24 h change are a REST poll of every contract's statistics every 10 s (`WithTickersPollInterval`), because Aster's aggregate ticker stream sends only the contracts that changed (70 of 649 in 25 s), so a quiet one has no volume until it trades. Those statistics carry no bid or ask, which is why the old adapter, which read nothing else, never moved a quote. The venue's rate limit is 2,400 weight a minute from one address and a 429 can lead to a ban of 2 minutes to 3 days.

HTX (issue #244) states less than the others, and its package doc lists what is read from it that its documentation does not say. Keep these. The contract list names no asset class: its `labels` mark stocks, indices and commodities, but no label marks a coin and some stocks and the forex pairs carry none, so a contract with no label of a class is crypto only when listed before `htxFirstTradFi` (2026), and unknown after. No field marks a pre-market contract: one whose funding rate HTX has fixed (`funding_rate_floor` at least `funding_rate_cap`, read from `swap_query_elements` and added to each contract by `Markets`) is taken as one, and a failed read of that call fails the markets read. Its volumes count both sides of each trade and `ccxtutil.MapTicker` halves them; its sizes do not. CCXT states its minimum order in coins; `ccxtutil.MapMarket` takes the list's own, in contracts (issue #49). CCXT has no bulk funding call for it (issue #43), so each contract's rate is asked for by itself, paced, with the interval the venue states and never a default; and CCXT reads an unknown error code under HTTP 200 as an empty reply, so every instance is built with `guardReplies`, without which a refused read of the funding history would be stored as nothing paid; the same guard takes error messages on the socket, on which CCXT otherwise hangs the whole connection. Its quotes come from each contract's `.bbo` channel, 100 contracts a connection and 50 ms apart, and its last price and 24 h volume from a REST poll whose own quote is dropped. A subscribe still waiting for its turn is dropped with its session (the pacer waits on a context of the session's own): made on a thrown-away instance, it left a CCXT goroutine waiting for good, hundreds of them in one run of forced outages.

Hyperliquid (issue #246) has a private side too, below. Its top of book is a client of our own (`internal/exchanges/hyperliquid/bookstream.go`) with one `bbo` subscription per contract on one connection, because CCXT has no call for it. The venue answers a coin it does not know by closing the connection, with no error frame, which stops every contract's book (observed 2026-12-27), so each new connection asks only for the coins the latest markets read lists; prices are a REST poll of `metaAndAssetCtxs`, and the funding interval and next payment come from `predictedFundings`, never from CCXT's fixed hour. Its contracts are settled in **USDC** and priced in USDT, HYPE and PURR in USDC ("Symbols and settle coins" below has what follows from that); its market filter is its own (`exchanges[].market_filter`, `config.MarketFilterFor`).

A CCXT version bump is accepted only under the rule in `backend/cmd/reconnect-check/README.md`.

Bitget (issue #247) is public data only, and its package doc lists what is read from it that its documentation does not say. Keep these. Its amount step is the raw `sizeMultiplier`, because CCXT's precision gets it wrong (`ccxtutil.amountStepOf`), and its funding rates come from `current-fund-rate`, not CCXT's default call, which states no interval. No field marks a pre-market contract: one whose index has no source outside Bitget is taken as one. The sources are one call a contract (`/api/v3/market/index-components`), so `Run` reads them in the background at 10 a second and `Markets` adds what is known; a contract whose sources are not read yet has an unknown status, and the collector reads the markets again every 5 s until each has been asked for (`base.LateMarkets`), so after a restart Bitget's contracts get their status back within about a minute and a half. `arbitrage-worker` sees a status that changed only at its next reload, so Bitget's opportunities are back within about two and a half minutes. A subscribe still waiting for its turn is dropped with its session, as on HTX.

WhiteBIT (issue #337) has a private side too, below. Its package doc lists what it cannot see. Keep these. Its quotes are a client of our own (`internal/exchanges/whitebit/bookstream.go`) with one `bookTicker_subscribe` with no parameter, on `wss://wss.whitebit.com/ws` (CCXT's host stops on 2027-03-01): the venue takes one market or every market of the exchange, never a list, and a second subscription replaces the first. The client sends a ping every 30 s because the venue closes a connection that has sent nothing for 60 s. A quote's time is that of the book's last change, not of its message, so a book that has not moved goes stale. Its last price, 24 h volume and change are a REST poll of every market (`FetchTickers`, which must stay on the spot default: the swap type reads a list with no change). CCXT reads neither the funding interval nor the mark and index prices of the futures list, so the mapper reads them from the raw row, and it sends a history window's end as `until_timestamp`, which the venue ignores, so the adapter passes `endDate`. It marks no pre-market contract: a contract its list does not mark as delisting or untradeable is trading.

How often a venue's quotes move and how long they take to arrive is measured with `exchange-probe -cadence` (issue #254), through the registry's adapters, so it covers any registered venue (`backend/cmd/exchange-probe/README.md`). The same is logged by the running collector and worker, and the benches `BenchmarkRecompute` and `BenchmarkCollectorWrite` put a cost on more venues and higher message rates (`backend/internal/service/arbitrage-worker/README.md`); epic #240 measures its changes against them. A venue whose BTC quotes move slower than a second must be listed as slow (`venuetest.CheckQuoteCadence`, "Adding a new exchange").

`market-data-collector` stores each venue's tickers and funding rates as the newest update of each symbol, in batches (issue #248; the package doc of `internal/service/market-data-collector` has the design). One goroutine only takes what the adapter sends, so its channel is always drained and Redis cannot hold a `wsfeed` session up; a writer stores everything that has gathered in one pipeline (`store.SetTickers`, `SetFundingRates`), with no timer: a batch holds one ticker when updates are not arriving. Keep it that way:

- Nothing slow goes into the reader. Work per update that is not the replacement itself (a measurement of its arrival aside) is done by the writer, on the batch.
- Store through the batch methods. A new `store.Store` implementation or fake implements both; `SetTicker` and `SetFundingRate` are a batch of one.
- A ticker is published on `gembo:<venue>:ticker:updates` and on its symbol's own channel, `gembo:<venue>:ticker:updates:<symbol>` (`rediskey.TickerSymbolPubSub`), for a reader of a few symbols. The worker's pattern `gembo:*:ticker:updates` ends in the venue channel's name and does not match the symbol channels; a new pattern must not either, or its subscriber is told of each ticker twice.
- What is stored, its keys and TTLs, and what a reader of the venue channel receives, do not change. An update replaced before it is written is counted in `superseded` and is never stored or published.

### Position feed (issue #68)

The private position streams of Bybit, Binance, OKX, Aster, Hyperliquid and WhiteBIT follow the same rules, with differences that come from what they are:

- They run under `wsfeed` through `internal/exchanges/base/positionstream` (`wsfeed.Watching`, a session per fresh CCXT instance, a failed or stalled one replaced; WhiteBIT's is a connection of its own, since CCXT has no call for its positions). An account that holds nothing is quiet and a dead connection is found by CCXT's ping, so the quiet limit (`positionstream.Idle`) is only a backstop; replacing sessions often would leak Binance's listen-key keepalive timers.
- A stream message states only what its venue puts in it (Binance's and Aster's have no mark price, liquidation price or margin figure), so from a stream a figure that is not stated is kept, and a read of the position replaces every figure (`applyPositionEvent`, issue #352). Each leg keeps when its figures were read (`long_margin_read_at`, `short_margin_read_at`). Bybit's positions state no margin mode: its adapter puts the account's on them.
- A stream is never the only source. `internal/pkg/positionfeed` adds a REST read of the open positions every 15 s, which gives the initial state (Bybit's first message holds one position, OKX has no initial read), finds a position that closed (Binance and OKX report one as zero contracts, REST just stops listing it) and bounds how old the view can be. `account-data-collector` publishes each credential's events (with when they were read and from which source) and a heartbeat (`rediskey.UserPositionFeed`, no account data).
- `position-manager` starts no automatic order from a feed that is not current (`internal/service/position-manager/feed_gate.go`): the reactor's auto-close and rebalance and the spread monitor are held, with a rate-limited warning that names the venue and the credential id and nothing of the account. Held means before the guard and before anything is written; the guard's own rules are not weakened. A missing heartbeat counts as stale. An operator's close and reconciliation are never held. A new automatic path that decides from position events or from the feed's state calls the gate, and gets `streamFed: true` in `orderPaths` (`order_guard_test.go`), which runs every path under a stale feed.
- An error text from CCXT can name the URL of a private stream, which can hold a secret (Binance's listen key): it goes through `ccxtutil.RedactURLs` before it is logged or published.
- A change to a private stream is accepted only with `make private-reconnect-check` (`backend/cmd/private-reconnect-check/README.md`), which the owner runs on the test accounts.

### Aster's private side (issue #243)

Aster is traded like the others: guarded, one client order ID per order, position feed, fills, ledger. What differs, in `internal/exchanges/aster`:

- A credential is two wallets: `api_key` is the account's **main wallet address** and `api_secret` the private key of an **API wallet** made for it at Aster. `aster.CheckCredential` refuses anything else, the main wallet's own key above all, when the API stores a key and when a client is built. Aster serves nothing about an account before it has a deposit, and Gembo assumes one-way position mode and single-asset margin.
- CCXT signs. It is told the main wallet as the account (`cachedWalletAddress`) and the API wallet as the signer, its builder fee is switched off (`builderFee`; CCXT's default charges one and asks the account to approve it), and every signed request gets a nonce of its own (`signing.go`), because Aster refuses one it has seen and CCXT's is the time in milliseconds. A CCXT upgrade is checked against these three.
- Aster keeps a client order ID unique only among open orders, and documents no code for a duplicate one (`-4116` is assumed). A liquidation and an ADL are read from `forceOrders`. An expired listen key is not reported by CCXT; the REST read of the positions covers it.
- Where Aster states no liquidation price, none is served: CCXT would work one out.
- The private integration test passed on a real account on 2026-12-29: a small position opened and closed, margin added, the position seen on the stream. Its replies are in `testdata/private/recorded`, which `recorded_test.go` reads. Not seen: a funding payment, a duplicate client order ID and a liquidation (so there is no `TestRecordedLiquidation`), and neither `e2e-private` nor `private-reconnect-check` has run on Aster.

### Hyperliquid's private side (issue #246)

Traded like the others: guarded, one client order ID per order, position feed, fills, ledger. What differs, in `internal/exchanges/hyperliquid`:

- A credential is two wallets, as Aster's: the **main wallet's address** and the private key of an **API wallet** made for it, checked by `internal/exchanges/base/agentwallet`. Reads are unsigned requests about the address, so only a signed action (`SetMarginMode` is the first of an open) shows that the key is the account's.
- **CCXT signs nothing and holds no key.** An instance with the address and key sends a referral code and a builder-fee approval on the account's behalf as soon as its markets load, puts itself as builder on every order, and signs a margin change with a misnamed field. `signing.go` signs, from typed actions whose field order is what the venue hashes; its test checks each signature with a second implementation held to the vectors of the venue's SDK. Do not call a trading method of CCXT here, and do not give an instance the key.
- **CCXT's handler of a position message is not used** (`guardPositions`): it walks the client's map of waiting calls without its lock, which can end the process. A message that states no list of positions fails the session; it is never read as an account with none.
- A client order ID is the venue's `cloid`, 32 hex digits, made of Gembo's own form of ID and back (`cloidOf`); no other form is taken.
- A market order is an IOC limit order 5 % past the best price. The venue answers in text, with no codes: a new text is a refusal, one about a nonce says nothing of the order, and an unreadable reply is an unknown order.
- Money is **USDC**. Accounts keep it in one balance for spot and perpetuals or in two (`userAbstraction`); an unknown mode is an error, never a guess.
- **The smallest order is 10 USDC**, 11 with the 10 % the suites want over a minimum, so the `ci` profile's cap on an order is $12 (`TestAHyperliquidMarketFitsTheCap`). `e2e-private` leaves the venue out unless it is named, because a fifth venue makes the run longer than the job's default limit. It states no listing date either, so the suites ask whether a contract was traded 30 days ago (`TradedOn`).
- No order has been sent on a real account. Not seen: what the venue answers to an order, a leverage and a margin change, a duplicate client order ID, a liquidation of an account of ours (so there is no `TestRecordedLiquidation`) and the mark on an ADL.

### WhiteBIT's private side (issue #337)

Traded like the others: guarded, one client order ID per order, position feed, fills, ledger. What differs, in `internal/exchanges/whitebit`:

- A credential is an API key and its secret. **CCXT makes no private call and is given no key**: CCXT 4.5.92 puts a client order ID of its own on an order that has none, reads every 422 as "no such order", and has no ledger and no position stream. `api.go` signs; every private call is a POST, reads included.
- **Cross margin only.** The venue has no isolated margin over its API, so `position-manager` refuses to open there unless it is named in `trader.cross_margin_exchanges`, as `configs/config.yaml` does by default (`TRADER_CROSS_MARGIN_EXCHANGES` replaces the list, `none` empties it): all the collateral of the account stands behind the position, and `add-margin` is refused. **Leverage is one number for the whole account**, changed only while it holds no position and no order. Hedge mode is refused and never switched.
- A close is `reduceOnly`, which the venue caps at the position and answers code 116 when there is nothing to reduce.
- A client order ID is unique only among open orders, and the order history is written after the fact, so **a lookup by client order ID never answers `ErrOrderNotFound`**: an order whose reply was lost and that the venue does not list stays unknown for the operator, and is never sent again. A request that never left the process is a refusal.
- There is no ledger: one is put together from the trades (fees), the positions history (realized P&L), the funding payments and the transfers. A key with no leave to read transfers gives none, with one warning.
- A liquidation and an auto-deleveraging are told by the client order ID the venue gives the order (`liquidation_`, `adl_`).
- The market list states no listing date, so the suites ask whether a contract was traded 30 days ago (`TradedOn`). `e2e-private` leaves the venue out unless it is named. The minimum order is 5 USDT on all but one market; BTC's minimum size is over the `ci` cap.
- No order has been sent on a real account. Not seen: the reply to an order, a trade, a position, a funding payment, a positions-history row, a duplicate client order ID and a liquidation (so there is no `TestRecordedLiquidation`). The reply files in `testdata/private` are from the documentation.

### Symbols and settle coins

A symbol names what a contract is priced in, not what it is settled in (issue #339). Contracts pair by symbol and a position is one symbol on two venues, so a Hyperliquid contract priced in USDT is Gembo's `BASE/USDT:USDT` (quote USDT, settle USDC), though CCXT calls it `BASE/USDC:USDC`. HYPE and PURR, priced in USDC, keep that name. Its `k` coins are units of 1,000 tokens, named `1000PEPE`.

- The names are translated in the adapter alone (`ccxtutil.SharedSymbol`, `VenueSymbol`): everything outside it, the API and the CLI included, uses Gembo's. A recording keeps CCXT's names, and replay renames them (`replay.LoadVenueFixtures`). A test or tool names a venue's contract with `ccxtutil.PerpetualSymbol`.
- Never read a leg's settle coin from the symbol. It is `pnl.SettleCurrency(exchangeID, symbol)`, from `domain.VenueSettleAsset`; a market is linear by `Market.Linear`, not by quote equal to settle. A venue with a settle coin of its own goes into `VenueSettleAsset`, and into the two clients' labels (`marginCoin`).
- A position whose legs settle in two coins has each leg in its own (`LegPnL.Currency`, `LegReconciliation.Currency`), and its totals under both names, `USDC+USDT` (`pnl.Currency`), which count 1 USDC as 1 USDT. No rate is applied. A total is never put under one coin's name.
- The order guard's caps, the `*_usd` figures and the margin capital count 1 USDC as $1 too.
- Which contract is priced in USDC is a list in `naming.go`, since no reply says. A new one there is otherwise taken for a USDT one.

### Inactive venues

HTX and KuCoin are switched off by the owner, because of sanctions (issues #244, #242). Their adapters, rules, unit tests and recordings stay, for a possible return, and nothing that runs connects to them. Do not extend them, and do not enable one without the owner's approval in an issue. What this file says about the two describes the kept code.

- `internal/config/inactive.go` is the list. `config.Load` refuses a configuration that enables one, in the YAML or by `EXCHANGES`, so the process does not start; `BuildPublicRegistry` leaves one out of a config made in code.
- No command links their adapters, `exchange-probe` and `reconnect-check` included (`TestNoCommandLinksAnInactiveAdapter`). `INACTIVE_EXCHANGES` in the Makefile keeps them out of `make test-integration` and the replay e2e, and they are in no CI live run and no compose service. Running `go test -tags integration` on their packages by hand would still reach the venue: do not.
- To bring one back: remove it from both lists, restore its case and options in `factory.go`, its entries in `exchange-probe`, `reconnect-check` (its default list and the Makefile's), `configs/config.yaml`, `docker-compose.yml` and the matrix of `e2e-live.yml`, then run its integration tests and `make reconnect-check`: the venue will have changed. KuCoin's goroutine leak (issue #335) comes first.

### Adding a new exchange

Create adapter under `internal/exchanges/<name>/` with `client.go` (implements `base.Exchange`), `mapper.go` (CCXT to domain), `options.go` (functional options). Register it in the `switch` statements in `internal/exchanges/factory.go` (`BuildPublicRegistry` and, for private/credentialed access, `NewPrivateExchangeFromCredential`).

Every public venue also needs an `integration_test.go` (build tag `integration`) with one test per CCXT call the adapter makes, built on `internal/exchanges/base/venuetest`, and a recording of its raw responses in `testdata/fixtures/` (written by a passing `make test-integration`; collect it with a `venuetest.Recorder` saved from `TestMain`, so that only a fully passing run replaces it) so the replay e2e and its doctored-fixture tests cover it. A venue with integration tests and no recording must be listed in `recordingPending` in `internal/e2epublic/recordings_test.go` with the reason, and removed from it in the PR that commits the recording. A venue with a separate book stream (Binance, Gate) records `bids_asks.json` as well as `tickers.json`. It also reads an order book (`depth.go`, implementing `base.DepthReader`), with a `TestIntegrationFetchOrderBook` that checks it with `venuetest.ValidateOrderBook` and records `order_book.json`, which `internal/pkg/depth`'s tests read (add the venue's contract sizes there). Its recording also needs a reader of the venue's own order limits (minimum amount, amount step, cost floor) in `statedLimitReaders`, and doctored replies in `doctoredReplies`, both in `internal/exchanges/recorded_limits_test.go`: the test compares what replay serves with what the raw reply states, so a recording made with another CCXT version, or a mapper that stops reading a limit, fails there (issue #44).

The funding settlements a venue has published (issue #168) are read through `base.FundingHistoryReader`, which Bybit, Binance, OKX, Gate, HTX, KuCoin, Aster, Hyperliquid, Bitget and WhiteBIT implement; Binance also reads every contract at once (`base.AllFundingHistoryReader`). Its method is `FundingSettlements`: `FundingHistory` on `PrivateExchange` is the account's own payments. A venue with history needs its paid-rate field in `fundingHistoryFields` (`internal/exchanges/base/ccxtutil/funding_history.go`), an integration test per call checked with `venuetest.ValidateFundingHistory`, a `history_test.go` whose fake venue cuts an over-full page at the same end as the real one (they differ, and OKX's depends on which bounds are sent), `funding_history.json` in its recording, and an entry in `statedSettlement` (`internal/exchanges/recorded_history_test.go`).

`market-data-collector` keeps the last 7 days of settlements of every USDT perpetual (on Hyperliquid, every one settled in USDC) that can still pay (issue #169; `internal/service/market-data-collector/funding_history.go` has the schedule), in Redis, with a coverage per contract that says from when through when they are complete. The venues are the system of record: a flush or a Redis restart deletes it and the collector reads it again, so nothing else may write those keys, and a reader takes a span outside the coverage as unknown, never as nothing paid. A venue with history needs a request budget in `historyBudgets` (30 % of its documented limit). Every request of a paged read waits on the context's pacer (`internal/pkg/pacer`), which `ccxtutil.ReadNewestFirst` and `ReadOldestFirst` do; the history is read with an instance of its own (`ccxtutil.ContractAPI`), replaced when a contract is listed after its markets were loaded. A change to the loop or to what is stored is checked by `make e2e-public`, which reads the stored history of BTC and ETH back.

`arbitrage-worker` puts on each funding opportunity what the pair has actually paid (`history`, issue #170), and the simulate route the same for the last 24 h. `internal/pkg/fundinghistory` does the arithmetic and its package doc has the rules: a window the stored history does not cover is null with a reason, never a partial sum, and nothing ranks or recommends on it. The worker answers from a copy of the history in memory (`internal/service/arbitrage-worker/history.go`), so a recompute reads none of it from Redis; keep it that way.

A venue also needs an asset-class rule in `ccxtutil.AssetClassOf` (`internal/exchanges/base/ccxtutil/asset_class.go`): its contracts are paired with another venue's only when both report the same class (issue #29), so a venue without a rule appears in no opportunity. Its markets integration test must call `venuetest.CheckAssetClasses` so that a category the venue adds fails there instead of silently dropping its contracts. HTX, which marks no contract as a coin and so has some with no class on purpose, checks instead that its list holds no label it has not seen.

A ticker's `bid_qty` and `ask_qty` are the sizes at its best bid and ask, in base units (issue #174); the opportunities' `entry_top_usd` and `exit_top_usd` come from them. All four verified venues state contracts, and CCXT passes them on unconverted, so a venue's sizes are served only once its unit is checked and it is listed in `topOfBookVenues` (`internal/exchanges/base/ccxtutil/top_of_book.go`); they are null for the others, never assumed to be base units. Its mapper converts them with the contract size `ccxtutil.MarketLoader` holds, and its tickers integration test calls `venuetest.CheckTopOfBookSizes`, and `venuetest.CheckTopOfBookValue` on what the adapter emits. A size belongs to its quote: whatever replaces the bid or ask replaces the size with it (`ccxtutil.ApplyBidAskUpdate`). Add the venue's raw fields to `statedSizes` in `internal/exchanges/recorded_top_of_book_test.go`.

`change_24h` is the change in percent over a rolling 24 h. It is served only for a venue listed in `change24hVenues` (`internal/exchanges/base/ccxtutil/change_24h.go`) and is null for the others, like HTX and KuCoin today, whose unit and window nobody has verified (issue #31). Add a venue there only after checking its values against its own candles from 24 h earlier, and add its raw fields to `venuetest.CheckChange24h`, which its tickers integration test must call.

A venue with separate price and book streams (Binance, Gate, HTX, KuCoin, Aster, Hyperliquid, WhiteBIT) publishes nothing for a symbol until its book has arrived (`ccxtutil.HasBook`), so no ticker is ever served with `bid=ask=0`. A contract's book stream sends nothing at subscribe time, only when its best bid or ask or their sizes change, so a contract that does not move has no book and is not published until it does. WhiteBIT's is the exception: it sends every market's current book on subscribing.

A venue's channel must be able to deliver changes within a second (issue #253, task 7 of epic #240). Its tickers integration test reads its whole window (`venuetest.ReadStream`, with `ObserveMerged` run on a `venuetest.Replay` of it) and calls `venuetest.CheckQuoteCadence` on it: the fast gap, the fastest tenth (`quotecadence.FastGapPercentile`) of the gaps between changes of BTC's best bid or ask (`venuetest.CadenceSymbol`; what a change and a gap are is `internal/pkg/quotecadence`'s, the same code `exchange-probe -cadence` prints as `gap p10`), must be at most 1 s (`venuetest.MaxQuoteGap`). It is the fast gap and not the median because the median says how active BTC was as much as how fast the channel is: over a live ten minutes the median of a 30 s window was over a second one time in eight on Bybit and one in five on OKX, both 100 ms channels, while a channel that conflates to a second has no gap shorter than that whatever the market does. A venue over the limit fails, unless it is in `slowQuoteVenues` (`internal/exchanges/base/venuetest/quote_cadence.go`) with the gap measured and the reason, the pattern of `topOfBookVenues` and `change24hVenues`; a listed venue that measures within the limit fails too, so the list stays true; and a stream with fewer than two changes fails with a message of its own, since nothing was measured. No venue is listed now: Binance was, while its adapter read the aggregate `!bookTicker` (a symbol every 5 s, a fast gap of 5.0 s), and reads the real-time `<symbol>@bookTicker` streams since issue #267. Listing a venue is not fixing it, and a faster subscription is a change to that venue's adapter with an issue of its own. A venue's own channel is the one part of the delay to an opportunity that neither the collector nor the worker can remove, so this check is how a slow one becomes visible when it is added. The PR that adds a venue puts `exchange-probe -cadence` output for it in its description (`go run ./cmd/exchange-probe -cadence -exchanges <venue>`), and, when it lists the venue, that run's BTC `gap p10` as its gap. A failure with a gap near a second, or with no gap, is most likely a dead market: read the venue with the probe at another time before listing it. How a venue is subscribed matters on Binance (the aggregate `!bookTicker` against per-symbol streams: 5 s against real time) and not on Bybit or OKX, which send a symbol the same quotes however it is subscribed. The test subscribes two contracts and the collector every one, so what shows only under the full load (Gate loses about a quarter of BTC's changes and reconnects, measured 2026-12-18) shows in the probe's default run and not in the test: that is why its output goes in the PR. Binance's integration tests also read every contract at once (`TestIntegrationTickersEveryContract`), since its connections are sized for the whole load.

It also needs a trading-status rule in `ccxtutil.TradingStatusOf` (`internal/exchanges/base/ccxtutil/trading_status.go`), read from the venue's own status and pre-market fields (HTX, Bitget and WhiteBIT have no pre-market field; see their rules under "Public WebSocket streams"), never from CCXT's `active` flag, which is true for a pre-market contract on three of the four venues (issue #50). Both calculators and the open-position preflight pair only contracts that are trading and not pre-market, so a venue without a rule appears in no opportunity. Its markets integration test must call `venuetest.CheckTradingStatuses` for the same reason as the asset classes.

## Code style — TypeScript/React (frontend)

### CRITICAL: Next.js 16 breaking changes

This project uses Next.js 16 which has breaking changes from prior versions. **Always read the relevant guide in `node_modules/next/dist/docs/` before writing any code.** Do not rely on training data for Next.js APIs.

### Naming & files

- **Files**: kebab-case (`app-header.tsx`), **Components**: PascalCase (`AppHeader`)
- **`"use client"`** directive required for client-side interactivity
- `strict: true` in tsconfig — no `any` types, no implicit nulls
- Path alias: `@/*` maps to project root (e.g., `import { cn } from "@/lib/utils"`)
- `moduleResolution: "bundler"`, `jsx: "react-jsx"` (no `import React` needed)

### Styling & UI

- Tailwind v4 (CSS-native config, no `tailwind.config.js`), PostCSS via `@tailwindcss/postcss`
- `cn()` from `@/lib/utils` for conditional class merging (clsx + tailwind-merge)
- shadcn/ui v4 with radix-ui primitives and lucide-react icons

### State & data

- **Server state**: TanStack React Query (`@tanstack/react-query`) with typed API functions
- **Client state**: zustand; **Forms**: react-hook-form; **Tables**: TanStack React Table
- API proxy: Next.js rewrites `/api/*` to the Go backend at `GEMBO_API_URL` (default `http://localhost:8080`), fixed when the app is built

### ESLint

Flat config (`eslint.config.mjs`): `eslint-config-next/core-web-vitals` + `eslint-config-next/typescript`. No custom rules, with one scoped exception: the React Compiler rules about state set in an effect and refs read while rendering are off in the two files written before them (`hooks/use-arbitrage-websocket.ts`, `components/arbitrage/open-position-panel.tsx`), which #278 and #280 to #281 rebuild. A new file is held to them; remove an entry with its task.

### Browser (frontend)

The app is the surface from which an operator will send orders, so what runs in it is held to more than a dashboard would be (issues #272, #273):

- **Pinned.** The Node version is `frontend/.nvmrc`, and `engines` holds an install to it. Every dependency is at an exact version (`.npmrc` has `save-exact`), `package-lock.json` is the record and `npm ci` the install. A bump is deliberate and goes with a build, lint and the browser tests; a new dependency needs a reason, since an npm package that runs in the page is code that can send an order. `eslint` stays on 9.x, which npm marks as no longer supported, and `typescript` on 6.0.x, because the dependencies of `eslint-config-next` do not yet declare ESLint 10 (`eslint-plugin-react` makes npm override the peer range) and it caps TypeScript below 6.1: move both together when they do.
- **Nothing environment-specific is committed:** no hostname, address or key in `next.config.ts` or anywhere else. What differs between machines is an environment variable that `frontend/README.md` lists.
- **A strict Content Security Policy** (`lib/csp.ts`, set by `proxy.ts`): scripts only with the nonce of the request, no inline script without it, no third-party origin for anything. Every page is rendered on the request for that reason (`app/layout.tsx`). A new script, style or connection to another origin is a change to the policy, in review, and `e2e/csp.spec.ts` holds the header and what it blocks. `proxy.ts` is Next 16's name for `middleware.ts`: use it, never `middleware.ts`.
- **The browser holds no decision.** It shows what the API serves and sends what the operator asks; the API sizes, checks, permits and guards. It does no arithmetic on figures: a figure a screen needs is a field the API serves. The code that still does is named, with the task of #270 that removes it, in the header of `lib/wire.ts`; a new exception is named there with its reason.
- **Wire types** (issue #274). Every type of what the app sends to the API or reads from it is in `frontend/lib/wire.ts`, nowhere else, holding only the fields a screen reads, with the JSON names and types the backend writes (decimals are strings, an unknown figure is `| null`, a field the backend leaves out is `?:`). `frontend_wire_test.go` in `internal/service/api` reads that file and fails, in the backend job, on a name, a type, a nullable or optional field, or a value of a union or constant that the backend does not write, and on a type that has no counterpart, as `gembocli_wire_test.go` does for the CLI. The file holds only what that test can read (its header says what), and anything else in it fails the test. Add a field with the name and type of `internal/domain` (or of the API's own view, such as `marketapi.TickerView`), pair a new interface, union or constant in `defaultWirePairs`, and do not declare a wire type in a component, a hook or `lib/api.ts`. A change to `frontend/lib/wire.ts` runs the backend job (the path filter of `ci.yml`), and a change to the API that the browser does not follow fails there.
- **Browser tests run against the real API handlers over recorded data**, with no order sent and no venue read (`backend/cmd/e2e-browser`, its package `backend/internal/e2ebrowser`). A screen that needs a store the harness lacks (positions, deals, P&L, the order guard) gets it from the fake world of `internal/e2eprivate`, never from a new engine. A test that opens a page watches it (`e2e/support/watch.ts`) and fails on a CSP violation, a script error, a console error or an unexpected error response.
- **The session** (issue #275). The app holds no token: the API sets the session as an `HttpOnly` cookie and the app asks `GET /v1/auth/session` who it is signed in as, in which environment and until when (`lib/session.ts`). A session that ended (401) signs the app out and says whether it expired or was ended; one that cannot be checked (503, no answer) does not, and the app says that what it shows is not verified. Who or where changing (a sign-in, a sign-out in this tab or another, another user, another environment) cancels what is in flight, empties the query cache, forgets the previous session's browser state (`lib/client-state.ts` also purges legacy storage) and builds the screens again from nothing (`SessionGate` keys them by `generation`). Do not read or write an auth token anywhere in the app, keep a private reply in a cache of any kind, or register a service worker (`public/sw.js` only deletes what an older one cached and unregisters itself, and goes once installs have had time to update). Workspaces are read from the server at sign-in, and their draft lives in memory until saved or the session changes. The environment and the user are shown on every screen from what the API says. A request goes through `lib/api.ts`, which carries the session's abort signal and drops an answer that arrives after the session changed.
- **Route coverage** is the rule under "Operator CLI" above: a route is covered in the browser only with a test that completes it.

## Testing

- Run `make test` from `backend/` and `cli/` and `npm run lint`, `npm run typecheck` and `npm run build` from `frontend/` (and `npm run test:e2e` when the change touches what the browser tests cover or the harness) before committing (for a change to the API's replies, the CLI's or the contract tests, also `make test-cli-contract` from `backend/`)
- Run `make lint` and `make vet` for Go static analysis, in each Go module you changed
- **Add tests for any code you change**, even if not explicitly asked
- All lints and tests must pass before a PR is mergeable

## Security

- Never commit secrets, API keys, or credentials
- `GEMBO_ENV` (`dev` | `ci` | `prod`, unset means `prod`) is read from the environment only. Every service binary calls `startup.Check` (`internal/pkg/startup`) before it connects to anything, naming in `startup.Needs` what it uses; one that reads the database also calls `startup.CheckStoredCredentials` after the migrations. `public-api` calls `publicapi.CheckStartup` instead, which refuses any secret, and `admin-api` `startup.CheckAdminAPI`, which refuses any secret but its own and the database's. A new secret gets its check there, with a refusal test for each binary that uses it (`internal/pkg/startuptest`). Only `dev` accepts development values
- An API token carries an id (`jti`), an issue time (`iat`) and an expiry, and `requireAuth` refuses one without any of them, one whose id is on the denylist that `POST /v1/auth/logout` writes, and one issued at or before the second its user ended every token with `POST /v1/auth/logout-all` (issue #112; `store.TokenDenylist`, whose one `Lookup` reads both; Redis keys under `rediskey.AuthPrefix`, which `FlushAll` must keep). `iat` is in whole seconds, so a token issued in the cutoff's own second is refused: keep that side, it is the safe one. `requireAuth` then looks the token's user up by id (one Postgres read per request, not cached, so a deleted user's token is refused on its next request; a handler with no user store, as in `e2e-public`, skips it). The denylist is read once per request; if it or the user cannot be read, the answer is 503 and no token is accepted. Anything that mints a token (as `e2epublic.MintToken` does) must give it all three, and a handler built in a test needs `WithTokenDenylist`.
- **The browser's session is a cookie that no script can read** (issue #275, option B of the owner's decision: the Go API holds the session, so there is one way to authenticate). `POST /v1/auth/session` signs in as `POST /v1/auth/login` does, but sets the same token in `__Host-gembo_session` (`HttpOnly`, `Secure`, `SameSite=Strict`, `Path=/`, no `Domain`) and puts none in the reply; `requireAuth` takes a token from an `Authorization` header, which decides alone, or else from that cookie, and judges it the same way (`authenticate`, `sessionStillValid`: token id, denylist, logout-everywhere cutoff, deleted user). Browser code never holds, reads or stores a token. A request that comes with the cookie is held to its origin before anything is read (`checkOrigin`, `session.go`): an `Origin` that is not one of `server.web_origins` (`GEMBO_WEB_ORIGINS`, validated at startup by `config.WebOriginList`: no wildcard, no path, plain `http` only for this machine) is refused with 403 `origin_refused`, and a write or the upgrade to the WebSocket with no `Origin` is refused too. With no web origins the API issues no session and takes no cookie. `SameSite` does not keep another port of the same host out, so the origin check is what does; a bearer token is not held to it, since no page can make a browser add one. The feed's upgrade checks the origin as well, and an open socket asks `sessionStillValid` again every `socketSessionRecheck` and closes with 4401 when the session ended or expired (4503 when it cannot be checked): an ended session does not outlive its request. The API states its environment in `GET /v1/health` and in the session (`WithEnvironment`, from `GEMBO_ENV`; a handler told nothing says `prod`): the browser shows it and never infers it from its own address. Every reply carries `Cache-Control: no-store`. A new route that signs in or sets a cookie goes through `session.go`, not a path of its own.
- `configs/config.yaml` is committed and holds non-secret defaults only. Exchange API credentials are **DB-only**, stored in the `exchange_credentials` table (encrypted at rest via `security.credentials_encryption_key_base64` / `CREDENTIALS_ENCRYPTION_KEY_BASE64`) — never in `.env` or `config.yaml`. The addresses and signing secrets of users' webhooks are encrypted the same way with a different key (`NOTIFICATIONS_ENCRYPTION_KEY_BASE64`, which `api` and `notifier` require outside `dev`). Transfer keys, which may move money, are sealed with a public key that only `api` holds (`TRANSFER_KEYS_PUBLIC_KEY_BASE64`) and opened with the private one that only `wallet-manager` holds ("Moves inside a venue"). See `backend/.env.example`. The one exception is `private-smoke`, which has no database: the CI job passes it the test accounts' keys from Secret Manager as environment variables.
- Use `joho/godotenv` for `.env` loading in development
- This repository is public. In issues, PRs, comments, commit messages, and files, reference only this repository's issues, PRs, files, and CI runs; never mention or link to private repositories, external automation, or their run logs

## PR & commit conventions

- Commit messages: concise, describe the "why" not the "what"
- Keep PRs focused on a single concern
- Run all lints and tests before committing
