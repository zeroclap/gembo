# e2e-public

Is an exchange's public perpetual market data (markets, top-of-book tickers,
funding rates) **correct and fresh right now**, as served by Gembo? One command
answers that, and the same command gates PRs (replay) and runs after merge (live).

```bash
cd backend
make e2e-public EXCHANGE=bybit              # live: the real exchange (needs non-US egress)
make e2e-public EXCHANGE=bybit MODE=replay  # replay: recorded fixtures, no network
go run ./cmd/e2e-public -h                  # flags, checks, exit codes
```

It needs `redis-server` (7+) in `PATH`. It needs no exchange or account
credentials, no Postgres, and no `.env`.

An opportunity pairs a symbol on two venues, so the opportunities that
`arbitrage-worker` builds and the API serves are checked by a run of their own,
over several venues at once (issue #238, see [Opportunities](#opportunities)):

```bash
make e2e-public-opportunities               # replay: every venue that has a recording, together
make e2e-public-replay-all                  # every venue on its own, then all of them together
```

## What it does

1. Starts a throwaway `redis-server` plus the real `market-data-collector` and
   `api` binaries on loopback ports with `GEMBO_ENV=ci`, and a random
   `AUTH_JWT_SECRET` and credential key per run.
2. Mints a JWT with that secret (the API runs without Postgres, so there is no
   login) and polls the API for a bounded window (`-window`, default 60 s live,
   10 s replay).
3. Reads the venue's funding history, then waits for the collector to have
   stored it for the required symbols, and in replay for every contract (at most
   6 minutes live, 30 s replay: live, the collector reads every contract of the
   venue within a budget).
4. Judges what was served and stored, prints a short evidence summary, and
   exits.

## What it checks

For each required symbol (default `BTC/USDT:USDT` and `ETH/USDT:USDT`):

| Area | Requirement |
|---|---|
| markets | Present; the symbol's base/quote/settle match; active perpetual; contract size > 0; amount step > 0; taker fee > 0 and maker fee non-zero (a negative maker fee is a rebate, which Gate publishes; zero is indistinguishable from missing) |
| tickers | At least `-min-tickers` (5) distinct valid observations in the window. Valid: `bid > 0`, `ask > 0`, `bid < ask`, exchange timestamp present, not in the future, age under `-max-ticker-age`. Any invalid or stale reading fails the run. `change_24h` (percent over a rolling 24 h) is served in at least one reading and every served value is within ±50. Every reading has a positive `bid_qty` and `ask_qty` (base units), each worth $1 to $50M at its price, which a size in contracts served as base units is not |
| funding | `interval_hours` known (never guessed), next funding time known, after the time the rate was fetched and within one interval of it, fetched under `-max-funding-age` ago, rate within ±5 % |
| history | The venue's funding settlements of the last 7 days, read through its adapter (see below): present, of this venue and symbol, at whole seconds inside the window, oldest first and one per time, rate within ±5 %, and no more than 8 h 15 min apart (1 h 15 min on Hyperliquid, which settles every hour) from the start of the window to its end. On Binance, which also serves every contract in one call, that call over a day must be in order and give the same settlements for each required symbol |
| history stored | What `market-data-collector` stored in Redis for each required symbol: a coverage of at least the last 7 days with no failed read, settlements that pass the same rules as the history above, and every settlement the e2e's own call returned (the same second live, within 2 min in replay, where each process moves the recording to its own start). `GET /v1/health` must report the venue; in replay every contract must be complete |
| readback | The market, ticker and funding the API serves equal the values the collector stored in Redis, field by field |

No route serves the settlements yet (issue #170 serves what a pair paid), so the
e2e makes the history call itself, on the adapter the collector is built with:
the live one, or the replay of the recording. It reads what the collector stored
from Redis, and its counts from health. Both are checked for Bybit, Binance, OKX,
Gate, Aster, Bitget and WhiteBIT; for any other venue the evidence says it
was not read.

The e2e does not trust the API's own `valid`/`stale`/`usable` flags: it
re-derives them from the raw fields, and a disagreement is itself a failure.
The API is started with the same age thresholds, so the flags and the e2e judge
by one rule.

Across the whole exchange it also reports counts (markets, tickers valid/stale/
invalid, funding rows with known / explicitly unknown interval). These are
evidence, with one exception: a funding row with an interval but no next funding
time is neither known nor explicitly unknown, and fails the run. A row with an
unknown interval (`interval_hours = 0`) is accepted outside the required symbols
because it is explicit: nothing downstream may normalize it.

When any interval is unknown, the evidence splits those rows by what the served
market list says about their symbol:

* `active_perpetual` is a gap in coverage and should be zero: look at the named
  symbols' raw rows.
* `dated_or_inactive` is listed as something else, for example a settling or
  delisted contract.
* `unlisted` is not in the list. The collector's `market_filter` (USDT
  perpetuals by default) applies to markets but not to funding rows, so dated
  futures land here, and so would an active perpetual outside the filter.

| Venue | Where the interval comes from |
|---|---|
| Bybit | `fundingIntervalHour` on the ticker row |
| Binance | `fundingIntervalHours` of `fundingInfo`, matched by symbol |
| Gate | `funding_interval` (seconds) on the contract row |
| OKX | no interval field: CCXT takes `fundingTime` to `nextFundingTime` of the same row |

Exit status: `0` all checks passed, `1` a check failed (including a collector or
API that crashed), `2` the run could not be carried out (bad flags, binary or
`redis-server` missing, interrupted).

### Evidence

Every run prints `=== e2e-public evidence ===`: per-symbol results, the age of
tickers when read, and the exchange-to-collector lag
(`received_at - source_time`) as p50/p95/max, plus the verdict. The exchange
totals count every ticker the venue serves as valid, stale or invalid (by
fault), with the p50/p90/p95/p99/max age of the valid and stale ones at that one
reading. On failure it also lists each violation with a count and keeps the tail
of the process logs, each line marked with `  | ` so that Cloud Logging stores it
as text.
The block ends with `=== end of e2e-public evidence: N lines ===`, where N is
the number of non-blank lines from the header to the line before it. A log that
can lose lines, such as Cloud Logging (which also keeps no blank lines), is read
until it holds exactly N: `.github/scripts/check-e2e-evidence.sh` does that for
the live job, and the step fails if the block never becomes whole (issue #45).
The lag and age distributions are what `quote_quality.max_ticker_age` (10 s) is
judged by; `internal/domain/quote_quality.go` says why that value.

## Opportunities

`e2e-public -opportunities` (`make e2e-public-opportunities`) starts the stack
with **several exchanges and `arbitrage-worker`** and checks what the API serves
in `GET /v1/arbitrage/funding` and `/spread`. It is a run of its own because one
venue's stack has no pair to build an opportunity from: the worker pairs a symbol
only when two venues have it. The venue runs above, their windows and their
doctored-fixture tests are unchanged.

In replay it runs every exchange that has a recording (`-exchanges a,b,c`
narrows it), each replayed from its own recording through
`GEMBO_E2E_REPLAY_DIR_<ID>` (the replay build only; a venue with none is not
served, and never served live). In live the exchanges must be named, and the run
needs the same non-US egress as a venue's. Nothing in CI runs it live: the live
job runs one venue per execution (`e2e-live.yml`). The `e2e-public` image carries
the worker so that it can be started from it. A live run with Bitget among the
exchanges needs `E2E_ARGS="-window 150s"`: its contracts have no trading status
until the sources of their index are read, and the worker sees it at its next
reload, so within the default minute its pairs may still be missing.

The run polls the opportunities of the required symbols for `-window` (default
10 s replay, 60 s live) every 100 ms, judging every row it reads, then reads both lists whole, by pages as `gembo` does, and
judges every row of them and the set. The definitions are written out in the e2e,
as for the venue checks, and not taken from the domain code that makes the
figures.

| Check | Requirement |
|---|---|
| pairs | For each required symbol (BTC and ETH) and each kind, **every pair of the run's exchanges has a row**. A pair that has none is `opportunity_missing`, naming it. When a process has died or a list could not be read, that is the finding and the pairs are not listed under it |
| legs | Both legs of a row hold a valid book (0 < bid < ask), are on the pair's two venues, and the venues are in the store's order (`exchange_a` before `exchange_b`) |
| entry spread | `open_spread` (funding) or `spread_pct` (spread) is what its quotes give: (short bid − long ask) over their midpoint, in percent, within 1e-9 |
| exit spread | `exit_spread` or `exit_spread_pct` is served and is what its quotes give: (short ask − long bid) over their midpoint. For a spread opportunity the long leg is the buy one and the quotes are `buy_bid`, `buy_ask`, `sell_bid` and `sell_ask` |
| exit > entry | The exit spread is strictly above the entry spread: closing cannot cost less than opening |
| book round trip | `book_round_trip` is served and is exactly the entry less the exit, so it is below zero |
| quote lag | **Replay only.** At each poll, the older of each row's two quotes is no more than `-max-quote-lag` (default 500 ms) behind the collector, at the 95th percentile of the readings (`quote_lag`). A row that carries a quote that new reflects every change older than that, so a change that took longer to be served shows as a lag above it. See below. |

**Quote lag** (issue #249) is how the run holds the worker to the time a change of
a quote takes to reach an opportunity. A replay re-emits the same bid and ask with
new times, so nothing in it would ever change an opportunity: with
`GEMBO_E2E_REPLAY_DRIFT=<symbols>` (set by the run to the required symbols; the
replay build only) the replay moves each of those quotes up by the width of its
book on every other emission and puts it back on the one between, every 200 ms.
The collector stamps each quote with the time it has it (`quote.received_at`),
and the run reads, at every poll, how long before that was the older quote of each
row it reads. It requires at least 20 changes of a quote to have been seen (a
check of quotes that do not move says nothing, `quote_lag_unmeasured`) and the
95th percentile of the readings to be within the limit. It measures the lag of
what is served at every poll rather than the age of each quote when it first
appears, because a worker that holds a symbol back (`min_symbol_interval`) still
serves fresh quotes, only rarely, and the second would not see it. A live run does
not check it: its quotes change as the venues please, and asking for it with
`-mode live` is an error; `-max-quote-lag 0` turns it off in replay. The evidence
block has a line for it: readings, changes, p50, p95, max and the limit.
`TestReplayOpportunitiesFailASlowWorker` starts the real worker with
`ARBITRAGE_MIN_SYMBOL_INTERVAL=2s` and requires the run to fail on `quote_lag`
alone.

A fixture cannot make a row break exit > entry or the rebuilds: a crossed or
locked book is refused before a pair is built, so no row is made of it. What a
doctored recording can do is take a venue's pairs away, and that is what the
doctored-fixture tests below show, one venue and one reason each (a stale feed, a
zero bid, BTC missing, an unknown funding interval). The figure checks are shown
to fail on the replies themselves: a proxy in front of the real API handler
edits one figure on the way (`TestAWrongFigureOnTheWayFailsTheRun`), and the
checks are tested as pure functions on rows built by hand.

It does not check fees, APRs, funding history, depth or the order of the list.
The evidence block is the same as a venue's (`=== e2e-public evidence ===` to the
closing line), with one line for each required symbol and kind: the pairs served
of those expected and the range of their book round trips.

## Modes

**live** runs against the real exchange network. Bybit and Binance block US IPs,
so run it from non-US egress. Without egress it fails fast (exit 1) with the
collector's network error and a hint. The collector needs WebSocket upgrades as
well as REST, so a path that only proxies HTTPS requests cannot run it.

**replay** runs the same collector, Redis store and API, but the exchange network
is replaced by the fixtures that the integration tests record
(`internal/exchanges/<exchange>/testdata/fixtures/`, see issues #5 and #27). It exercises
mapping, collector, store, API and the checks deterministically, with no network.
It does not exercise CCXT or the exchange's real behaviour; live and the
integration tests cover that.

### One stream or two

Bybit's and OKX's ticker streams carry the whole top of book, so their
recordings are `markets.json`, `tickers.json`, `funding_rates.json` and
`funding_history.json`. Binance and Gate
deliver prices and the top of book as separate streams (`WatchTickers` and
`WatchBidsAsks`) and their adapters merge them, so their recordings also hold
`bids_asks.json`, and replay merges the two with the same `ccxtutil` functions
the adapters use. A quote's age is then the book stream's. Replay emits the
merged result once per tick. A live adapter publishes nothing for a symbol until
its book has arrived, so every ticker it serves has a top of book; the first can
still lack the price stream's fields (`price`, `change_24h`, volumes). Gate sends
a book only when it changes, so a quiet contract has no ticker until then, and
the API answers 404 for it.

### How replay serves old data as fresh

Recorded timestamps are in the past, so replaying them as-is would make every
quote stale. The replay adapter (`internal/exchanges/replay`) instead re-stamps
each emission relative to now, preserving the age the data had when it was
recorded:

```
emitted source time  = now - (recorded_at - recorded source time)
emitted next funding = now + (recorded next funding - recorded_at)
```

Settlements of `funding_history.json` are moved by `now - recorded_at` once, when
the replay starts, so that each keeps one time for as long as it runs.

`recorded_at` defaults to the newest timestamp in the fixtures (the history, which
ends before the rest of a recording, is not counted), so a clean
recording replays with its freshest quote at age zero. An optional
`meta.json` (`{"recorded_at": "<RFC3339>"}`) overrides it; setting it later than
the newest timestamp models a lagging feed (five minutes later means every
ticker replays five minutes old). Fields with no timestamp stay without one.

### Replay cannot leak into production

The replay collector is compiled with the `e2ereplay` build tag
(`internal/exchanges/replay_on.go`) into its own file,
`bin/e2e/market-data-collector-replay`. Normal builds, `make build` and every
Docker image compile `replay_off.go`, which ignores the environment variable that
selects fixtures (a test asserts this). An empty or broken fixture directory
makes the replay collector exit; it never falls back to live data. The e2e
command reads the recording too, to check the history call in replay mode; it
stores and serves nothing.

## Credential safety

* The collector, API, worker and Redis get a from-scratch environment: only `PATH`,
  `HOME`, `TMPDIR`, locale and proxy/CA variables are inherited. Exchange keys,
  `DATABASE_URL`, `AUTH_JWT_SECRET`, `REDIS_*` and anything else in the
  operator's shell never reach them (`TestChildEnvInheritsNoCredentials`).
* They run in an empty temporary working directory, so `godotenv.Load()` cannot
  pick up a developer's `.env`.
* The JWT secret and the credential key are random per run, never printed, and
  the API is not started with a database, so there is nothing to log in to.
* `GEMBO_ENV=ci` applies the production startup checks, so a passing run also
  shows that the collector and the API start when fully configured.

## Tests

| Command | What it covers |
|---|---|
| `go test ./cmd/e2e-public/... ./internal/e2epublic/... ./internal/exchanges/...` | Rules, evidence, readback, flags, and an in-process pipeline: the replay adapter feeds the real API handler, including every doctored fixture below. Part of `make test`. |
| `make test-e2e` | The same scenarios on real processes (real Redis, collector, API), and the opportunities run on real processes with the worker: all recordings together must pass, a doctored recording of each venue must fail with `opportunity_missing`, a worker that exits is a finding, and a worker held to a recompute of each symbol every 2 s fails the quote lag check. Builds its own binaries; needs `redis-server`. |

`go test ./internal/e2epublic/...` also runs the opportunities in process, with
the real calculators over every recording and the real API handler
(`opportunities_pipeline_test.go`).

The evidence block and the script that checks it for the live job
(`.github/scripts/check-e2e-evidence.sh`) are tested together
(`TestEvidenceCheckScript`): a whole block passes and a block lacking any one of
its lines does not. That test needs `bash`.

Doctored recordings that must fail (`internal/e2epublic/support_test.go`):
stale feed, zero bid, missing BTC, missing exchange timestamp, unknown funding
interval, missing contract size, missing amount step, missing and mixed-unit
`change_24h`, a size at the touch removed or scaled up, and a funding history
with no paid rate, with a hole in it, or empty. Each must fail for its own reason, on **every venue that has a
recording**: the tests find them under
`internal/exchanges/*/testdata/fixtures`, so a venue is covered the day its
recording is committed. They also run on one synthetic two-stream recording,
built in the test and labelled as such, whose price stream has no timestamp, so
a quote's age can only come from `bids_asks.json`. It is not exchange data.

To re-record fixtures, run the integration tests where the venue's REST and
WebSocket endpoints are reachable (non-US egress for Bybit and Binance):
`make test-integration`, or `make test-integration INTEGRATION_EXCHANGES=gate`
for one venue.

A venue's recording is replaced as a whole or not at all: it is written only
when every test of that venue passes and every file was observed
(`venuetest.Recorder`), so a bad response cannot replace any part of a good
recording, and a run narrowed with `-run` writes nothing.

Re-recording changes prices and timings. A test that pins exact values must
read the frozen copy in `internal/exchanges/replay/testdata/frozen/`, never a
venue's `testdata/fixtures/`.

A recording must come from the CCXT version in `go.mod`: upgrading CCXT can change
what a market's `Info` holds (4.5.92 made it the venue's raw reply), and replay
then serves limits the live collector no longer does. After an upgrade, re-record
every venue. `TestRecordedOrderLimitsAreWhatTheVenueStates`
(`internal/exchanges/recorded_limits_test.go`) fails when a recording's order
limits (minimum amount, amount step, cost floor) differ from what the venue's
own reply in `Info` states, or when that reply is not in the raw shape. It pins
no value, so a recording that follows a venue's own change passes.

### Venues without a recording yet

A venue can have its integration tests before anyone has been able to record it.
`TestEveryVenueWithIntegrationTestsHasARecordingOrIsPending` makes that state
explicit: such a venue must be listed in `recordingPending`
(`internal/e2epublic/recordings_test.go`) with the reason, a half-made recording
fails the test, and the entry must be removed in the PR that commits the
recording. Until then the venue is not in the replay gate, and the CI log says
so.

## CI

* `ci.yml` (`e2e-replay`) runs `make e2e-public-replay-all` (every venue with a
  recording, then all of them together for their opportunities) and
  `make test-e2e` on a hosted runner, on every push to `main` and
  on every PR that changes `backend/` or `.github/`. It also compiles the
  `integration`-tagged tests, which nothing else builds.
* `e2e-live.yml` runs the live check in a Cloud Run Job in a non-US region
  (`infra/ci-egress/`), on push to `main` for code the e2e covers and on manual
  dispatch. One image is built from the commit under test and then run once per
  venue (Bybit, OKX, Gate, Binance, Aster, Hyperliquid, Bitget, WhiteBIT, one
  after the other). There is no schedule.
  A failed run dispatched with `report_issue=true` opens or updates an issue
  labelled `e2e-live-failure` with the evidence, one issue per venue. It does not
  run on PRs; see `infra/ci-egress/README.md`.

## Not covered

What the worker computes other than the opportunities' spreads and book round
trip (fees, APRs, funding history, depth, ranking), a live run of the
opportunities in CI, and anything private or account-related. Bybit, OKX, Gate,
Binance, KuCoin, Aster, HTX, Hyperliquid, Bitget and WhiteBIT have recorded fixtures.
Hyperliquid's contracts are settled in USDC and served under the other venues'
USDT names (issue #339); its live leg, Bitget's and WhiteBIT's have not run in CI yet.
The KuCoin and HTX recordings are kept but no run replays them: the two venues are
inactive (`internal/config/inactive.go`). Hyperliquid serves no `change_24h`
(not verified, issue #246), so it is not required of it. The OKX leg of the live job has run and passed
(issue #28). Replay serves only complete quotes, so a passing
replay says nothing about the zero or stale quotes a live venue can serve (issue
#31).
