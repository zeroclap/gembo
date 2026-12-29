# privatetest

Runs an adapter against canned venue replies, with no credentials and no
network. The tests are `private_test.go`, `recorded_test.go` and, for the public
funding history call, `history_test.go` in the adapter's package. `Venue.Reply`
serves a fixed reply, `Venue.Handle` one that depends on the request, such as a
page of a list.

- `Venue.Install` replaces the HTTP transport of the CCXT instance. URLs stay
  the venue's own, because CCXT picks some error codes by URL. A request with no
  reply fails the test and is sent nowhere. CCXT keeps its HTTP client private,
  so `Install` reaches it by reflection and fails the test if a CCXT upgrade
  moves it.
- Markets are loaded by CCXT from the raw records in the adapter's recorded
  `testdata/fixtures/markets.json`.

## Recordings

`testdata/private/recorded/` in the Bybit, Binance and OKX packages: what each
venue answered its test account in a passing run of the
[private integration test](../../../privatelive/README.md), with account IDs, keys
and balances replaced. `recorded_test.go` checks what the adapter makes of them,
and `Venue.Recording` serves one. Each venue's are of one market, whose public
instrument record is in `testdata/private/recorded_markets.json`.

They hold one small long position opened and closed, so they show nothing of a
funding payment, a short, a maker fill or a second page. Some values are not the
venue's:

- every amount in a balance reply is `1`;
- Bybit's `cashFlow` and OKX's `balChg` in the ledger replies are `1` (the
  redactor has since learned to keep them);
- the account's UID, which Bybit puts in the ID of a ledger row, is `1`;
- Binance's leverage brackets are cut down to the one market.

## Reply files

The files directly in `testdata/private/`, for what a run does not produce. **They
are not recordings.** The values are invented. A test that passes on them says
nothing about what the venue really sends.

| File | Shape checked against the venue's documentation |
|---|---|
| OKX `positions.json` | yes |
| Binance `position_risk.json`, `leverage_bracket.json` | no: written from the fields CCXT's parser reads |
| Bybit `executions.json`, Binance `user_trades.json`, OKX `fills.json` | no: written from the fields CCXT's parser reads |
| Bybit `transaction_log.json`, Binance `income.json`, OKX `bills.json` | no: CCXT's documented sample rows plus invented ones (issue #70). Which page a venue returns first, and whether a funding row names a trade, have not been seen on a real account |

## Orders

`orders_test.go` in the Bybit, Binance and OKX packages (issue #67) runs the
order calls the same way: the client order ID that goes out on the wire, what
each kind of failed call says about the order (`Venue.Lose` is a call whose
reply never came), and the lookup of an order by its client ID. The replies are
written inline from the venues' documentation, not recorded, and they say
nothing about what a venue really answers; for the replies a run has seen, see
Recordings above.

Aster's `testdata/private/income.json` and the replies its `private_test.go`
writes inline are invented from <https://github.com/asterdex/api-docs> and
CCXT's parsers, and that test's fake venue checks each request's signature with
its own copy of Aster's scheme. What a run has seen of Aster (issue #243) is in
its recordings; they hold no liquidation and no funding payment.

Hyperliquid's `user_fills.json`, `user_funding.json` and `user_transfers.json`
have the shape that public accounts' lists had on 2026-12-29, with invented rows.
What its `private_test.go` has the exchange endpoint answer is written from
<https://hyperliquid.gitbook.io/hyperliquid-docs>. That test checks each action's
signature with an implementation of its own, which is checked in turn against the
vectors of the venue's Python SDK (issue #246).

WhiteBIT's reply files (`internal/exchanges/whitebit/testdata/private`, issue
#337) are made up, with the shapes <https://docs.whitebit.com> gives. What the
test account's replies were seen to have the same shape as on 2026-12-29:
`summary.json`, `balance_summary.json`, and the errors its `private_test.go` writes
inline for a client order ID and an order history that are not found. No order,
trade, position, funding payment or transfer of an account has been seen, so
`positions.json`, `market_order.json`, `order_history.json`,
`executed_history.json`, `positions_history.json`, `funding_payments.json` and
`transfers.json` are from the documentation alone.
