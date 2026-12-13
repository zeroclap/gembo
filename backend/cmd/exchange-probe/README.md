# exchange-probe

A live check of the venues' endpoints, run from a terminal. Run it from
`backend/`. It needs network egress that reaches the venues (Bybit and Binance
block US IP addresses; `-print-egress` says where you are).

```bash
go run ./cmd/exchange-probe -exchanges bybit -symbols BTC/USDT:USDT -ws
```

The checks read markets and funding rates, with `-ws` one ticker stream, and
with `-private` balances and positions, through a client that can send no order.
With `-symbols`, the funding check fails unless every symbol has a funding row.
`-help` lists the flags.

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
  refused for sizing an order (older than `quote_quality.max_ticker_age`, no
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
