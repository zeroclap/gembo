# Gembo roadmap

> **Status:** M1 and [#9](https://github.com/zeroclap/gembo/issues/9) are done. The owner approved the Now and Next work in [#64](https://github.com/zeroclap/gembo/issues/64) on 2026-12-03. Nothing here authorizes deployment, private-account access, or trading beyond what the owner approves issue by issue.
> The baseline evidence is in the report on [#1](https://github.com/zeroclap/gembo/issues/1). Task details and decisions live in the linked issues, not in this file.

## Product direction (proposed)

Gembo is an operator-run tool for **cross-exchange perpetual-futures arbitrage**: funding-rate and price-spread opportunities. It is built in stages, and each stage must be trustworthy before the next one starts:

**observe one venue correctly → observe across venues correctly → read own accounts → execute with hard safety limits.**

As product direction, this replaces the monitoring-only scope of [`backend/docs/high-level.prd.md`](backend/docs/high-level.prd.md) (v0.1). The PRD remains the reference for the market-data foundation.

### Operating constraints (owner-stated)

1. **Real money.** Production is isolated: a separate GCP project and separate credentials. Agents plan; the owner applies.
2. **API drift is expected.** Every change to exchange or CCXT code ships with an integration test for each API call and an e2e scenario run against the real public APIs.
3. There is no sandbox or staging environment.
4. **CLI-first.** UI work is frozen until the owner explicitly unfreezes it. The owner reconfirmed this on 2026-11-04.
5. Code documentation lives next to the code. Reports and other non-product artifacts go in GitHub issues.
6. **Latency matters, within reason.** Measure first. Do not accept large infrastructure or complexity for marginal gains.
7. Tooling: Go, GitHub Issues/Projects/Actions, Copilot CLI agents, GCP + Terraform, and free-tier Postgres (Supabase or similar) during beta.

## Where we are (baseline, 2026-11-04)

This is a summary of the report on #1.

- **Works:** all 8 binaries build, and `go vet` and `go test -race` pass. Public market data for Bybit, Binance, Gate, and HTX flows from collector to Redis to API.
- **Broken:**
  - OKX WebSocket tickers fail (OKX is retiring port 8443; the pinned CCXT treats the notice as fatal).
  - Arbitrage output is not trustworthy: suspected instrument-identity collisions produce spreads of up to 199%, funding is mis-normalized when the interval is unknown, and quotes up to 59 s old are accepted.
  - Lint shows 45 issues, govulncheck shows 4 vulnerabilities, `go.mod` is not tidy, the Dockerfile targets binaries that don't exist, and the frontend type check fails.
- **Never exercised:** private account data, the position manager (which places real market orders), and Postgres. CI, a dry-run mode, a kill switch, and notional caps do not exist.

## Done: M1, trustworthy read-only Bybit market data ([milestone](https://github.com/zeroclap/gembo/milestone/1))

`make e2e-public EXCHANGE=bybit` gives a verified answer to *"is Gembo's Bybit perpetual market data correct and fresh right now?"*. The same check gates relevant PRs, runs on a schedule and reports failures as issues. Issues #2–#8, closed 2026-11-30.

## Done: correct cross-exchange observation ([#9](https://github.com/zeroclap/gembo/issues/9))

Funding and spread opportunities between Bybit, Binance, OKX and Gate pair only verified instruments with known funding intervals and usable quotes. Exchange-to-opportunity latency is measured by stage (#33). Closed 2026-12-03. The HTX funding gap (#43) stays open on its own.

## Now: M2, trade on test accounts, verified in CI ([#64](https://github.com/zeroclap/gembo/issues/64), [milestone](https://github.com/zeroclap/gembo/milestone/2))

**Outcome:** CI opens a minimum-size funding or spread position across two venues on dedicated test accounts, watches it, closes it, confirms both venues end flat, and checks its net P&L against the venues' records. Limits apply at each venue and in Gembo.

**Scope:**

- **Safety:**
  - refuse to start with unsafe security configuration
  - one guard for every order: mode `off | dry_run | live`, a kill switch, caps, and a switch per automatic path
  - client order IDs
  - the spread auto-close fixes (#60, #61)
  - an account position stream that replaces failed sessions.
- **Verification:**
  - test sub-accounts at Bybit, Binance and OKX, with trading-only keys allowed only from a fixed CI IP
  - a CI runner in GCP that holds the keys
  - private integration tests, one per CCXT call
  - a private e2e.
- **Results:** fills, fees and net P&L per position, against the expected P&L, reconciled with each venue's ledger and account equity.
- **Operator:** a minimal `gembo` CLI for positions, halt and P&L.

**Acceptance:**

- `make e2e-private` passes on each pair of the three venues:
  - open, close, and both venues flat
  - net P&L matches the venues' ledgers
  - a cap refuses an order
  - the kill switch refuses an open but not a close
  - `dry_run` sends nothing.
- It runs when started by hand on `main`, and on a same-repo PR labelled for it once the owner approves. Nothing runs on a schedule or on push.

**Non-goals:** production, trading on Gate, HTX or Aster, venue demo or testnet accounts, and UI.

**Dependencies:** the owner sets up and funds the test accounts and applies the CI Terraform (#72).

## Next: M3, production on demand ([#64](https://github.com/zeroclap/gembo/issues/64), [milestone](https://github.com/zeroclap/gembo/milestone/3))

**Outcome:** the owner starts production when working and stops it afterwards. `gembo env up` starts it, reconciles, and reports what happened while it was down. `gembo env down` refuses while anything is open. It costs little while stopped.

**Scope:**

- a separate GCP project with one VM: Docker Compose, images pinned by digest, a fixed IP for the venues' allowlists, no public ports, access through IAP
- Postgres on Neon's free tier
- versioned releases and backups
- alerts
- a first-live checklist the owner runs.

**Acceptance:**

- An `up` and `down` cycle works on the production project.
- The owner completes the first-live checklist, and the first live position closes with net P&L that matches the venues.

**Non-goals:** 24/7 operation, holding positions while production is down (to revisit before holding funding positions across sessions), and withdrawals or transfers.

**Dependencies:** M2 is done, and the owner applies the Terraform and creates the production keys.

## Later: each item needs its own owner decision ([#10](https://github.com/zeroclap/gembo/issues/10))

**Scope:**

- **Single `gembo` operator CLI**, beyond the minimal one in #64.
- **UI unfreeze.**
- **PRD replacement.**

**Acceptance:** a decision issue is recorded for each item before any work on it starts.

**Non-goals:** anything not approved.

**Dependencies:** #64 for anything that places orders.

## Forecast: M2 and M3

| | |
|---|---|
| **Scope** | M2: 13 issues. M3: 5 issues (#64) |
| **Engineering effort** | M2: P50 6 / P90 12 working days. M3: P50 4 / P90 8, after M2 |
| **Owner and external wait** | Sub-accounts and verification at three venues, funding, keys, two Terraform applies, the `ci-private` GitHub Environment, and PR reviews. We cannot estimate it |
| **Confidence** | Low. The order paths have never run against a venue (#41), and venue ledgers are new ground. Recalibrate after the first private integration run (#73) |
| **Evidence** | M1 was forecast at P50 3 weeks and took 26 days. #9's 12 child issues were filed on 2026-11-30 and closed by 2026-12-03 while unblocked |
| **Main risks** | Venue onboarding and key restrictions, drift in CCXT's private calls, and P&L differences between Gembo and the venues' ledgers |

## Review cadence

Review this file when a milestone closes, or when the owner asks. Update it in the same PR as the work that changes it. Changes of direction need owner approval in an issue.
