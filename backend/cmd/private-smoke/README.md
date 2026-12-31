# private-smoke

The read-only check of the CI test accounts (issue #72): it reads each venue's
balance, one position and the trade list (issue #69), and what Gembo shows of the
account (issue #374), and prints only `ok` or `fail`.

It uses the same adapter constructor and reads as Gembo's services. It cannot
place, change or cancel anything.

## Use

```
private-smoke [-exchanges bybit,binance,okx,aster,hyperliquid,whitebit] [-symbol BTC/USDT:USDT]
              [-timeout 1m] [-expect-ip ADDRESS] [-ip-url URL] [-ip-wait 3m]
```

Build the image with `make docker-build-private-smoke` (from `backend/`).

Keys come from these environment variables, set by the job from its secrets.
No `.env` or config file is read, and the image holds no key.

| Venue | Variables |
|---|---|
| bybit | `CI_BYBIT_API_KEY`, `CI_BYBIT_API_SECRET` |
| binance | `CI_BINANCE_API_KEY`, `CI_BINANCE_API_SECRET` |
| okx | `CI_OKX_API_KEY`, `CI_OKX_API_SECRET`, `CI_OKX_API_PASSPHRASE` |
| aster | `CI_ASTER_API_KEY` (the main wallet's address), `CI_ASTER_API_SECRET` (an API wallet's private key) |
| hyperliquid | `CI_HYPERLIQUID_API_KEY` (the main wallet's address), `CI_HYPERLIQUID_API_SECRET` (an API wallet's private key) |
| whitebit | `CI_WHITEBIT_API_KEY`, `CI_WHITEBIT_API_SECRET` |

Only the CI sub-accounts' keys (issue #72) go in these variables. Aster has no
sub-accounts: use a wallet kept for tests, and one on Hyperliquid too. What
Hyperliquid is asked here is public, by the main wallet's address, so a pass says
nothing about its API wallet's key. WhiteBIT has no testnet: its account is a
real one.

## Output

One line per check:

```
egress_ip ok
bybit balance ok
bybit position ok
bybit trades ok
bybit ledger ok
binance credentials fail
```

| Line | `fail` means |
|---|---|
| `egress_ip` | Only with `-expect-ip`. For all of `-ip-wait`, the public IP was another one or could not be read. Nothing else runs, so no key is used. |
| `<venue> credentials` | A variable is missing or empty. The venue is not called. |
| `<venue> balance` | The balance read returned an error or overran `-timeout`. |
| `<venue> position` | The same, for the position read of `-symbol`. No open position is a normal answer. |
| `<venue> trades` | The same, for the account's trades of `-symbol` over the last 24 hours. No trade is a normal answer. |
| `<venue> ledger` | The same, for the venue's own ledger of the account (Bybit's transaction log, Binance's income history, OKX's bills) over the last 24 hours, which the P&L reconciliation reads (issue #70). An empty ledger is a normal answer. It says only that the request and the reply were understood, not that the rows were read right: that is compared against the test accounts' real positions. |
| `<venue> key` | The venue did not say whose the key is and what it may do (issue #374). This and the lines below are not made for WhiteBIT, whose account Gembo does not read yet. |
| `<venue> wallets` | One of the account's wallets could not be read. |
| `<venue> networks` | Bybit, Binance and OKX only. The venue's networks could not be read, or one in Gembo's table (`internal/pkg/networks`) is not there under that name with that token contract, so its route is closed. |
| `<venue> addresses` | The same venues. The deposit addresses could not be read. None is created. |
| `<venue> movements_<kind>` | The deposits, withdrawals or transfers of the last 14 days could not be read. |

What a venue does not serve to the key, such as a sub-account's withdrawals on
Bybit, is `ok`: it is the answer Gembo shows.

The egress check keeps asking until it sees the expected address, because a
job behind a VPC network can start before it can reach anything. No key is used
before then.

Exit code: 0 when every line says `ok`, 1 when any says `fail`, 2 for a bad
command line.

A failed read of the account (`key` to `movements_...`) says why after the
`fail`: in Gembo's own words, with the number of the venue's error and the names
and contracts of its networks, which are public. No other `fail` gives a reason,
on purpose: venue errors can carry account data.
Anything the libraries print or log is discarded. A crash of the Go runtime
itself would still write a stack trace to stderr, so whatever runs this should
copy only the lines above into a public log.

A `balance fail` points at the key, its permissions, its IP allowlist or the
network. A `balance ok` with a `position fail` points at the position read.
