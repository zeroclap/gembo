# private-reconnect-check

Runs the position feed of each CI test account on the venue's private stream,
cuts its connections five times, and checks that the stream's session is
replaced, a socket opens again and the REST read of the open positions goes on
(issue #68). It is `cmd/reconnect-check` for the private position streams of
Bybit, Binance, OKX, Aster, Hyperliquid and WhiteBIT. Built with the race detector, it also
checks CCXT for the data races that crashed the collector (issue #42).

```bash
make private-reconnect-check                                # every venue
make private-reconnect-check PRIVATE_RECONNECT_EXCHANGES=okx # one venue
```

It takes about 3 minutes. It needs the `CI_*` keys of the test accounts in the
environment (the ones `private-smoke` and `e2e-private` read, see
`internal/ciaccounts`), direct egress to the exchanges (non-US for Bybit and
Binance) and cgo. Run it only when the owner says so, and only with the test
accounts' keys.

## On the private CI job

The test accounts' keys are bound to the address of the private CI job
([`infra/ci-private`](../../../infra/ci-private/README.md)), so that is where to
run it. The workflow builds the image (`make docker-build-private-reconnect-check`,
with the race detector compiled in) from the commit it is started on:

```bash
gh workflow run ci-private.yml --repo zeroclap/gembo --ref main -f image=private-reconnect-check
```

A run from another branch (`--ref BRANCH`) waits for the owner's approval. The
job passes `-expect-ip`, and the address is checked before any key is used. The
workflow shows only whether it passed. The lines it printed are in the private
log bucket: step 4 of that README has the command that reads them.

It sends no order and cannot: the adapters are built with no order guard, and
the only calls it makes are the venue's public markets, a private position
subscription (`WatchPositions`) and a REST read of the open positions. It prints
counts and times, never what an account holds, a key, or text a venue sent.
`-verbose` logs the feed's warnings to stderr, which can carry what a venue said;
use it on the test accounts only.

## What it does

1. Starts one position feed (`internal/pkg/positionfeed`) per venue, as
   `account-data-collector` does: the stream under `wsfeed`, and the REST read
   every 15 s. All traffic goes through a local CONNECT proxy.
2. Lets the sessions open for 30 s, then watches 30 s with nothing wrong (the
   *baseline*).
3. Five times, at 0, 12, 20, 45 and 58 s, closes every tunnel and refuses new
   ones for 5 s.
4. Watches until 60 s after the last outage ended; at 30 s it takes a second look
   (the *settling time*).

## What fails it

These do not depend on what the account does:

- **Nothing to cut.** The stream's socket was not open, or no REST read of the
  positions had completed, before the outages.
- **The outages did not end the session.** Sessions are thrown away and replaced
  when their connection fails. If the count did not rise, CCXT went on with the
  session on its own, which is what issue #40 found it does not do reliably.
- **No socket opened after the last outage ended.**
- **The stream kept replacing sessions** after the settling time. A stream that
  has recovered holds one session.
- **The REST read did not complete again after the last outage ended.** This is
  the floor `position-manager` relies on while the stream is down.
- **No connection went through the proxy**, so nothing was cut.
- A race report on CCXT's market loading (`LoadMarkets`, `SetMarkets`) or
  reconnect backoff (`CalculateWsBackoffDelay`), or one whose racing access is in
  this repository. Other reports are listed, not failed. The rules and the
  reports left on the pinned CCXT are those of `cmd/reconnect-check/README.md`.
- A venue whose key is not in the environment, whose adapter cannot be built, or
  whose feed cannot be started.

## What it cannot judge

A position stream says nothing while nothing happens on the account, and the test
accounts are flat. So **a quiet stream is not judged on delivering again**, and
the run says so (`notice: delivery was not judged`). A stream with at least 5
messages in the baseline that delivers none after the last outage fails. To
judge delivery, run it while the account's positions are changing, for instance
during `make e2e-private`.

A socket that opens is not a subscription that was accepted: the check shows that
the session was replaced and connected, and that the feed as a whole is still
reading, not that the venue is sending this account's position updates on the new
session. That is what a message after the outages shows.

## What to look for

Besides pass or fail, read the lines it prints:

- `stream sessions N before the outages, M after; 0 after the settling time`.
  Each outage ends the session, and each attempt the proxy refuses while it
  refuses ends another, so M is several times the number of outages. Nothing
  fixes M, so read it with the goroutine line below. The last number must be 0.
- `latest socket opened … after the last outage ended`: how long a venue took to
  come back. Seconds, not tens of seconds.
- `latest REST read … after the last outage ended`: at most the 15 s interval
  plus a read.
- `goroutines: N before the outages, M after recovery`. A replaced session must
  release what it held. A count that grows with the number of replacements points
  at a leak: on **Binance**, where each stream session asks for a listen key and
  CCXT keeps it alive on a timer, look at this line first, and run once with
  `-recovery 3m` to see whether it comes back down.
- The race summary: a guarded report fails, the rest are listed. A report that is
  not in the list in `cmd/reconnect-check/README.md` is worth reading.

## Accepting a CCXT release

A CCXT bump is accepted under the rule in `cmd/reconnect-check/README.md`. Add
this run to it once the owner has made it on the test accounts: a CCXT release
that makes a private session survive a cut connection on its own, or leak what it
held, would show here and not in the public check.
