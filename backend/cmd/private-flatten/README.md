# private-flatten

Closes every position the CI test accounts hold, with the key CI keeps for each
venue and nothing else (issue #74). No database, no Redis, no `position-manager`.
It is the emergency command after a private run that failed or was killed, and
what `e2e-private` ends with in its own cleanup (`internal/accountflat`).

## Use

```
private-flatten [-exchanges bybit,binance,okx,aster,hyperliquid,whitebit] [-timeout 2m]
                 [-expect-ip ADDRESS] [-ip-url URL] [-ip-wait 3m]
```

Build the image with `make docker-build-private-flatten` (from `backend/`). Keys
come from the variables `private-smoke` reads (`CI_<VENUE>_API_KEY`, `_API_SECRET`
and, for OKX, `_API_PASSPHRASE`); no file is read and the image holds none. Only
the CI sub-accounts' keys go there.

## What it can and cannot do

Every order it sends is a **reduce-only market close**, sent through a close-only
order guard (`orderguard.NewCloseOnly`) that cannot open or increase exposure
whatever it is asked, and has no kill switch or cap to hold a close back. It
reads the account's USDT linear positions at the venue, closes each, and reads
the account again until it is flat or `-timeout` is up. A close that the venue
refuses because the position is already gone is not an error: the next read says
what is left.

## Output

Two lines per venue, which never hold an amount, a symbol or a key:

```
bybit found 2
bybit flat ok
okx credentials fail
binance flat fail
```

| Line | Meaning |
|---|---|
| `<venue> found N` | The account held N positions when it was read. |
| `<venue> flat ok` | It was read as holding nothing at the end. |
| `<venue> flat fail` | It still held a position, or could not be read, at the end. |
| `<venue> credentials fail` | A variable is missing or empty. The venue is not called. |

With `-expect-ip` the command first waits (up to `-ip-wait`) to be seen at that
address and uses no key from another: it prints `egress_ip ok`, or `egress_ip fail`
and stops. The keys are bound to the private CI job's address, so this is how the
job runs it: `ci-private.yml` with `image: private-flatten`, which gets the job's
own `-expect-ip` and `-exchanges` arguments like the other private images. See
`infra/ci-private/README.md`, step 8.

Exit code: 0 when every account ended flat, 1 when any did not, 2 for a bad
command line.

A `fail` gives no reason, on purpose: venue errors can carry account data. Run it
again, or look at the account at the venue.
