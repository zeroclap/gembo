# privatetest

Runs a private adapter against canned venue replies, with no credentials and no
network. The tests are `private_test.go` in the adapter's package.

- `Venue.Install` replaces the HTTP transport of the CCXT instance. URLs stay
  the venue's own, because CCXT picks some error codes by URL. A request with no
  reply fails the test and is sent nowhere. CCXT keeps its HTTP client private,
  so `Install` reaches it by reflection and fails the test if a CCXT upgrade
  moves it.
- Markets are loaded by CCXT from the raw records in the adapter's recorded
  `testdata/fixtures/markets.json`.

## Reply files

`testdata/private/` in each adapter's package. **They are not recordings.** The
values are invented. A test that passes on them says nothing about what the
venue really sends; [`private-smoke`](../../../../cmd/private-smoke/README.md)
reads the real accounts.

| File | Shape checked against the venue's documentation |
|---|---|
| OKX `positions.json` | yes |
| Binance `position_risk.json`, `leverage_bracket.json` | no: written from the fields CCXT's parser reads |
| Bybit `executions.json`, Binance `user_trades.json`, OKX `fills.json` | no: written from the fields CCXT's parser reads. Binance's sign for `commission` is not settled |
| Bybit `transaction_log.json`, Binance `income.json`, OKX `bills.json` | no: CCXT's documented sample rows plus invented ones (issue #70). The signs of fees, which page a venue returns first, and whether a funding row names a trade have not been seen on a real account |

## Orders

`orders_test.go` in the Bybit, Binance and OKX packages (issue #67) runs the
order calls the same way: the client order ID that goes out on the wire, what
each kind of failed call says about the order (`Venue.Lose` is a call whose
reply never came), and the lookup of an order by its client ID. The replies are
written inline from the venues' documentation, not recorded, and they say
nothing about what a venue really answers. A lookup by client ID against a real
account is still to be run (see `private-smoke`).
