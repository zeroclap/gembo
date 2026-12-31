# privatelive

The private integration tests (issue #73): one check for each private call of the
Bybit, Binance, OKX, Aster, Hyperliquid and WhiteBIT adapters, on the CI test
accounts, **with real orders**.

On Hyperliquid the order is worth about 11 USDC: the venue's smallest is 10, and
the rules keep 10 % over a minimum (issue #246).

WhiteBIT (issue #337) has cross margin only over its API, so its position is
opened cross and no margin is added (`TransferIsolatedMargin_add` is `skip`). Its
lookup of an order that was never sent has to fail without saying there is none,
which the venue cannot show. The leverage it is set to, 2x, is the whole account's
and stays.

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

Before any of it, and except on WhiteBIT, it reads what Gembo shows of the account
(issue #374): the key, each wallet, the networks, the deposit addresses and the
movements of the last 14 days (`Account_...`). These replies are not recorded,
because they name the account and its addresses. What the venue does not serve to
the key is `skip`.

1. Reads the balance and the open positions. With less than 10 USDT free, or any
   position open, **nothing is sent**.
2. Picks the cheapest market that passes the owner's rules on that venue
   (`e2eprivate.SelectOne`, then the funding time and the book depth).
3. Sets isolated margin at 2x (cross on WhiteBIT), buys the smallest size worth 5.50 to 12 USDT,
   reads the order and the position every way the adapter can, adds 0.50 USDT of
   margin, closes with a reduce-only order, closes again with nothing open, and
   reads the trades (each order's, and every trade of the symbol, which reads
   what the venue closed itself too: issue #221), the ledger and the funding
   history. The position stream is
   subscribed before the order and has until after the margin is added to report
   the position.
4. On Bybit only, before that close: buys a second market the same way,
   subscribes to the position stream afresh, notes how many of the two positions
   its first message holds, and closes the second. Since CCXT 4.5.92 that message
   holds one (issue #41), which the REST read beside the stream makes up, so one
   passes and none fails.
5. Closes whatever is still open and checks that the account is flat.

Every opening order goes through a live order guard with the `ci` caps of
`configs/config.yaml`, which count both positions while two are open.

## Result

One line per check in the job's private log:

```
result bybit FetchBalance pass
result bybit TransferIsolatedMargin_add fail
result bybit FetchLedger not_run
result bybit FetchFundingHistory_sign skip
note bybit the position stream's first message held 1 of the 2 open positions
```

then `<venue> pass|fail` and `PASS` or `FAIL`. `not_run` means a check it depends
on failed, and `skip` that the account held nothing to check it with; neither is a
pass. The test's own output above says why. A `note` line is something a check saw
that is neither.

`NOT FLAT` means an account could not be closed: run the workflow with
`image=private-flatten`.

## The sign of funding

Gembo books a funding amount as positive when the account received it.
`FetchFundingHistory_sign` compares each payment in the funding history with what
the venue's ledger says it moved, and fails if they differ. Bybit's documentation
of its transaction log says that its funding has the opposite sign to the
execution list the history is read from, and the adapter passes the history's
through, so expect it to fail there.

A run holds its positions too briefly to be paid, and the history reaches back 48
hours, so there is something to compare only after another run held a position
through a settlement. The private e2e's `funding` suite does (see
[its README](../../cmd/e2e-private/README.md) for when to start it). Until then the
check reports `skip`.

## Recordings

A venue with no failed check prints the replies to its signed futures trading
requests (not the wallet, asset or user endpoints CCXT also calls), one
`recording ...` line each, with account IDs, keys, balances (and when they last
changed), wallet addresses and chain transaction hashes replaced (`Redact`).
Save the run's log to a file and, from `backend/`:

```
go run ./cmd/private-integration -extract . < run.log
```

They are written to `internal/exchanges/<venue>/testdata/private/recorded/`.
**This repository is public: read every file before committing it.**

The committed ones are what the adapters' parser tests read
(`recorded_test.go`; see [privatetest](../exchanges/base/privatetest/README.md)).
A run trades whatever is cheapest that day, so new recordings need the new
market's instrument record in `testdata/private/recorded_markets.json` and the
new values in those tests.

## Not covered

- A funding payment, unless an earlier run left one: see above.
- Removing margin: the order guard refuses it, so nothing in Gembo sends it.
- Every update of the position stream arriving. CCXT delivers only the first of
  updates that arrive together, so the stream can show part of a position until
  its next change; the REST read beside it corrects that.
- `FetchOrderBook` is public and has its own integration test.
