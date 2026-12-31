# moveslive

The round trips that move **real money** (issue #384, phase 3 of #344): one test
that moves a small amount of USDT through the plan, the transfer guard and
`wallet-manager`, against the real venues, and back.

Only the owner runs it, and nothing else does: it is behind its own build tag,
`private_moves`, which no `make` target but `test-private-moves`, no image and no
CI job sets.

## Keys

A **transfer key** of each account: a key that may move funds between the wallets
(and, for a master account, to and from its sub-accounts) and **may not
withdraw**. It is not the trading key. The test refuses a key that may withdraw,
or whose venue does not say.

| Variable | What |
|---|---|
| `MOVES_VENUES` | the venues to run, of `binance`, `bybit`, `okx`; a named one with no keys fails |
| `MOVES_<VENUE>_API_KEY`, `_API_SECRET`, `_PASSPHRASE` | the transfer key of the account (the passphrase for OKX) |
| `MOVES_<VENUE>_SUB_API_KEY`, `_API_SECRET`, `_PASSPHRASE` | optional: a sub-account's, for the round trip between it and the account above, its master |
| `MOVES_<VENUE>_SUB_NAME` | the sub-account's email on Binance, its name on OKX |
| `MOVES_AMOUNT` | USDT per move, 1 when unset, 5 at most |

Before it, the landing wallet (spot on Binance, funding elsewhere) of each account
needs that much USDT free. Binance states no kind of a sub-account on its own
key, so the master-and-sub round trip there is the venue check still to be made.

## Run

From `backend/`, from an address the keys allow:

```
MOVES_VENUES=bybit make test-private-moves
```

It moves funds from the landing wallet to the trading wallet and back, then, with
a sub-account, from its landing wallet to the master's and back. A move that does
not arrive fails the test and says which wallet the money may have left: look at
the venue. Nothing is retried by hand, and no step is sent twice.

## What it has not shown yet

Nothing here has run against a venue. What the adapters read from the venues'
documentation and no reply has confirmed: OKX's transfer types (in particular 3,
a sub-account's own key), its permission for it and the UID of its sub-account
list; Binance's reply to a universal transfer and its history fields, and what a
sub-account's key says of itself; Bybit's reply to a transfer whose id it has seen.
