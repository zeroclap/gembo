# arbitrage-worker

Keeps the latest ticker and funding rate of every contract in memory, and
recomputes the funding and spread opportunities of the symbols whose inputs
changed (`worker.go`, issue #249). A change costs the pairs it touches, not the
store, and there is no timer between a change and its recompute.

## How it works

* **State.** The worker holds each venue's markets, and the newest ticker and
  funding rate of each contract (`arbitrage.Inputs`). The Pub/Sub payloads
  (`gembo:*:ticker:updates`, `gembo:*:funding:updates`) carry the whole object, so
  a message is applied as it is, and nothing is read from Redis for it. Nothing in
  memory is the system of record: a flush or a restart is recovered by the reload.
* **Start.** It subscribes, waits until Redis has confirmed the subscription, reads
  a snapshot of every venue from the store, and then applies what arrived in
  between, which the subscription held. An update that lands between the
  subscribe and the snapshot is applied after it and is not lost.
* **Reload.** Every 60 s, and when the subscription is made again after the
  connection was lost (go-redis confirms each pattern again, and the updates
  published meanwhile are gone), everything is read from the store again and every
  symbol is recomputed. A venue that cannot be read keeps what is in memory and is
  tried again in 5 s. A reload's recompute yields to the symbols that changed.
* **Dirty set.** A message marks its symbol, for its venue, only if it changes an
  input: the bid, the ask, the sizes at them, the funding rate or its schedule (the
  settlement interval and the next payment). A message that changes only the last
  price, the volume or the times is kept (a quote is judged by its latest time) and
  marks nothing; `updates_unchanged` counts them. A 1 s sweep marks the symbols
  whose inputs changed with time alone: a quote past `max_ticker_age`, a funding
  rate past `max_funding_age`, a payment that came due.
* **Loop.** Read every message that is waiting, recompute the symbols that are due,
  repeat. When nothing is due, wait for a message, a timer, or the time a held
  symbol comes due. Quiet, an update is handled alone; busy, updates gather.
  `arbitrage_worker.min_symbol_interval` (`ARBITRAGE_MIN_SYMBOL_INTERVAL`, default
  100 ms) is the least time between two recomputes of one symbol: a symbol under it
  stays dirty and is recomputed once, from its newest inputs. A pass stops to read
  what has arrived after 50 ms, so that a long backlog does not hold the stream.
* **Pairs touched.** A symbol is recomputed for the venues that changed: their
  pairs, V−1 of the symbol's V(V−1)/2 (`Compute(…, touched, …)`). A reload, a
  refresh and an aging input that has no venue recompute every pair.
* **One code path.** `Calculator.Compute` and `SpreadCalculator.Compute` work out
  the opportunities of one symbol over the inputs. `Recompute`, which reads a
  store (the e2e's pipeline test and the benches use it), is that function run over
  every symbol, and so is a reload: there is no second implementation, so an
  incremental recompute and a full one give the same rows
  (`TestIncrementalRowsEqualAFullRecompute`).
* **Markets.** Nothing announces a market, so they are read at a reload. An update
  for a contract the worker holds no market of also asks for the venue's markets
  (at most once a second, and once per contract until the next reload): that is how
  it learns of a contract listed after the reload, and of all of them when it starts
  before the collector has stored any. Markets that changed mark their symbols.
* **Writes** are as they were: `SetArbitrage` for each row, one transaction each,
  until issue #250 writes what changed.
* **Refresh.** A stored opportunity expires (30 s for a spread, 120 s for a funding
  one), and a quote can stay fresh for longer without its bid or ask changing: a
  venue may send the same book again with a later time, which marks nothing. So a
  symbol whose opportunities were all last computed 10 s ago is recomputed for
  every pair. What a row shows that is not an input (the last price, the volumes,
  the mark and index prices, the funding history) is at most that stale. #250
  replaces this with a refresh of its own.

## Checked by e2e-public

`e2e-public -opportunities` runs this worker beside a collector and the API on
several venues' recordings (or live data) and checks the opportunities the API
serves: every pair of venues has one of each kind for BTC and ETH, and each row's
entry spread, exit spread and book round trip rebuild from its own quotes
(`backend/cmd/e2e-public/README.md`, issue #238). In replay it also has the
collector move BTC's and ETH's quotes on every emission, and requires that the
quotes of the rows it reads are never more than 500 ms behind the collector, at
the 95th percentile of its polls: a change of a quote reaches an opportunity
within that (issue #249). A worker held to a recompute of each symbol every 2 s
fails it.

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
lines off). They are logged at `info`; `debug` logs more for each update and would
distort the measurement.

| Stage | Scope | From → to |
|---|---|---|
| `exchange_to_collector` | exchange | exchange time of a bid/ask → the adapter has it |
| `collector_queue` | exchange | the adapter has an update → the write that stores it starts (an update replaced before that is not counted) |
| `redis_write` | exchange | the write that stores a ticker: one pipeline for the batch it is in, so each ticker of a batch counts the whole write |
| `dirty_wait` | `worker` | a message first changes a symbol → its recompute starts: the wait for the loop, for the symbols before it, and for `min_symbol_interval` (a symbol marked by aging, a reload or a refresh has no change to wait from) |
| `snapshot_load` | `worker` | reading every venue's markets, tickers and funding from Redis, decoding included; at start and at each reload |
| `funding_compute`, `spread_compute` | `worker` | filtering, pairing and calculating, for the symbols of one pass |
| `funding_write`, `spread_write` | `worker` | storing and publishing their opportunities |
| `pass_total` | `worker` | one pass: the symbols recomputed between two reads of what is waiting |
| `pass_period` | `worker` | start of one pass → start of the next |
| `quote_age_at_compute` | exchange | exchange time of a new quote → the recompute that first uses it (issue #254) |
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
| `updates` | `worker` | count | Pub/Sub messages the worker read and applied |
| `updates_unchanged` | `worker` | count | of them, those that changed no input and marked nothing |
| `pass_symbols` | `worker` | level | symbols a pass recomputed, one reading for each pass |

A level's record has `count` (readings), `p50`, `p95`, `p99` and `max`. A count's
record has `count` (the total of the interval), `per_second` (that over the
interval) and `peak_per_second` (the busiest whole second: a recompute writes in
a burst, so the rate says little without it).

How to read them:

* Times that start at an exchange compare its clock with this host's, so they
  carry the difference between the two clocks.
* `quote_age_at_compute` counts a quote once, when the first recompute uses it
  after it changed, so a contract that has not moved does not fill it with its
  age. It is the age at which a recompute acts on a quote: the time the quote
  took to arrive, plus the wait for the recompute. The first use of a contract
  after the worker starts is only remembered, as it may be older than the
  process. It is per exchange and taken when the recompute starts;
  `exchange_to_opportunity` is the age of the same quote once the opportunity
  carrying it is stored, per pair.
* `exchange_to_opportunity` counts a quote once, the first time an opportunity of
  that symbol and pair carries it. A quote replaced before the next recompute is
  never carried and not counted, so the time from a price *first* changing to an
  opportunity reflecting any change is longer than this: under `min_symbol_interval`
  a symbol that changes faster than it is served a quote that is as old as the
  interval, and `dirty_wait` shows it. `e2e-public` measures the lag of the quotes
  served at every poll, which does not have this blind spot.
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
  It is 0 while the writer is quicker than a symbol's updates, and grows when
  Redis is slow, which is when it matters. `queue` times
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
go test ./internal/service/arbitrage-worker -run '^$' -bench RecomputeOneUpdate -benchtime 2000x
go test ./internal/service/market-data-collector -run '^$' -bench CollectorWrite -benchtime 1x
```

* **`BenchmarkRecompute/venues={4,8,12}`**: the worker reads the snapshot and
  recomputes every symbol (funding, then spread) of 800 symbols listed on every
  venue, written to Redis, wired as `cmd/arbitrage-worker` wires it. That is what
  every recompute cost before issue #249, and is now what a start or a reload costs.
  It reports the time of the cycle and, from the worker's own `Timings`, `rows/op`
  and `load_ms/op`, `compute_ms/op` and `write_ms/op`. Every pair of venues has a
  row of each strategy, so 4 venues write 9,600 rows and 12 write 105,600: read the
  time beside `rows/op`. The live store is smaller, as not every venue lists every
  symbol.
* **`BenchmarkRecomputeOneUpdate/venues={4,8,12}`**: one change of one venue's quote
  of one symbol, as the worker handles it: apply the message and recompute the
  pairs of that venue. It reports `rows/op` (2(V−1)), `compute_ms/op` and
  `write_ms/op`. It grows with the venues' pairs of that venue, not with the
  square of the venues or the number of symbols.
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
and `sell_quote` on a spread. `updated_at` is when the recompute of its symbol started.
