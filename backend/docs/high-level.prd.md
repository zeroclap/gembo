# Product Requirements Document: Gembo

**Version:** 1.0.0
**Date:** 2026-12-17
**Status:** Current. It replaces v0.1 (2026-03-20), a monitoring-only design that listed trading, a database and authentication as non-goals. All three are built.

> **How to read this.** It says what Gembo must do, why, and where each part stands. How it is done lives next to the code: package docs, the READMEs of the binaries, and [`AGENTS.md`](../../AGENTS.md). What is current, and the order of work, are the open epics ([#158](https://github.com/zeroclap/gembo/issues/158) now) and the [milestones](https://github.com/zeroclap/gembo/milestones). `#123` is an issue of this repository.
>
> Every requirement has one of these statuses:
>
> | Status | Meaning |
> |---|---|
> | **Built** | On `main`. |
> | **In progress** | An open pull request, or an open epic whose decisions the owner has made. |
> | **Proposal** | An open spike. A spike is a question: until the owner turns its findings into an epic, what it says is a proposal, not a decision, and nothing else in this document relies on it. |
> | **Not planned** | Decided against, or dropped. |

---

## 1. Overview

Gembo is an operator-run tool for **cross-exchange perpetual-futures arbitrage**. It watches USDT perpetuals on several venues and finds two kinds of opportunity:

- **Funding:** hold a long on the venue whose funding rate is lower and a short on the one where it is higher, and collect the difference each time funding is paid.
- **Spread:** buy on the venue where the contract is cheaper, sell it where it is dearer, and close both when the gap has closed.

The operator checks an opportunity against what it would really cost, opens the two-legged position, watches it, closes it, and reads what it earned **net of fees and funding, checked against the venues' own records**.

### 1.1 Why it exists

A venue's own screen shows one venue. Whether a pair is worth trading depends on both venues' quotes being fresh and being the same instrument, on fees, on what the books can fill, and on what the pair has actually paid rather than what its current rate extrapolates to. Trading it with real money needs limits that hold when the operator is wrong or absent, and a record of every decision.

### 1.2 Principles

1. **Stages, each trusted before the next:** observe one venue correctly → observe across venues correctly → read own accounts → execute with hard safety limits → run in production.
2. **Measure, never guess.** A figure the data does not give is null with its reason, never a zero or an estimate. A change to exchange or CCXT code ships with an integration test for each call and an e2e run against the real public APIs, because API drift is expected.
3. **Safe by default.** Everything that can send an order is off until someone switches it on, and a missing limit refuses, never means "no limit".
4. **CLI first.** `gembo` is the operator's surface. The UI is frozen.
5. **Latency matters, within reason.** Measure first. No large infrastructure or complexity for a marginal gain.

---

## 2. Users and context

- **The operator** is the owner or a small team they trust, working from a terminal with `gembo`. There are no customers, no billing and no multi-tenancy. Users exist so that a session and its positions have an owner; the one right beyond signing in is whether a user may clear the kill switch.
- **Agents plan; the owner applies.** Production is isolated, in its own GCP project with its own credentials, and only the owner applies its infrastructure and creates its keys.
- **There is no sandbox or staging environment.** Private behaviour is tested with real orders on dedicated, capped CI test accounts, started only by the owner.
- **Real money.** Nothing in this document authorizes deployment, private-account access or trading beyond what the owner approves issue by issue.

---

## 3. Goals and non-goals

### 3.1 Goals

| # | Goal | Status |
|---|---|---|
| G1 | Correct, fresh public market data for Bybit, Binance, OKX and Gate | Built |
| G2 | Opportunities an operator can trust, with the costs and the evidence beside them | Built |
| G3 | Open, hold and close two-legged positions on Bybit, Binance and OKX, within hard limits | Built, tested on CI test accounts only |
| G4 | Know what a position earned, net, and prove it against the venues | Built; two funding questions open (§5.5) |
| G5 | Do all of it from `gembo` | Built |
| G6 | Run in production, on demand at first, then 24/7 | **In progress**, M3 (#158); nothing is deployed yet |

### 3.2 Non-goals

- **Trading on Gate, HTX or Aster.** They have no trading adapter, and HTX and Aster are in no opportunity.
- **Moving funds:** withdrawals and transfers of any kind. Gembo only adds margin to a leg; removing margin is always refused.
- **Holding positions while production is down.** Before stopping the VM or a trading service the operator checks that nothing is open; nothing enforces it (#158, decision 5). Exchange-side protective orders are out of scope unless that decision changes.
- **The web UI.** It is frozen, and the interactive terminal app (#101) is frozen with it.
- **Alerts and observability.** Dropped on 2026-12-10 (#77); the owner will handle them separately later.
- **Multi-tenancy, billing, roles** beyond the right to clear the kill switch.
- **Backward compatibility.** There are no users to break, so an old shape is removed outright and a bad input is an error, not a fallback.

---

## 4. At a glance

| Area | Status | Where it is described |
|---|---|---|
| Public market data, four verified venues | Built | §5.1 |
| Funding and spread opportunities, with depth, simulation and what was paid | Built | §5.2 |
| Exit spread and book round trip on opportunities | **In progress**, epic #228 | §5.2 |
| Open, close, resize and margin, with sizing and impact checks | Built | §5.3 |
| Deals: the offer, the request and a timeline for every position | Built | §5.3 |
| Armed entry: a deal that `position-manager` opens by itself | Built, **off by default** | §5.3 |
| Telling a liquidated leg from one closed by hand | **In progress**, #221 (PR #227) | §5.3 |
| Order guard, startup refusals, authentication | Built | §5.4 |
| Net P&L, ledger reconciliation, deal reports | Built | §5.5 |
| `gembo` covers every API route | Built | §5.6 |
| CI, live public e2e, private CI on test accounts | Built; live and private runs are started by hand | §5.7 |
| Production on GCP, on demand | **In progress**, M3 (#158) | §5.8 |
| Production 24/7 | Later, not started | §5.8 |
| The proposals of §9 | **Proposal** | §9 |

---

## 5. Requirements

### 5.1 Market data — Built

- Collect markets, tickers and funding rates of USDT perpetuals from **Bybit, Binance, OKX and Gate**, the venues Gembo verifies. HTX and Aster are configured, but their contracts have no asset-class or trading-status rule and so appear in no opportunity. A KuCoin adapter exists and is not registered.
- Public data needs no credentials. Credentials live only in the database, encrypted.
- Normalize every venue into one domain model. Money is a decimal, never a float, and is a string in JSON. A response is `{ data, error, ts }`.
- A ticker carries the best bid and ask, the last price and, where a venue's unit has been checked, the sizes at the best prices and the 24 h change. A value that is not verified for a venue is null, not assumed.
- A contract's trading status and asset class (`crypto` or `tradfi`) come from the venue's own fields, never from CCXT's `active` flag, which is true for pre-market contracts on three of the four venues.
- A broken or silent public stream is replaced, never reconnected in place, and Bybit, Binance, OKX and Gate are checked by forcing outages (`make reconnect-check`; HTX is not covered).
- Keep the last 7 days of funding settlements of every USDT perpetual that can still pay. The venues are the system of record: after a flush or a Redis restart the collector reads the history again, and a span that is not covered is unknown, never "nothing paid".
- Read an order book only for the request that needs it: one public call per venue, never cached or stored.
- Quote quality is policy. By default a ticker older than 10 s, a funding rate older than 150 s, an exchange clock more than 2 s ahead and a book older than 60 s are not used; the same limits apply to opportunities, to the API and to automatic closes.
- **Verification:** every venue has an integration test per CCXT call and a recording of the raw replies, so that a replay e2e covers it without network. Live runs need non-US egress for Bybit and Binance.

### 5.2 Opportunities — Built

- **Pairing is conservative.** Two contracts are paired only when they are verified to be the same instrument, in the same asset class, both trading and not pre-market, with a known funding interval and usable quotes on both venues. A pair that cannot be proven is left out.
- **Funding opportunities:** long the venue with the lower 8 h-equivalent rate, short the other; the net APR after fees; the size at the best bid and ask.
- **Spread opportunities:** buy at the lower ask, sell at the higher bid, minus the round trip's taker fees.
- **Each opportunity has an identity** (strategy, symbol, direction) **and a version**, a hash of its terms, so that a position can later be compared with the offer it was opened on.
- **What the pair has actually paid** over 24 h, 3 d and 7 d, how often it paid the wrong way, and whether that history is complete. It is shown, filtered and sorted on in `gembo`; it changes nothing the API ranks or recommends. A window the stored history does not cover is null with a reason.
- **Depth.** For one pair, the API reads both books and reports what a size would really fill at, the impact from the middle of the book and the entry and exit spreads at that size. It reads under a per-venue budget of about a tenth of the venue's limit, and is refused with 429 beyond it, so that a script cannot spend the collectors' budget. A thin book warns; it refuses an open only against a maximum impact the request names.
- **Simulation.** For a size and a hold time, the expected P&L of a funding or spread opportunity, with the costs of going in and out. It warns when its projection assumes a rate that was not paid recently.
- **TradFi perpetuals** (stocks, commodities, indices, currencies) are paired inside their own class, so they already appear. Whether they should be tradable, and how market hours should change anything, is a **proposal** (#165).
- **In progress, epic #228 (owner decisions D1–D4 on #160):** serve, next to the entry spread, the **exit spread** and the **book round trip** (what opening and closing at once loses to the two books' widths, before fees), so that a pair with wide books stops looking better than it is. Read-only; ranking, `recommended` and every deal bound stay as they are.

### 5.3 Positions and execution — Built on Bybit, Binance and OKX

**Opening**
- A **preflight** says whether an open would be accepted and why not, and agrees with what the server then does.
- A size is given as a quantity or as an amount of money. Every order is checked against the venue's own limits (minimum amount, step, cost floor) before anything is sent, and a size is never rounded to make it pass. The one exception is a size in money, which has no quantity until it is converted at a price, so each order is floored to whole steps and never trades more than was asked.
- An open may be **stepped**, and may carry bounds that refuse it: a minimum net APR or net spread, a maximum age of the offer, and a **maximum impact**. A bound is held against the offer the server reads itself, never against what the client echoes.
- A leg of a pair is never opened without the other: both legs are approved together or neither is sent.

**Holding and closing**
- Close one position or all of them (`flatten`), increase or reduce a size, and add margin.
- Automatic paths **protect what is open**: closing the remaining leg when one is gone, rebalancing, closing a spread position at its target or stop-loss, and reconciling after a restart. Each has its own switch, all off by default. While the position feed is stale the reactor's and the spread monitor's are held; reconciliation after a restart is not.
- A close is never held back by the kill switch or a cap, and never waits on a book.

**Deals**
- Every position has a **deal**: the typed offer it was opened on, the request that opened it, and an append-only timeline of the decisions nothing else records. A refused open made with `POST /v1/deals` is kept as a deal, within bounds, with the rule that refused it.
- **Armed entry:** a deal armed with a minimum edge, a maximum impact and an expiry of at most 24 hours is opened by `position-manager` when its conditions are met. It is the one automatic path that **opens**, so it has a switch of its own, off by default, which only the owner switches on. What would keep the open from being sent holds the deal armed; only a claim spends it. This is a built epic (#206); it does not depend on the proposals of §9.

**Orders**
- Every order carries a client order ID, derived from position, leg, action and step, and is stored before it is sent. A call whose result is unknown is looked up by that ID, and an order that opens or increases exposure is never sent twice.
- Only `position-manager` sends orders. The API validates and signals it.

**In progress (#221, PR #227):** the position feed says only that contracts are gone. Whether the venue took them (a liquidation or an auto-deleveraging) is read afterwards from its trades, by a client that sends nothing, so that a liquidated leg is told apart from one closed by hand. The venues' values for it are the documented ones and have not been seen from a real liquidation.

### 5.4 Safety — Built

- **One order guard** is the only way to a venue. Mode `off`, `dry_run` or `live` (`off` as committed); a kill switch; six caps per `GEMBO_ENV` profile (order and leg notional, leverage, daily realized loss, gross notional per venue, open positions); a switch per automatic path. A missing cap refuses. Any signed-in user may halt; clearing the switch needs the right to. See [`internal/pkg/orderguard/doc.go`](../internal/pkg/orderguard/doc.go).
- **Refuse to start unsafe.** Outside `dev`, a binary refuses to start, naming the setting, without its secrets or with a development value or an unencrypted stored credential.
- **A stale feed holds automatic orders.** Each credential's position stream is replaced when it fails and backed by a REST read every 15 s; while a feed is not current, the automatic orders that decide from it are held, with a warning that names the venue and the credential and nothing of the account.
- **Authentication.** A token carries an id, an issue time and an expiry. It can be ended (logout) and every token of a user can be ended at once; a deleted user's token is refused on its next request. If the denylist cannot be read, no token is accepted.
- **Exchange keys** are stored only in the database, encrypted at rest. `gembo` never reads a key or a password from a flag or the environment, and neither appears in a log, an error or a file.
- **Real orders in tests only on the CI test accounts,** under the guard's `ci` caps, and only when the owner runs them.

### 5.5 Results — Built, with two open questions

- **Net P&L per position,** from the venues' own trades, never from what an order reply said: price P&L, fees and funding, against the expected P&L. A missing fill or a fee with no recorded price makes the report incomplete and names why; nothing is estimated.
- **Reconciliation** with each venue's own ledger (Bybit's transaction log, Binance's income, OKX's bills) and with each account's equity. A row that matches no position is shown as unowned, and a span that was not read says so instead of counting zero.
- **Deal reports.** One deal shows the offer, what was promised, what happened and what it earned; a report groups and adds deals up. Both read the same per-deal figures, so they cannot disagree.
- **Open before the first live position (#158):** Bybit funding is probably recorded with the wrong sign, and OKX funding may be counted as price P&L. Neither has been seen on a real funding bill, and both affect whether P&L can match the venues.

### 5.6 Operator interface — Built

- **`gembo`** is a thin client of the API with no database, Redis or venue access, and sends no order itself. **Every API route has a command or a stated reason**, enforced by a test, so the CLI cannot silently fall behind the API.
- It covers sign-in and a named current API (which it announces before it sends anything), exchange keys and balances, market data, opportunities and their simulation, positions, deals and their reports, P&L and reconciliation, the order guard, flatten and health. Every command has `-json`, and the ones that show live data have `-watch`.
- Anything that trades, moves margin or deletes asks first, naming the API; `-yes` is for scripts.
- **Web UI** — frozen; it reads the API and nothing new is built for it. **Terminal app** (#101) — frozen until the owner unfreezes it.

### 5.7 Verification — Built

- **Every pull request:** build, vet, race-detector tests, lint, vulnerability scan, the CLI run against the real handlers, and a replay e2e per venue that must fail on doctored recordings.
- **Live public checks** need a non-US address. The live e2e runs in a CI job on a push to `main` that touches market data, or by hand; `make test-integration` and the reconnect checks are run by hand. Nothing runs on a schedule.
- **Private checks** (`make e2e-private`, the private integration tests, the position-stream reconnect check, a read-only smoke check, and the flatten command) run in a CI job in GCP that holds the test accounts' keys. They send **real orders**, always end flat, and run only when the owner starts them or approves a labelled pull request. A change to a private call is accepted only with them.

### 5.8 Deployment and operation

- **Local:** a Docker Compose stack for development, with `GEMBO_ENV=dev`. Built.
- **Production on demand — In progress, M3 (#158).** A separate GCP project set up by Terraform that the owner applies: one VM with the services in Docker Compose, images pinned by digest, a fixed IP for the venues' key allowlists, no public ports, access through IAP, secrets in Secret Manager and Postgres on Neon's free tier in an EU region. The owner starts it to work and stops it afterwards, with Make targets and a runbook, not `gembo` commands. It starts in mode `off`. Nothing of it exists yet: release images and backups (#76) are in review (#129), the project (#75) has not started, and the keys and the first-live checklist (#79) are the owner's.
- **Production 24/7 — Later.** It needs a paid database plan, observability, and a way to deploy and maintain it with positions open, none of which is started.

---

## 6. Non-functional requirements

| Area | Requirement |
|---|---|
| **Freshness and latency** | Opportunities use only quotes within the limits of §5.1. Measured on 2026-12-02 (#33), a price change took about 1.5 s on Bybit and OKX and about 3.4 s on Binance to show in an opportunity. Whether to cut it is a **proposal** (#166). |
| **Precision** | Decimal arithmetic everywhere money is handled. |
| **Honesty of figures** | A figure the data does not give is null with its reason. A list that was cut says so. |
| **Security** | No secret in the repository, which is public. Exchange keys are encrypted at rest and only in the database. A token is sent only to the API that issued it, and plain `http` only to this machine. |
| **Independence** | The collectors, API, worker and position manager are separate processes that talk through Redis and Postgres. A credential change needs no restart. |
| **Cost** | Free tiers while testing; a stopped production VM costs little. |
| **Compatibility** | None promised yet (§3.2). |

---

## 7. Success measures

M1 to M5 are the repository's [milestones](https://github.com/zeroclap/gembo/milestones).

| Stage | Measure |
|---|---|
| M1, M5 and #9: observation | The public e2e passes per venue, live and in replay, and what is served matches what the venue says. |
| M2: execution | CI opens and closes a minimum-size position across each pair of the three venues on the test accounts, both venues end flat, and net P&L matches the venues' ledgers. **Done on 2026-12-11 (#64), after a passing private e2e run on 2026-12-10.** |
| M3: production | The owner applies the Terraform, the stack starts in mode `off` with nothing reachable from the internet, a release runs by version and rolls back, a backup restores, and the **first live position closes with net P&L that matches the venues**. |
| M4: the operator's test | The owner finds an opportunity, checks it against the venues' own screens, opens it at minimum size in production, holds it, closes it and judges its net P&L, using only `gembo` and those screens. Built; it can run only after M3. |

---

## 8. Decisions about v0.1's unbuilt items

v0.1 described two things that were never built. They are **not planned**; the owner confirms this by merging the pull request that carries this document.

| Item | Decision | Why |
|---|---|---|
| **A WebSocket ticker stream per exchange** (v0.1 §8.1) | Not planned. | The only socket is `/v1/arbitrage/ws`, the live feed of one pair, for the frozen UI. `gembo` watches by polling (`-watch`, #122), and the terminal app's plan reads opportunities, not tickers. Nothing needs the stream, and a new one adds a fan-out to keep correct. Reopen when a client needs it. |
| **Prometheus `/metrics`** (v0.1 §11) | Not planned. | Observability and alerts were dropped for now (#77) and are the owner's separate, later decision, which would choose the tool. The structured JSON log (`log/slog`) stays. |

---

## 9. Proposals (open spikes, no decision)

Each is a question the owner has asked, with findings or an outline in its issue. None is planned or scheduled, and nothing built depends on one. A proposal becomes a requirement only when the owner turns it into an epic.

| Spike | Question | State |
|---|---|---|
| [#156](https://github.com/zeroclap/gembo/issues/156) | Would the opportunities Gembo shows have made money net of fees, slippage and funding, and how long does an edge last? Needs a history of opportunities and quotes. | Scope and a storage design are posted. The owner does not plan to build it soon (#167). |
| [#157](https://github.com/zeroclap/gembo/issues/157) | Trading modes (manual, semi-automated, automated) and strategies: exits that react to the funding flipping, margin and liquidation watching, proposals for confirmation. | Five product directions are outlined; needs owner decisions before any build. Automated funding strategies depend on the question of holding positions while production is down. |
| [#163](https://github.com/zeroclap/gembo/issues/163) | Wait-for-spread execution: enter and exit in chunks while the market is at a target spread. | Needs owner decisions before any build. It lists a gap worth fixing either way: the price-bound and slippage checks of a stepped open do not look at the quote's age. |
| [#164](https://github.com/zeroclap/gembo/issues/164) | Spot–perp and perp–spot arbitrage. | Findings are posted (2026-12-17) and recommend one shape, long spot and short perp, with its holding period decided first. Needs owner decisions before any build. Gembo handles only perpetuals today. |
| [#165](https://github.com/zeroclap/gembo/issues/165) | TradFi perpetuals: what changes while the underlying market is closed, and should they be tradable at all? | Open; no findings yet. They are paired today. |
| [#166](https://github.com/zeroclap/gembo/issues/166) | Cut the delay from a price change to an opportunity. | Open. Its faster figures are estimates; nothing is built or tested. |

---

## 10. Open questions and risks

- **Funding P&L before the first live position:** the Bybit sign and the OKX classification (§5.5).
- **Holding a funding position.** A funding position earns only across funding times, but production does not hold positions while it is down. Whether to keep it up, or to put exchange-side stops on each leg, is open (#158, decision 5) and blocks any automated funding strategy.
- **Every private call is exercised only on small test accounts.** A venue's liquidation values and funding bills have not been seen on a real account.
- **24/7 production** needs a paid database plan (a free tier's compute hours run out), observability, and a deploy path that works with positions open.

---

## 11. Where the detail lives

| Topic | Where |
|---|---|
| Direction, milestones, order of work | the open epics and the [milestones](https://github.com/zeroclap/gembo/milestones), starting with [#158](https://github.com/zeroclap/gembo/issues/158) |
| Owner operating constraints, and the rules for changing the code, per area | [`AGENTS.md`](../../AGENTS.md) |
| Order guard | [`internal/pkg/orderguard/doc.go`](../internal/pkg/orderguard/doc.go) |
| P&L, reconciliation, depth, funding history | the package docs of `internal/pkg/pnl`, `reconcile`, `depth` and `fundinghistory` |
| Operator CLI | [`cli/cmd/gembo/README.md`](../../cli/cmd/gembo/README.md) |
| Public e2e, reconnect checks, private e2e | the READMEs under `backend/cmd/` |
| Test accounts and the private CI job | [`infra/ci-private/README.md`](../../infra/ci-private/README.md), [`infra/ci-egress/README.md`](../../infra/ci-egress/README.md) |
| Decisions and reports | the linked issues: [#158](https://github.com/zeroclap/gembo/issues/158) (production), [#64](https://github.com/zeroclap/gembo/issues/64) (trading on test accounts), [#123](https://github.com/zeroclap/gembo/issues/123) (CLI) |
