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
| `collector_queue` | exchange | the adapter has an update → the write that stores it starts (an update replaced before that is not counted) |
| `redis_write` | exchange | the write that stores a ticker: one pipeline for the batch it is in, so each ticker of a batch counts the whole write |
| `cycle_wait` | `worker` | first update → recompute starts (the 2 s timer) |
| `funding_load`, `spread_load` | `worker` | reading markets, tickers and funding from Redis, decoding included |
| `funding_compute`, `spread_compute` | `worker` | filtering, pairing and calculating |
| `funding_write`, `spread_write` | `worker` | storing and publishing every opportunity |
| `cycle_total` | `worker` | one whole recompute, funding then spread |
| `cycle_period` | `worker` | start of one recompute → start of the next |
| `quote_age_at_compute` | exchange | exchange time of a new quote → the recompute that first reads it from Redis (issue #254) |
| `exchange_to_opportunity` | strategy and pair | exchange time of a quote → the first opportunity carrying it is stored |
| `received_to_opportunity` | strategy and pair | the adapter has that quote → the same moment: Gembo's own share |
| `quote_skew` | strategy and pair | difference between the exchange times of an opportunity's two quotes |

Two more kinds of line come from the same loggers, in the same format and at the
same interval (issue #254). They are not durations, so their records have no
`_ms`. A **level** is a number read now and then, summarised like a duration; a
**count** is how many times something happened.

| Line | Scope | Kind | What it says |
|---|---|---|---|
| `collector_backlog` | exchange | level | tickers waiting to be stored when the collector took a batch: one reading for each batch |
| `superseded` | exchange | count | updates the collector dropped because a newer one of the same symbol arrived before they were stored (tickers and funding rates) |
| `opportunity_writes` | `worker` | count | opportunities stored |
| `opportunity_publishes` | `worker` | count | opportunities published to subscribers |

A level's record has `count` (readings), `p50`, `p95`, `p99` and `max`. A count's
record has `count` (the total of the interval), `per_second` (that over the
interval) and `peak_per_second` (the busiest whole second: a recompute writes in
a burst, so the rate says little without it).

How to read them:

* Times that start at an exchange compare its clock with this host's, so they
  carry the difference between the two clocks.
* `quote_age_at_compute` counts a quote once, when the first recompute reads it
  after it changed, so a contract that has not moved does not fill it with its
  age. It is the age at which a recompute acts on a quote: the time the quote
  took to arrive, plus the wait for the recompute. The first read of a contract
  after the worker starts is only remembered, as it may be older than the
  process. It is per exchange and taken at the read; `exchange_to_opportunity` is
  the age of the same quote once the opportunity carrying it is stored, per pair.
* `exchange_to_opportunity` counts a quote once, the first time an opportunity of
  that symbol and pair carries it. A quote replaced before the next recompute is
  never carried and not counted, so the time from a price *first* changing to an
  opportunity reflecting any change is longer than this.
* A quiet contract's quote can be old without anything being slow. Its age shows
  in `quote_skew` and in the opportunity's own `quote` times.
* On Binance the adapter reads books from CCXT's cache every 100 ms, so
  `exchange_to_collector` includes that wait.
* The collector keeps, for each symbol of a venue, the newest update that has not
  been stored, and a writer stores everything that has gathered in one pipeline
  as soon as it is free (issue #248). The adapter's channel is always drained
  into that set, so a slow Redis cannot hold a venue's stream up, and an update
  that a newer one replaces is never written. When updates are not arriving a
  batch holds one ticker; no timer adds a wait.
* `collector_backlog` is read each time the writer takes a batch, so it is that
  batch's size: at most one ticker of each symbol the venue lists. A reading near
  the number of symbols means every write finds everything changed: the writer is
  not keeping up with the venue. (Before #248 it was the depth of the adapter's
  channel, where a `max` of 256 meant the venue's stream was held up; that can no
  longer happen, as the channel is always drained.) Funding rates are not counted.
* `superseded` counts tickers and funding rates replaced before they were stored.
  It is 0 while the writer is quicker than a symbol's updates, which is the usual
  case; it grows when Redis is slow, which is when it matters. `queue` times
  count only what was stored, and `exchange_to_collector` every update that
  arrived, replaced or not.
* `opportunity_writes` and `opportunity_publishes` count a stored opportunity
  once each, since the store writes and publishes in one transaction, so they are
  equal until the worker writes only what changed (issue #250). An interval in
  which nothing was stored logs 0, not nothing.

## Benches

Two benches measure what the logs cannot, because they run the same load as often
as asked and against a store of any size. Both need a Redis on `localhost:6379`
and skip without one; each empties its own database (12 and 11).

```bash
go test ./internal/service/arbitrage-worker -run '^$' -bench Recompute -benchtime 1x
go test ./internal/service/market-data-collector -run '^$' -bench CollectorWrite -benchtime 1x
```

* **`BenchmarkRecompute/venues={4,8,12}`**: one whole recompute (funding, then
  spread) of 800 symbols listed on every venue, written to Redis, wired as
  `cmd/arbitrage-worker` wires it. It reports the time of the cycle and, from the
  worker's own `Timings`, `rows/op` and `load_ms/op`, `compute_ms/op` and
  `write_ms/op`. Every pair of venues has a row of each strategy, so 4 venues
  write 9,600 rows and 12 write 105,600: read the time beside `rows/op`. The live
  store is smaller, as not every venue lists every symbol.
* **`BenchmarkCollectorWrite/rate={2k,10k,20k}/rtt={0,500us}`**: the collector's
  ticker path (`subscribeToTickers`) fed at a fixed rate for 3 s, with a
  subscriber on the ticker channel as the worker is one. The channel the venue
  writes to holds the whole offer, so `chan_max` shows how much of the stream the
  collector had not taken, instead of being cut at the real channel's 256.
  `rtt=500us` makes every request to Redis take half a millisecond more, what
  Redis on another host costs (issue #75): one ticker per request capped the
  collector near 2,000 a second, and a pipeline for a batch pays it once. The
  offer is 500 symbols in turn, so no symbol is updated twice within a batch
  unless a write is slow: it measures batching, not replacement. It reports
  `offered/s`, `handled/s`, `stored/s`, `chan_max`, `backlog_end`, `backlog_max`,
  `backlog_p95`, `batch_avg`, `queue_p95_ms` and `drain_ms`, which the
  benchmark's own comment defines.

Compare runs of the same machine: the numbers say how the cost grows, not what a
production host will do.

Each opportunity carries the times of its inputs: `quote.source_time`,
`quote.received_at` and `funding_fetched_at` on each funding leg, `buy_quote`
and `sell_quote` on a spread. `updated_at` is when its recompute started.
