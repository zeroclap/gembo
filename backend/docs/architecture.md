# Gembo architecture

What runs, where data flows, and what M2 and M3 ([#64](https://github.com/zeroclap/gembo/issues/64)) change. This file describes the system. The plan and its decisions live in [ROADMAP.md](../../ROADMAP.md) and the linked issues, and the code rules in [AGENTS.md](../../AGENTS.md).

> Snapshot: `main` at 5e5c51c (2026-12-03), CCXT 4.5.92. Sections marked **M2** or **M3** describe planned work that is not built yet. Update this file in the PR that changes what it describes.

## Contents

1. [In one picture](#1-in-one-picture)
2. [Processes](#2-processes)
3. [Market data path](#3-market-data-path)
4. [Opportunities](#4-opportunities)
5. [Trading path (today)](#5-trading-path-today)
6. [Storage](#6-storage)
7. [Verification](#7-verification)
8. [M2: trading on test accounts](#8-m2-trading-on-test-accounts)
9. [M3: production on demand](#9-m3-production-on-demand)
10. [Design rules that hold across milestones](#10-design-rules-that-hold-across-milestones)

## 1. In one picture

Five long-running processes. They never call each other: they share Redis (current market state, Pub/Sub notifications) and Postgres (users, credentials, positions, orders, funding payments).

```mermaid
flowchart LR
    subgraph venues["Venues (public + private APIs)"]
        BY[Bybit]
        BN[Binance]
        OK[OKX]
        GT[Gate]
        HX[HTX / Aster]
    end

    subgraph gembo["Gembo processes"]
        MDC["market-data-collector<br/>no keys"]
        ADC["account-data-collector<br/>read keys"]
        AW[arbitrage-worker]
        API["api<br/>REST + WS"]
        PM["position-manager<br/>trading keys"]
    end

    R[("Redis<br/>state + Pub/Sub<br/>no persistence")]
    PG[("Postgres<br/>users, credentials,<br/>positions, orders, funding")]
    OP(["Operator:<br/>CLI / frozen UI"])

    venues -- "WS tickers, books<br/>REST markets, funding" --> MDC
    venues -- "WS positions<br/>REST balances, funding history" --> ADC
    MDC -- "tickers, markets, funding<br/>+ publish" --> R
    ADC -- "balances + publish<br/>position state, funding payments" --> R
    R -- "ticker/funding updates" --> AW
    AW -- "opportunities + publish" --> R
    R --> API
    API <--> PG
    API -- "pending / closing signals" --> R
    R -- "signals, position state,<br/>funding payments, tickers" --> PM
    PM <--> PG
    PM -- "market orders,<br/>leverage, margin" --> venues
    API -. "size route: places orders itself<br/>(moves to position-manager in M2, #66)" .-> venues
    OP --> API
    ADC -. "credentials" .- PG
```

## 2. Processes

| Binary | Talks to venues | Credentials | Reads | Writes | Package |
|---|---|---|---|---|---|
| `market-data-collector` | Public WS (tickers, books) and REST (markets every 60 s, funding every 60 s) | none | config | Redis: markets, tickers (60 s TTL), funding; publishes `gembo:<ex>:ticker:updates`, `gembo:<ex>:funding:updates` | `internal/service/market-data-collector` |
| `account-data-collector` | Private WS (`WatchPositions`) and REST (balances, funding history) | every row of `exchange_credentials` | Postgres credentials | Redis: balances; publishes position state and funding payments per user and venue | `internal/service/account-data-collector` |
| `arbitrage-worker` | none | none | Redis tickers, markets, funding | Redis: opportunities; publishes `gembo:arbitrage:updates` | `internal/service/arbitrage-worker` |
| `api` | Only the position size route (market orders) | user credentials, for that route | Redis, Postgres | Postgres positions; publishes pending and closing signals | `internal/service/api` |
| `position-manager` | Private REST: orders, leverage, margin, positions | user credentials | Redis signals and tickers, Postgres | Postgres positions, orders, funding; publishes position updates | `internal/service/position-manager` |

Operator tools (`exchange-probe`, `e2e-public`, `reconnect-check`, `create-user`, `ccxt-raw-positions`) are one-shot commands, not services. Several collectors can run side by side, one per venue (`EXCHANGES=bybit`), as `deployments/docker-compose.yml` does.

Venue support differs by path:

| Venue | Public data | Asset class and trading-status rules (enter opportunities) | Trading adapter | M2 trading |
|---|---|---|---|---|
| Bybit, Binance, OKX | yes | yes | yes | yes |
| Gate | yes | yes | no | no |
| HTX, Aster | yes | no | no | no (HTX funding gap: #43) |

## 3. Market data path

Each venue adapter (`internal/exchanges/<venue>/`) wraps CCXT and maps its replies to `internal/domain` types. Public streams run under `internal/exchanges/base/wsfeed`: a session is a fresh CCXT instance, and a failed, quiet or stalled session is thrown away and replaced, never reconnected (#40, #42). Markets are loaded once and shared with every session.

```mermaid
sequenceDiagram
    autonumber
    participant V as Venue WS
    participant S as wsfeed session<br/>(fresh CCXT instance)
    participant A as Adapter + mapper
    participant C as market-data-collector
    participant R as Redis
    participant W as arbitrage-worker

    V->>S: ticker / book frame
    S->>A: CCXT parsed ticker
    A->>A: map to domain.Ticker<br/>(asset class, trading status, change_24h)
    A->>C: chan domain.Ticker (buffer 256)
    C->>R: MULTI: SET ticker (TTL 60 s), SADD tickers, PUBLISH ticker:updates
    R-->>W: Pub/Sub message
    Note over W: starts 2 s timer if idle;<br/>later messages join the same recompute
    Note over S: quiet or stalled → Discard,<br/>start a new session, resubscribe
```

Measured latency (#33, 2026-12-02): a price change reaches an opportunity in about **1.5 s median**. About 80% of that is the worker's 2 s timer; the network is 0.12–0.14 s one way; parsing, queues and Redis add 0.01 s or less (0.06 s on Binance). Binance's channel itself delivers a change 1.7–2.4 s after the venue's fastest channel. Funding rates are polled, so a changed rate takes up to 60 s to appear.

```mermaid
pie showData title Median price change → opportunity (#33), ms
    "Worker waits for 2 s timer" : 1200
    "Network (one way)" : 125
    "Recompute (funding)" : 110
    "Parsing, queues, Redis" : 10
```

## 4. Opportunities

`arbitrage-worker` recomputes **every** funding and spread opportunity in one pass (`internal/pkg/arbitrage`): it reads all markets, tickers and funding rates of the enabled venues from Redis, filters, pairs and calculates, then writes each opportunity with a TTL and publishes it.

A pair enters an opportunity only when all of these hold:

- both contracts report the same asset class (`ccxtutil.AssetClassOf`, #29);
- both are trading and not pre-market (`ccxtutil.TradingStatusOf`, #50), read from the venue's own fields, never CCXT's `active`;
- both quotes pass quote quality: younger than 10 s by exchange time, at most 2 s in the future, a book present (`domain/quote_quality.go`);
- funding is younger than 150 s and its interval is known.

The `api` serves opportunities from Redis (`GET /v1/arbitrage/*`) and forwards `gembo:arbitrage:updates` to WebSocket clients. Simulation (`/simulate`) and the open-position preflight use the same calculators and the same order-size check (`internal/pkg/ordersize`, #48).

## 5. Trading path (today)

> Never run against a venue (#41). No dry-run mode, kill switch, caps or client order IDs yet: M2 adds them before anything trades.

Postgres holds the position; Redis Pub/Sub only says "look at position X". Pub/Sub is fire-and-forget, so the position-manager reconciles every active position against the venues when it starts.

```mermaid
sequenceDiagram
    autonumber
    actor Op as Operator
    participant API as api
    participant PG as Postgres
    participant R as Redis Pub/Sub
    participant PM as position-manager
    participant L as Long venue
    participant S as Short venue
    participant ADC as account-data-collector

    Op->>API: POST /v1/positions/preflight-open
    API-->>Op: can_open + sizes (ordersize check)
    Op->>API: POST /v1/positions
    API->>PG: INSERT position (pending)
    API->>R: PUBLISH users:<id>:positions:pending <id>
    R-->>PM: signal
    PM->>PG: load, set opening
    PM->>L: set leverage / margin mode
    PM->>S: set leverage / margin mode
    loop each step (stepped execution)
        PM->>PM: ordersize, price range, slippage checks
        par both legs at once
            PM->>L: market buy
        and
            PM->>S: market sell
        end
        PM->>PG: orders, VWAP entry, fees, progress
    end
    PM->>PG: open / partially_open (or failed + rollback)
    PM->>R: PUBLISH positions:updates
    ADC-->>R: venue position state, funding payments
    R-->>PM: reactor: closure, unpaired leg, funding
    Note over PM: auto paths: close remaining leg, rebalance,<br/>spread monitor (target, stop-loss, timeout)
```

Position states (`internal/domain/position.go`):

```mermaid
stateDiagram-v2
    [*] --> pending: api inserts
    pending --> opening: position-manager picks up
    opening --> open: all steps filled
    opening --> partially_open: stopped early
    opening --> failed: error, legs rolled back
    open --> closing: operator or auto path
    partially_open --> closing
    closing --> closed: both legs flat
    closing --> failed
    closed --> [*]
    failed --> [*]
```

Who places orders today:

| Path | Where | Trigger |
|---|---|---|
| Open, close | `position-manager` `executor.go`, `stepper.go` | pending / closing signal from `api` |
| Rollback of a failed open | `position-manager` | open error |
| Close remaining leg, rebalance | `position-manager` `reactor.go` | venue position state from `account-data-collector` |
| Spread auto-close | `position-manager` `spread_monitor.go` | ticker updates (own 2 s timer); #60, #61 open |
| Startup reconciliation | `position-manager` `reconcile.go` | process start |
| Size adjustment | **`api`** `positions.go` | operator request; discards errors of its compensating orders (#64) |

## 6. Storage

**Redis** holds current state only. Its container runs with no persistence (`--save "" --appendonly no`): after a restart the collectors and worker refill it within one poll interval.

| Key or channel | Written by | Read by |
|---|---|---|
| `gembo:<ex>:market:<sym>`, `gembo:<ex>:markets` | market-data-collector | worker, api |
| `gembo:<ex>:ticker:<sym>` (TTL 60 s), `…:tickers` | market-data-collector | worker, api, position-manager |
| `gembo:<ex>:funding:<sym>`, `…:funding` | market-data-collector | worker, api |
| `gembo:arbitrage:*` (TTL per type), `gembo:arbitrage:pairs` | worker | api |
| `gembo:users:<uid>:<ex>:balance:*` | account-data-collector | api |
| channel `gembo:<ex>:ticker:updates`, `…:funding:updates` | market-data-collector | worker, spread monitor |
| channel `gembo:arbitrage:updates` | worker | api WebSocket |
| channel `gembo:users:<uid>:positions:pending`, `…:closing` | api, spread monitor | position-manager |
| channel `gembo:users:<uid>:<ex>:position:updates` | account-data-collector | position-manager |
| channel `gembo:users:<uid>:<ex>:funding:payments:updates` | account-data-collector | position-manager |
| channel `gembo:users:<uid>:positions:updates` | position-manager | api / UI |

Key helpers: `pkg/rediskey`.

**Postgres** is the record. Migrations: `internal/store/postgres/migrations`.

```mermaid
erDiagram
    users ||--o{ exchange_credentials : owns
    users ||--o{ positions : owns
    exchange_credentials ||--o{ positions : "long / short leg"
    positions ||--o{ orders : "placed for"
    positions ||--o{ funding_payments : "paid or received"
    users {
        uuid id
        text email
        jsonb workspaces
    }
    exchange_credentials {
        uuid id
        uuid user_id
        text exchange_id
        text api_key "encrypted only when a key is set (#65)"
        text api_secret
        bool is_default
    }
    positions {
        uuid id
        uuid user_id
        text arbitrage_type "funding or spread"
        text status
        text long_exchange_id
        text short_exchange_id
        decimal long_entry_price
        decimal short_entry_price
        decimal long_exit_price
        decimal short_exit_price
        jsonb snapshot "opportunity at open"
    }
    orders {
        uuid id
        uuid position_id
        text exchange_order_id
        text leg
        text action
        decimal filled_qty
        decimal average_price
        decimal fee_cost
        jsonb raw_response
    }
    funding_payments {
        uuid id
        uuid position_id
        text external_id
        decimal rate
        decimal payment
        timestamptz funded_at
    }
```

Every price, size and fee is `shopspring/decimal`, serialized as a string.

## 7. Verification

API drift is expected (owner constraint 2), so every venue call has a test against the real API and a recorded reply that replays offline.

```mermaid
flowchart TB
    subgraph live["Against real venues (non-US egress)"]
        IT["make test-integration<br/>one test per CCXT call"]
        E2EL["make e2e-public MODE=live<br/>collector + api + Redis, no keys"]
        RC["make reconnect-check<br/>forced outages, -race"]
    end
    FX[("testdata/fixtures<br/>raw venue replies")]
    subgraph offline["Offline, every PR (GitHub-hosted CI)"]
        UT["make test / lint / vet / vulncheck"]
        E2ER["make e2e-public-replay-all<br/>replay collector (e2ereplay tag)"]
        NEG["make test-e2e<br/>doctored fixtures must fail"]
        LIM["recorded_limits_test<br/>limits served = limits stated"]
        PT["privatetest<br/>private paths on canned replies (#41)"]
    end
    IT -- "rewrites only when the venue's tests all pass" --> FX
    FX --> E2ER
    FX --> NEG
    FX --> LIM
```

| Where | What | Trigger |
|---|---|---|
| GitHub-hosted runner (`ci.yml`) | unit tests, lint, vet, vulncheck, replay e2e, negative e2e, frontend lint | every push and PR |
| Cloud Run Jobs in a non-production GCP project (`infra/ci-egress`, `ci-egress.yml`, `e2e-live.yml`) | egress probe, live public e2e (Bybit and Binance block US IPs) | `main` only, through Workload Identity Federation; no venue keys |

## 8. M2: trading on test accounts

**Outcome (#64):** CI opens a minimum-size position across two of Bybit, Binance and OKX on dedicated real-money sub-accounts, watches it, closes it, confirms both venues end flat, and reconciles net P&L with the venues' ledgers.

What changes, by component (new parts in orange):

```mermaid
flowchart LR
    OP(["gembo CLI (#71)<br/>positions, halt, P&L"])
    API[api]
    PG[("Postgres")]
    R[("Redis")]

    subgraph PMX["position-manager"]
        direction TB
        PATHS["open / close / rollback<br/>reactor auto-close, rebalance<br/>spread monitor (#60, #61)<br/>reconcile<br/>size route (moved from api)"]
        GUARD["Order guard (#66)<br/>mode off | dry_run | live<br/>kill switch, caps<br/>switch per automatic path"]
        COID["Client order IDs (#67)<br/>look up unknown results"]
        PNL["Fills, fees, net P&L (#69)<br/>ledger + equity reconcile (#70)"]
        PATHS --> GUARD --> COID
    end

    ADC["account-data-collector<br/>position stream on wsfeed sessions (#68)<br/>staleness pauses automatic paths"]
    V[["Bybit / Binance / OKX<br/>test sub-accounts<br/>trading-only keys, IP allowlist"]]
    SEC["Startup refuses unsafe<br/>security config (#65)"]

    OP --> API
    API --> PG
    API --> R
    R --> PMX
    PMX <--> PG
    COID -- "orders" --> V
    PNL -- "ledger, equity" --> V
    V --> ADC --> R
    SEC -.-> API
    SEC -.-> PMX
    SEC -.-> ADC

    classDef new fill:#fde2c8,stroke:#d9822b,color:#000
    class GUARD,COID,PNL,OP,SEC new
```

Order guard decisions (#66), applied in this order to every order, automatic or not:

```mermaid
flowchart TD
    O[Order intent] --> M{mode}
    M -- off --> X1[refuse]
    M -- dry_run --> X2[record, send nothing]
    M -- live --> K{kill switch on?}
    K -- "yes, opens or increases" --> X3[refuse]
    K -- "yes, reduce-only close" --> C
    K -- no --> P{automatic path<br/>switched on?}
    P -- no --> X4[refuse]
    P -- yes --> C{caps: order, leg,<br/>leverage, daily loss}
    C -- over --> X5[refuse, name the cap]
    C -- within --> S{ordersize check #48}
    S -- refused --> X6[refuse, name the limit]
    S -- ok --> Send[send with client order ID]
```

CI for private tests (#72–#74):

```mermaid
flowchart LR
    GH["GitHub Actions<br/>daily, push to main,<br/>same-repo PR after owner approval<br/>(env ci-private), never forks"]
    WIF["Workload Identity<br/>Federation"]
    subgraph gcp["CI GCP project"]
        RUN["Private runner<br/>fixed egress IP<br/>holds test keys"]
    end
    V[["Test sub-accounts<br/>Bybit, Binance, OKX<br/>IP-allowlisted keys"]]
    GH --> WIF --> RUN
    RUN -- "make test-integration (private, #73)<br/>make e2e-private (#74)" --> V
```

`make e2e-private` passes when, for each pair of the three venues: open, close and both flat; net P&L matches both ledgers; a cap refuses an order; the kill switch refuses an open but not a close; `dry_run` sends nothing.

## 9. M3: production on demand

**Outcome:** the owner runs `gembo env up` when working and `gembo env down` afterwards; down refuses while anything is open, and production costs little while stopped.

```mermaid
flowchart LR
    OWN(["Owner laptop<br/>gembo env up | down | status (#78)<br/>gembo CLI (#71)"])
    subgraph prod["Production GCP project (#75), isolated"]
        IAP["IAP tunnel<br/>no public ports"]
        subgraph vm["One VM, Docker Compose"]
            direction TB
            S1["market-data-collector"]
            S2["account-data-collector"]
            S3["arbitrage-worker"]
            S4["api"]
            S5["position-manager"]
            RD[("Redis")]
        end
        IP["Static egress IP"]
        AR[("Artifact Registry<br/>images by digest (#76)")]
        AL["Alerts (#77)<br/>failed orders, halts,<br/>unpaired legs, stale stream, uptime"]
        BK[("Backups (#76)")]
    end
    NEON[("Neon Postgres<br/>free tier")]
    V[["Bybit / Binance / OKX<br/>production keys,<br/>allowlisted to the static IP (#79)"]]

    OWN --> IAP --> S4
    AR --> vm
    vm --> IP --> V
    vm <--> NEON
    NEON --> BK
    vm --> AL
```

```mermaid
sequenceDiagram
    autonumber
    actor O as Owner
    participant CLI as gembo env
    participant VM as Production VM
    participant PM as position-manager
    participant V as Venues

    O->>CLI: env up [version]
    CLI->>VM: start, pull images by digest
    VM->>PM: start services
    PM->>V: reconcile positions, orders, ledger since last down
    PM-->>CLI: report what happened while down
    O->>CLI: work (positions, halt, P&L)
    O->>CLI: env down
    CLI->>PM: anything open?
    alt open positions or orders
        PM-->>CLI: refuse, list them
    else flat
        CLI->>VM: stop services, stop VM
    end
```

## 10. Design rules that hold across milestones

- **Processes share state, not calls.** A process can restart without the others noticing beyond a gap in its own output.
- **Postgres is the record; Redis is a cache and a doorbell.** Nothing that matters for money may exist only in Redis or only in a Pub/Sub message.
- **One fresh CCXT instance per stream session**, discarded on failure. Never reconnect a CCXT instance; never call public `Watch*` on the long-lived one.
- **Venue facts come from the venue's own fields** (asset class, trading status, order limits, funding interval), checked by an integration test that fails when the venue adds something new.
- **No size is rounded to pass a check.** Every order is checked by `ordersize` first, and in M2 by the order guard.
- **Fail closed.** Unknown asset class, unknown trading status, stale quote, unknown funding interval, stale account stream (M2): the pair or the automatic path is left out, never guessed.
- **Production is isolated** (separate GCP project and keys). Agents plan; the owner applies.
