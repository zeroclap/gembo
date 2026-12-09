# privatelive

The private integration tests (issue #73): one check for each private call of the
Bybit, Binance and OKX adapters, on the CI test accounts, **with a real order**.

The tests are `private_integration_test.go` in each adapter's package (build tag
`private_integration`); the checks they share are here. Nothing runs them for you.

## Run

The test accounts' keys are bound to the private CI job's address, so start the
job:

```
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main -f image=private-integration
```

From another branch the run waits for approval in the `ci-private` environment.
From a machine the keys allow, in `backend/`: `make test-private-integration`,
with the `CI_*` variables `private-smoke` reads.

## What it does on each account

1. Reads the balance and the open positions. With less than 10 USDT free, or any
   position open, **nothing is sent**.
2. Picks the cheapest market that passes the owner's rules on that venue
   (`e2eprivate.SelectOne`, then the funding time and the book depth).
3. Sets isolated margin at 2x, buys the smallest size worth 5.50 to 10 USDT,
   reads the order and the position every way the adapter can, adds 0.50 USDT of
   margin, closes with a reduce-only order, closes again with nothing open, and
   reads the trades, the ledger and the funding history. The position stream is
   subscribed before the order and has until after the margin is added to report
   the position.
4. Closes whatever is still open and checks that the account is flat.

The opening order goes through a live order guard with the `ci` caps of
`configs/config.yaml`.

## Result

One line per check in the job's private log:

```
result bybit FetchBalance pass
result bybit TransferIsolatedMargin_add fail
result bybit FetchLedger not_run
```

then `<venue> pass|fail` and `PASS` or `FAIL`. `not_run` means a check it depends
on failed; it is not a pass. The test's own output above says why a check failed.

`NOT FLAT` means an account could not be closed: run the workflow with
`image=private-flatten`.

## Recordings

A venue whose checks all pass prints the replies to its signed futures trading
requests (not the wallet, asset or user endpoints CCXT also calls), one
`recording ...` line each, with account IDs, keys and balances replaced
(`Redact`). Save the run's log to a file and, from `backend/`:

```
go run ./cmd/private-integration -extract . < run.log
```

They are written to `internal/exchanges/<venue>/testdata/private/recorded/`.
**This repository is public: read every file before committing it.**

## Not covered

- The funding history may be empty: the run holds a position for under a minute,
  and checks that the call succeeds and that any payment listed is readable.
- Removing margin: the order guard refuses it, so nothing in Gembo sends it.
- Every update of the position stream arriving. CCXT delivers only the first of
  updates that arrive together, so the stream can show part of a position until
  its next change; the REST read beside it corrects that.
- The Bybit position stream's first message with two positions open, and the sign
  of Bybit's funding amounts (both listed on issue #73).
- `FetchOrderBook` is public and has its own integration test.
