# privatetest

Runs the Bybit, Binance and OKX private adapters against canned venue replies,
with no credentials and no network. It is the parser half of issue #41; the live
half is issue #73.

The tests are `private_test.go` and `private_stream_test.go` in each adapter's
package.

## How it works

- **REST.** `Venue.Install` replaces the HTTP transport of the CCXT instance.
  URLs stay the venue's own, because CCXT picks some error codes by URL. A
  request with no reply fails the test and is sent nowhere. CCXT keeps its HTTP
  client private, so `Install` reaches it by reflection and fails the test if a
  CCXT upgrade moves it.
- **Markets** are loaded by CCXT from the raw records in the adapter's recorded
  `testdata/fixtures/markets.json`.
- **WebSocket.** `Stream` is a local server, and `Stream.PointAt` points CCXT's
  addresses at it.

The stream tests are built only without the race detector, because CCXT's
WebSocket client races on its own state. CI runs them in a separate step:

```bash
go test -count=1 -run PositionStream ./internal/exchanges/bybit/ ./internal/exchanges/binance/ ./internal/exchanges/okx/
```

## Defects

A test named `TestDefect...` passes while the behaviour is wrong, and its comment
says what is wrong. Whoever fixes it changes the test to assert the right
behaviour and drops `Defect` from the name.

A fix made outside the adapter, for example in `position-manager`, changes no
adapter test and needs its own. The findings behind these tests are on issue #41.

## Reply files

`testdata/private/` in each adapter's package. **They are not recordings.** The
values are invented. Replace them with the redacted recordings of issue #73 once
it runs; `privatetest.RecentMS` stands for "one hour ago" in them.

A file listed as unchecked was written from the fields CCXT's parser reads. A
test that passes on it says nothing about what the venue really sends.

| Venue | Shape checked against the venue's documentation | Unchecked |
|---|---|---|
| Bybit | order create, order, position list, wallet balance, execution list, margin mode, account info, position stream | coin info, API key |
| Binance | new order, query order, account, income | margin type, listen key, leverage bracket, position risk, account update stream |
| OKX | positions and the position stream, bills, set leverage | place order, order details, balance |

Bybit's and Binance's error codes in the tests were read from their error pages.
OKX's error page was not read: its codes are the ones the adapter and CCXT name.
