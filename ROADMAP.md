# Gembo roadmap

> **Status (2026-12-17):** M1, M2 and M5, and [#9](https://github.com/zeroclap/gembo/issues/9), are done. M4 is built and waits for production to run its live test. **Now: M3, production on demand ([#158](https://github.com/zeroclap/gembo/issues/158)).** The owner approved the plan in [#64](https://github.com/zeroclap/gembo/issues/64) on 2026-12-03 and split production off into #158 on 2026-12-11. Nothing here authorizes deployment, private-account access, or trading beyond what the owner approves issue by issue.
> Task details and decisions live in the linked issues, not in this file. The product itself is described in [`backend/docs/high-level.prd.md`](backend/docs/high-level.prd.md). The 2026-11-04 baseline this roadmap started from is the report on [#1](https://github.com/zeroclap/gembo/issues/1).

## Product direction

Gembo is an operator-run tool for **cross-exchange perpetual-futures arbitrage**: funding-rate and price-spread opportunities. It is built in stages, and each stage must be trustworthy before the next one starts:

**observe one venue correctly → observe across venues correctly → read own accounts → execute with hard safety limits → run in production.**

The PRD (v1.0) describes the product as it is. Where it and this file differ on what is decided, the linked issue wins.

### Operating constraints (owner-stated)

1. **Real money.** Production is isolated: a separate GCP project and separate credentials. Agents plan; the owner applies.
2. **API drift is expected.** Every change to exchange or CCXT code ships with an integration test for each API call and an e2e scenario run against the real public APIs.
3. There is no sandbox or staging environment.
4. **CLI-first.** UI work is frozen until the owner explicitly unfreezes it. The owner reconfirmed this on 2026-11-04, and again for the terminal app on 2026-12-08 ([#101](https://github.com/zeroclap/gembo/issues/101)).
5. Code documentation lives next to the code. Reports and other non-product artifacts go in GitHub issues.
6. **Latency matters, within reason.** Measure first. Do not accept large infrastructure or complexity for marginal gains.
7. Tooling: Go, GitHub Issues/Projects/Actions, Copilot CLI agents, GCP + Terraform, and free-tier Postgres (Supabase or similar) during beta.

## Done

### M1: trustworthy read-only Bybit market data ([milestone](https://github.com/zeroclap/gembo/milestone/1))

`make e2e-public EXCHANGE=bybit` gives a verified answer to *"is Gembo's Bybit perpetual market data correct and fresh right now?"*. Its replay form, run on recorded fixtures, gates every pull request that changes the backend. Its live form needs non-US egress and runs on a push to `main` that touches market data, or by hand; its schedule was switched off by the owner. Issues #2–#8, closed 2026-11-30. It now covers Binance, OKX and Gate as well.

### Correct cross-exchange observation ([#9](https://github.com/zeroclap/gembo/issues/9))

Funding and spread opportunities between Bybit, Binance, OKX and Gate pair only verified instruments with known funding intervals and usable quotes. Exchange-to-opportunity latency is measured by stage (#33). Closed 2026-12-03.

### M2: trade on test accounts, verified in CI ([#64](https://github.com/zeroclap/gembo/issues/64), [milestone](https://github.com/zeroclap/gembo/milestone/2))

Closed 2026-12-11. CI opens a position across two venues on dedicated test accounts, closes it, confirms both venues end flat and checks its net P&L against the venues' records, with limits at each venue and in Gembo. It rests on the order guard, client order IDs, a position feed that holds automatic orders while stale, net P&L reconciled with each venue's ledger, and the `gembo` CLI. The private e2e passed on 2026-12-10. Nothing runs on a schedule or on push: the owner starts it. **Production setup continues in #158.**

### Also done, outside a milestone

- **Order book depth at the size traded** ([#173](https://github.com/zeroclap/gembo/issues/173), from spike #162): simulations, preflights and a maximum impact read the books of one pair.
- **Deal traceability** ([#206](https://github.com/zeroclap/gembo/issues/206), from spike #205): every position has a deal that records the offer, the request and a timeline, with reports on top, and an armed entry that is off by default.

### M5: funding actually paid, next to the current rate ([#167](https://github.com/zeroclap/gembo/issues/167), [milestone](https://github.com/zeroclap/gembo/milestone/5))

Closed. Every funding opportunity carries what the pair has paid over 24 h, 3 d and 7 d, how often it paid the wrong way and whether that history is complete, and `gembo` filters and sorts on it. Public data only: no keys, no orders. Ranking and `recommended` are unchanged.

## Now: M3, production on demand ([#158](https://github.com/zeroclap/gembo/issues/158), [milestone](https://github.com/zeroclap/gembo/milestone/3))

**Outcome:** production runs in an isolated GCP project, set up by Terraform. The owner opens and closes a first live position there with `gembo`, and its net P&L matches the venues' records. While testing, the owner starts it to work and stops it afterwards; a stopped VM costs little and the database stays up.

**Scope** (issues, in order):

- [#75](https://github.com/zeroclap/gembo/issues/75): the production GCP project: one VM, a fixed IP for the venues' allowlists, no public ports, access through IAP, secrets in Secret Manager, Postgres on Neon's free tier in the EU. Written by agents, **applied by the owner**. Starting and stopping are Make targets in `infra/prod/` and a runbook, not `gembo` commands.
- [#76](https://github.com/zeroclap/gembo/issues/76): release images, deploy by version, and database backups. In review ([#129](https://github.com/zeroclap/gembo/pull/129)); its last acceptance point needs #75.
- [#79](https://github.com/zeroclap/gembo/issues/79): production keys and the first-live checklist, **run by the owner**.

**Check before the first live position:** Bybit funding is probably recorded with the wrong sign, and OKX funding may be counted as price P&L. Neither has been seen on a real account, and both affect whether P&L can match the venues. No issue tracks them yet.

**Acceptance:**

- The owner applies the Terraform, the stack starts in mode `off`, and nothing is reachable from the internet.
- A stop and start works, and after a reboot the stack is healthy with nothing done by hand.
- A release built by CI runs on the VM by version, rollback works and a backup restores.
- The owner completes the first-live checklist, and the first live position is opened and closed with net P&L that matches the venues.

**Non-goals:** 24/7 operation, which is a later stage; holding positions while production is down (before stopping, the owner checks that nothing is open; nothing enforces it); alerts and observability, which the owner will handle separately; trading on Gate, HTX or Aster; exchange-side protective orders; withdrawals or transfers; the UI. Dropped from this milestone: `gembo env up` and `down` ([#78](https://github.com/zeroclap/gembo/issues/78), 2026-12-08) and alerts ([#77](https://github.com/zeroclap/gembo/issues/77), 2026-12-10).

**Dependencies:** M2 is done. The owner applies the Terraform, makes the `gembo-*` packages public after the first release, and creates the production keys and the `prod` cap profile.

## Next: M4, the live opportunity test from the CLI ([#123](https://github.com/zeroclap/gembo/issues/123), [milestone](https://github.com/zeroclap/gembo/milestone/4))

**Outcome:** the owner finds a funding or spread opportunity, checks it against the venues' own screens, opens it at minimum size in production, holds it, closes it and judges its net P&L, using only `gembo` and those screens: no `curl`, no web UI.

**State:** built. Its epic, the CLI covering every API route ([#123](https://github.com/zeroclap/gembo/issues/123)), is closed, with all eight issues of the milestone (#122, #130–#136). What is left is the owner's live run.

**Dependencies:** M3 and the first-live checklist (#79).

## Agreed, not scheduled

- **Exit spread and book round trip on opportunities** ([#228](https://github.com/zeroclap/gembo/issues/228), from spike #160, decisions made): show what closing a pair would cost next to its entry spread. Read-only. Two independent tasks.

## Later

Each item needs its own owner decision before work starts.

- **24/7 production.** Before it: a paid database plan (a free tier's compute hours run out), observability and alerts, and a way to deploy and maintain production with positions open.
- **The interactive terminal app** ([#101](https://github.com/zeroclap/gembo/issues/101)) and **the web UI.** Both are frozen until the owner unfreezes them.
- **Funding positions held across sessions.** Needs the decision on positions while production is down, with exchange-side stops per leg or a small always-on part.

## Proposals: open spikes, not decisions

A spike is a question. Until the owner turns its findings into an epic, what it says is a **proposal**: nothing in this roadmap or the PRD depends on it, and none of it is scheduled. When one is accepted it moves up to Agreed, with its decisions recorded in its epic.

| Spike | Question |
|---|---|
| [#156](https://github.com/zeroclap/gembo/issues/156) | Would the opportunities shown have made money net of fees, slippage and funding, and how long does an edge last? (The owner does not plan to build it soon.) |
| [#157](https://github.com/zeroclap/gembo/issues/157) | Trading modes and strategies: manual, semi-automated, automated; exits and risk watching first. |
| [#163](https://github.com/zeroclap/gembo/issues/163) | Wait-for-spread execution: enter and exit in chunks while the market is at a target spread. |
| [#164](https://github.com/zeroclap/gembo/issues/164) | Spot–perp and perp–spot arbitrage. Findings are posted and recommend long spot, short perp, holding period first; no decision. |
| [#165](https://github.com/zeroclap/gembo/issues/165) | TradFi perpetuals: market hours, corporate actions, and whether they should be tradable. |
| [#166](https://github.com/zeroclap/gembo/issues/166) | Cut the delay from a price change to an opportunity. Its faster figures are estimates. |

## Forecast: M3

| | |
|---|---|
| **Scope** | #75, #76, #79 (#158) |
| **Engineering effort** | P50 4 / P90 8 working days, estimated while #77 and #78 were still in scope, so likely high |
| **Owner and external wait** | Applying the Terraform, the production keys, the `gembo-*` packages made public, the first-live checklist, and PR reviews. We cannot estimate it |
| **Confidence** | Low. Production has never been applied, and the two funding P&L questions are unanswered |
| **Evidence** | M1 was forecast at P50 3 weeks and took 26 days. M2 was forecast at P50 6 / P90 12 working days of engineering, was approved on 2026-12-03 and closed on 2026-12-11 |
| **Main risks** | The first apply on a new project, the venues' allowlists and key restrictions, and P&L differences between Gembo and the venues' ledgers on the first real funding bills |

## Review cadence

Review this file when a milestone closes, or when the owner asks. Update it in the same PR as the work that changes it. Changes of direction need owner approval in an issue.
