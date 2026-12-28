# reconnect-check

Runs the Aster, Binance, Bitget, Bybit, Gate, HTX, Hyperliquid, KuCoin and OKX
adapters on live public data, cuts their connections five times, and checks that
the ticker streams come back (issue #40). Built with the race detector, it also
checks CCXT for the data races that crashed the collector (issue #42).

```bash
make reconnect-check                          # all nine venues
make reconnect-check RECONNECT_EXCHANGES=gate # one venue
```

It takes about 4 minutes and needs direct egress to the exchanges (non-US for
Bybit and Binance), cgo, and no API keys. Without a Linux toolchain, run it in
the `golang` image on a copy of `backend/`.

The private position streams have their own, for the CI test accounts:
`cmd/private-reconnect-check/README.md`.

An offline version of the same failure, against a local fake of Gate's
WebSocket, runs with the unit tests:
`go test -run TestTickersResumeAfterRepeatedOutages ./internal/exchanges/gate/`.

## What it does

1. Subscribes to every USDT perpetual of each venue (USDC on Hyperliquid), with the market and funding
   polls running alongside, as the collector does. All traffic goes through a
   local CONNECT proxy.
2. Watches for 30 s (the *baseline*), then 45 s more with nothing wrong (the
   *control* window).
3. Five times, at 0, 12, 20, 45 and 58 s, closes every tunnel and refuses new
   ones for 5 s.
4. Watches for 60 s after the last outage ends.

A venue with separate price and book streams (Binance, Gate, HTX, KuCoin, Aster,
Hyperliquid) is judged on both. Hyperliquid's books are one connection with a
`bbo` subscription per contract, so a cut takes down every book at once; it
passed on 2026-12-27 (167 quote streams, every busy one heard again, a
median of 11.6 s after the last outage and 23.5 s at most, issue #246).
Aster's books are one aggregate stream on one connection of its
own (issue #243, `internal/exchanges/aster/bookstream.go`), so a cut takes down
the only connection that carries any of them, and it is dialled again. Binance's
books are one stream for each contract on a few connections of their own
(issue #267, `internal/exchanges/binance/bookstream.go`), so the cuts take down
every one of them, and each is dialled, and asks for its streams, again.

## What fails it

- A **busy** stream (30 or more updates in the baseline and again in the control
  window) that does not deliver within 60 s of the last outage. A contract can
  go quiet that long with nothing wrong, such as a stock contract whose market
  closes: look at the names, and run again before concluding.
- Of all streams heard from in the baseline, the share heard from in the 60 s
  after the outages being more than 5 points below the share heard from in the
  45 s control window. The 15 s difference is the allowance to reconnect and
  subscribe again. This covers the quiet contracts, which cannot be judged one
  by one: Binance and Gate send a quiet contract's book only when it next changes.
- A race report on CCXT's market loading (`LoadMarkets`, `SetMarkets`) or
  reconnect backoff (`CalculateWsBackoffDelay`), or one whose racing access is
  in this repository. Other reports are listed, not failed.
- A crash.

## Accepting a CCXT release

CCXT is pinned in `go.mod` and moves only as follows:

1. Bump `github.com/ccxt/ccxt/go/v4` on a branch.
2. Pass `make test`, `make test-integration`, `make e2e-public-replay-all` and
   `make e2e-public EXCHANGE=<venue> MODE=live` for each venue.
3. Run `make reconnect-check`. A crash or a failed race rule rejects the
   release, and so does a failed stream rule on Binance, Bybit or OKX. Gate does
   not pass every time yet: compare its result with *Known shortfall*.
4. Compare the listed race reports with the ones recorded below. Read any new
   pair before accepting: a map in it can crash the collector.
5. Record the release and the result here.

| CCXT | Checked | Result |
|---|---|---|
| 4.5.92 | 2026-12-03 | No crash and no race report that fails the rule; the reports below remain. Binance, Bybit and OKX pass. Gate does not, see *Known shortfall* |
| 4.5.93 to 4.5.95 | not run | Crashed the collector with `concurrent map` errors on the earlier adapters (issue #42). Not checked on these |
| 4.5.99 | 2026-12-28 | Pinned. No crash and no race report that fails the rule; of the reports below only `(*Client).Reset` and `(*Client).SetConnectionTimeout` showed. Binance, Bybit and OKX pass. Gate and Aster do not, with the known shortfalls. It never frees a discarded instance, see *Instances are never freed* |

Race reports left on 4.5.92, all inside CCXT's connection teardown (timers,
close and error fields, no maps):

- `(*Client).ClearConnectionTimeout` and `(*Client).Reset`
- `(*Client).Close` and `(*WSClient).handleMessages`
- `(*Client).OnClose` and `(*Client).SetError`
- `(*Client).Reset` and `(*Client).SetConnectionTimeout`
- `(*Client).Reset` and `(*WSClient).SetPingInterval`

### Instances are never freed (CCXT 4.5.96 and later)

4.5.96 and later start goroutines with each instance (three, one of them the
market loader, which holds the instance) and with each socket client (four).
They read from channels that nothing closes, so neither `Close` nor dropping the
instance ends them, and it stays in memory until the process exits. 4.5.92
started none.

Measured on 4.5.99 by replacing 50 sessions with 600 shared markets each: every
replaced session kept 7 goroutines and 0.86 MB (Bybit), 0.90 MB (OKX) or 1.30 MB
(Binance). Gembo makes an instance for every WebSocket session, so memory grows
with each failed, quiet or stalled one: a session that cannot connect is replaced
again within 15 s of the last, and the position feed of a quiet account every 30
minutes. The check does not fail on goroutines, so compare its two counts. On
2026-12-28 Bybit ended with 64 more than it started with after 7 replaced
sessions (4.5.92: 22 after 8), and KuCoin with 1,888 more after 57 (4.5.92:
1,036 after 59, part of which is issue #335).

### Known shortfall: Gate

Gate carries 2,098 subscriptions on one connection and acknowledges them in
about 6.5 s, none refused. Still, one busy book was not back within 60 s: 1 of
115 with the race detector, 1 of 300 without it
(`go run ./cmd/reconnect-check -exchanges gate`), a different contract each
time. Whether such a contract went quiet or lost its subscription is not known.
If a busy stream does lose it, the collector logs `streams stalled` after 5
minutes of silence and replaces the session, at most once in 30 minutes.
With the race detector the share of price streams heard from also fell more
than the rule allows (89.3% to 79.5%); without it, it did not (95.3% to 98.1%).

### HTX

Passed on 2026-12-27: 129 busy quote streams, none not resumed, and every stream
heard from after the outages. Its race reports are two of CCXT's teardown pairs,
`(*Client).Reset` and `(*Client).SetConnectionTimeout`, and `(*Client).OnError`
and `(*Client).SetError`, with no map in either. A first run also passed while
goroutines went from 1,842 to 2,178: subscribes still waiting for their turn ran
on sessions already thrown away. Since that was fixed they are level (1,835 and
1,841). The check does not fail on goroutines, so compare the two numbers.

### Bitget

Passed twice on 2026-12-28: 927 busy quote streams, none not resumed (back a
median 8 to 10 s after the last outage, the slowest after 35 s), and no race
reports. Goroutines rose from about 3,650 to 3,850. A count before and one
after does not say what was left behind, and most of the difference is not, but
about 100 are: when a dial times out, CCXT 4.5.92's connect timeout drops the
connection from the instance and fails the call that waits for data, but never
settles the connection's own future, so the goroutine waiting to send that
call's subscribe stays for good. It takes a dial that times out, which an
ordinary reconnect does not have. The code is CCXT's shared `Watch`, so other venues are
expected to do the same; only Bitget was traced this far.

### Known shortfall: Aster

Aster's books are one connection, dialled again about 7 s after the last outage
(a busy contract's first update comes 8 s after it, at the median). There are no
race reports, the goroutines are the same before and after (27), and 98 to 99% of
the quote streams are heard from after the outages. The rule on busy streams still
failed: 4 of 397 on the first run and 1 of 433 on the second (2026-12-18), and
each time other contracts (MEITUAN, NULLMASK, RED and 币安人生; then MERL). These
books move in bursts: RED sent nothing for 15 s, then frames seconds apart with a
cluster of a dozen in one. The adapter does not lose them. A plain reader of the stream and the
adapter, started together and read for 100 s with no outage, heard the same 549
contracts, and each one's newest quote was the same frame on both. So the rule is
read as Gate's is, as a contract that went quiet.
