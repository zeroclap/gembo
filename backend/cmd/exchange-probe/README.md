# exchange-probe

A live check of the venues' endpoints, run from a terminal. Run it from
`backend/`. It needs network egress that reaches the venues (Bybit and Binance
block US IP addresses; `-print-egress` says where you are).

```bash
go run ./cmd/exchange-probe -exchanges bybit -symbols BTC/USDT:USDT -ws
```

The checks read markets and funding rates, with `-ws` one ticker stream, and
with `-private` balances and positions, through a client that can send no order.
The keys of `-private` are `<EXCHANGE>_API_KEY`, `<EXCHANGE>_API_SECRET` and, for
OKX, `OKX_API_PASSPHRASE`; a `.env` file in the current directory is read. For
Aster they are the main wallet's address and an API wallet's private key:

```bash
ASTER_API_KEY=0xYourMainWallet ASTER_API_SECRET=YourApiWalletKey go run ./cmd/exchange-probe -exchanges aster -private
```
With `-symbols`, the funding check fails unless every symbol has a funding row.
`-help` lists the flags.

## Quote cadence (`-cadence`, issue #254)

Instead of the checks, `-cadence` listens to each venue's tickers through
Gembo's own adapters, as `market-data-collector` does, and says how often the
venue's quotes move and how long they take to arrive. It needs no keys and sends
nothing. It reads whatever venue is registered (`exchanges.BuildPublicRegistry`),
so a venue added to Gembo is measured with no change to the probe; it replaces
the throwaway script of the #166 spike.

```bash
go run ./cmd/exchange-probe -cadence -exchanges bybit,okx,binance,gate,kucoin,aster,htx,bitget -duration 60s
```

```bash
go run ./cmd/exchange-probe -cadence -exchanges okx -symbols BTC/USDT:USDT,ETH/USDT:USDT -duration 2m
```

Hyperliquid's contracts are in USDC (`BTC/USDC:USDC`). Without `-symbols` the
checks and the cadence table use each venue's own; a run of the checks or depth
of Hyperliquid with `-symbols` names them that way.

```bash
go run ./cmd/exchange-probe -cadence -exchanges hyperliquid -duration 60s
go run ./cmd/exchange-probe -depth -exchanges hyperliquid -symbols BTC/USDC:USDC
```

Every venue is listened to at once, and each one's `-duration` starts at its first
ticker, so that connecting is not part of it. A venue that sends nothing within
`-timeout` (default 15 s) is reported as not measured, and the run fails.

**Which symbols.** With `-symbols`, those, in that order; a symbol a venue does not
list fails that venue. Without it, every market that passes the config's
`market_filter` (USDT perpetuals) is subscribed, as the collector subscribes
them, and BTC, ETH, SOL, XRP and DOGE (`liquidSymbols`, those the venue lists)
are printed, the same on every venue so that venues can be compared. Reading
everything is deliberate: a venue's cadence under the load Gembo really puts on
it is the one that matters, and the venue's total is a number worth having. The
five are named and not ranked by 24 h volume because a venue states volume in
coins or in contracts and nothing checks which (OKX's is in contracts, so its BTC
volume reads a hundred times too large); ranking by how often a quote moves picks
the flickering contracts instead of the liquid ones.

**How to read the output.** One table per venue, then:

- *messages and msg/s*: everything the venue's stream hands the adapter's
  channel for these symbols, a repeated quote and a price-only update included.
  The line above the table is the venue's total.
- *changes*: how many times the symbol's bid or ask differed from the quote
  before it. A size that moved alone is not a change. The first quote of a symbol
  is only remembered: it is where the venue stood when we joined.
- *gap p10, p50, p95*: the time between one change and the next, by when the
  adapter received each. This is the cadence of the quotes, not of the messages: a
  venue that repeats its quote ten times a second and moves it once a second has a
  gap of a second. `-` means the symbol changed fewer than twice, so it has no gap.
  The p50 says how active the market was as much as how fast the channel is: a quiet
  symbol has an honest long gap, and a fast channel's BTC p50 moved between 0.3 s and
  1.2 s from one 30 s window to the next. The p10, the fastest tenth of the gaps, is
  the channel's: a channel that conflates to a second cannot show two changes closer
  than a second whatever the market does, and a fast one shows bursts whenever it
  moves. It is the number the venue rule reads (below).
- *exchange→received p50, p95*: the venue's own time on a quote to the moment the
  adapter received it, for messages that brought a quote (the collector's
  `exchange_to_collector` stage). It compares the venue's clock with this host's,
  so it carries the difference between them, and can be negative when the venue's
  clock is ahead. Some venues' times are coarse (Gate's is cut to the second), so
  read a figure of a second or more as the venue's, not Gembo's.

**The venue rule (issue #253).** The gap is the number a venue is held to when
it is added: each venue's tickers integration test calls
`venuetest.CheckQuoteCadence`, which takes the same definition of a change and a
gap (`internal/pkg/quotecadence`) and fails when BTC's gap p10 is over 1 s, unless
the venue is listed in `slowQuoteVenues` with its gap and reason. Put this
command's output for a new venue in the PR that adds it, and when it lists the
venue, use this run's BTC gap p10 as the gap. A venue that failed with a gap near
a second, or with fewer than two changes in the window, was most likely read in a
dead market: read it again with the probe at another time before listing it.

What the numbers hold depends on what the adapter does: Binance's books are one
stream for each contract, and a connection hands on the newest book of each
contract that has changed since it last did, so a contract that changes faster
than that has its changes folded into one (issue #267). A figure is Gembo's view
of the venue, which is what a recompute acts on.

## Order books (`-depth`, issue #175)

Instead of the checks, `-depth` reads order books from public endpoints and
prints what is in them. It needs no keys.

```bash
go run ./cmd/exchange-probe -depth -symbols BTC/USDT:USDT,ETH/USDT:USDT
```

Each symbol is read on each venue of `-exchanges`; one that a venue does not list
is a failure for that venue. The output is markdown tables, to be pasted into an
issue:

- **Depth**: the levels returned, how far from the best price they reach, and the
  value resting within 0.1, 0.5 and 1 % of the best price on each side. `≥`
  means the levels end inside the band, so there may be more.
- **Impact**: how far from the mid the average fill of a $10, $100 and $1,000
  market order is, buying and selling. `>` means the levels read hold less than
  the size, and the impact is more than that.
- **Reads**: the REST latency of `-depth-reads` reads (default 5), how old the
  venue's time on the book was when it arrived, and how many books would be
  refused for sizing an order (older than `quote_quality.max_book_age`, no
  venue time, or unusable).

`-depth-levels` (default 50) asks for more levels. A venue may give fewer: Gate
holds 300 a side.

The first request of each venue connects and loads its markets and is not timed,
and reads are half a second apart, so that no rate limit is what gets timed.

What a book's time means differs by venue, so read the age with that in mind. On
Binance it can be the time of the book's last change, so a quiet contract's book
reads old although it was just sent. Gate's is cut to the whole second.

### The top opportunities of a running API

`-depth-top N` also reads both legs of the first N pairs of a running API's
opportunities (`-depth-list funding`, the default, or `spread`). It signs in as
`-email` with the password on stdin, which must be a pipe or a file, and signs
out again. `-api` is `https`, or plain `http` to this machine. With no
`-symbols`, only the pairs are read.

```bash
read -rs PW
```

```bash
printf '%s\n' "$PW" | go run ./cmd/exchange-probe -symbols BTC/USDT:USDT,ETH/USDT:USDT -depth-top 20 -api http://localhost:8080 -email you@example.com
```
