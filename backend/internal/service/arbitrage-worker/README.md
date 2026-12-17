# arbitrage-worker

Waits for ticker and funding updates, then recomputes every funding and spread
opportunity (`worker.go`). The first update starts a 2 s timer; updates that
arrive meanwhile join the same recompute.

## Checked by e2e-public

`e2e-public -opportunities` runs this worker beside a collector and the API on
several venues' recordings (or live data) and checks the opportunities the API
serves: every pair of venues has one of each kind for BTC and ETH, and each row's
entry spread, exit spread and book round trip rebuild from its own quotes
(`backend/cmd/e2e-public/README.md`, issue #238).

## What a pair paid

Each funding opportunity carries `history`: what the pair actually paid over the
last 24 h, 3 d and 7 d in its current direction (issue #170). The rules, among
them when a window is incomplete and has no value, are the package doc of
`internal/pkg/fundinghistory`. Nothing ranks or recommends on it.

The recompute reads none of the history from Redis. `history.go` keeps every
contract's settlements in memory: it loads them at start, reads one contract
again when `market-data-collector` publishes that it changed, and reads all of
them again every 5 minutes, for a notice that was missed and for a flush. A
pair's result is kept until a leg's history or funding schedule changes, or the
next quarter hour. That loading is beside the recompute loop, so it is in none of
the stages below; working out the pairs that changed is part of
`funding_compute`.

## Where the time goes

The collector and the worker log how long their stages take (issue #33), one
`"msg":"latency"` line per stage and scope with `count`, `p50_ms`, `p95_ms`,
`p99_ms` and `max_ms` over the last interval. `LATENCY_LOG_INTERVAL` sets the
interval (default `1m`; a longer one gives steadier percentiles; `0` turns the
lines off). They are logged at `info`; `debug` logs every Pub/Sub event and
would distort the measurement.

| Stage | Scope | From → to |
|---|---|---|
| `exchange_to_collector` | exchange | exchange time of a bid/ask → the adapter has it |
| `collector_queue` | exchange | the adapter has an update → the collector handles it |
| `redis_write` | exchange | writing and publishing one ticker |
| `cycle_wait` | `worker` | first update → recompute starts (the 2 s timer) |
| `funding_load`, `spread_load` | `worker` | reading markets, tickers and funding from Redis, decoding included |
| `funding_compute`, `spread_compute` | `worker` | filtering, pairing and calculating |
| `funding_write`, `spread_write` | `worker` | storing and publishing every opportunity |
| `cycle_total` | `worker` | one whole recompute, funding then spread |
| `cycle_period` | `worker` | start of one recompute → start of the next |
| `exchange_to_opportunity` | strategy and pair | exchange time of a quote → the first opportunity carrying it is stored |
| `received_to_opportunity` | strategy and pair | the adapter has that quote → the same moment: Gembo's own share |
| `quote_skew` | strategy and pair | difference between the exchange times of an opportunity's two quotes |

How to read them:

* Times that start at an exchange compare its clock with this host's, so they
  carry the difference between the two clocks.
* `exchange_to_opportunity` counts a quote once, the first time an opportunity of
  that symbol and pair carries it. A quote replaced before the next recompute is
  never carried and not counted, so the time from a price *first* changing to an
  opportunity reflecting any change is longer than this.
* A quiet contract's quote can be old without anything being slow. Its age shows
  in `quote_skew` and in the opportunity's own `quote` times.
* On Binance the adapter reads books from CCXT's cache every 100 ms, so
  `exchange_to_collector` includes that wait.

Each opportunity carries the times of its inputs: `quote.source_time`,
`quote.received_at` and `funding_fetched_at` on each funding leg, `buy_quote`
and `sell_quote` on a spread. `updated_at` is when its recompute started.
