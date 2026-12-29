# liquidation-probe

Forces a real liquidation on a throwaway account and keeps what the venue said
about it, to check the markers of a forced close (issue #221) against real
replies. They have only been taken from the venues' documentation so far.

**It sends real orders**, outside `cmd/e2e-private` and with leverage the `ci`
caps do not allow. It does so through the order guard, with caps of its own: $10
a leg, one position, the leverage asked for. Only the owner runs it.

## Set up once

For each venue you test:

1. A **new sub-account** used for nothing else, with about $10 of USDT in the
   futures wallet (Bybit unified, Binance USDⓈ-M futures, OKX trading). The
   probe refuses an account with more than $25 free or with any open position.
   On Aster, which has no sub-accounts, and on Hyperliquid, whose money is USDC,
   use a wallet kept for this alone.
2. **One-way (net) position mode**, which Gembo assumes. On Bybit leave auto-add
   margin off; on Binance leave multi-assets mode off; on Aster leave multi-asset
   margin off.
3. An API key with read and futures trading only, no withdrawal. `collect` needs
   read only.

Only Docker is needed. `run.sh` reads the keys from `.env` in this folder, which
git ignores, one `NAME=value` a line with no quotes: `LIQ_BYBIT_API_KEY`,
`LIQ_BYBIT_API_SECRET` (and so for `BINANCE` and `OKX`, plus
`LIQ_OKX_API_PASSPHRASE`, and `LIQ_ASTER_API_KEY`, the main wallet's address,
with `LIQ_ASTER_API_SECRET`, an API wallet's private key; the same two for
`HYPERLIQUID`; `LIQ_WHITEBIT_API_KEY` and `LIQ_WHITEBIT_API_SECRET`). The `CI_*` variables are never read: to use the CI
test accounts, put their keys in under the `LIQ_` names. Keep it readable by you
alone (`chmod 600`) and delete it when you are done.

WhiteBIT has no isolated margin over its API (issue #337), so the probe opens its
leg cross: what stands behind the position is all the collateral the account
holds. Hold only a little more there than the margin and the fees, or the
liquidation price is far from the entry and the probe closes the position again.
The leverage it sets there is the whole account's and stays until it is set
again. -leverage must be one WhiteBIT offers (2, 3, 5, 10, 20, 50 or 100).

Binance caps a sub-account at 5x leverage, which puts a liquidation about 19%
away, so its keys can come from a main account instead: `BINANCE_API_KEY` and
`BINANCE_API_SECRET` in `backend/.env.production` (git ignores every `.env.*`
but `.env.example`). When that file exists and a leg is on Binance, `run.sh` uses
those two instead of `LIQ_BINANCE_*` and says so. Move the file aside to use the
CI account again. A new account may be held to a lower leverage than the market's
own maximum; if Binance refuses the leverage, nothing has been sent.

On the CI test accounts, do not start a private CI run while the probe is
waiting: it would find the probe's positions, and closing them there looks like a
liquidation that was not marked.

## Run

From `backend/`:

```bash
./cmd/liquidation-probe/run.sh plan -legs bybit:long,okx:short
```

No keys, nothing sent: the sizes, margin and leverage it would use.

```bash
./cmd/liquidation-probe/run.sh run -legs bybit:long,okx:short
```

Opens both legs at 50x isolated after you type `send`, and waits. Opposite sides
mean that a move either way takes one. When a leg goes, its trades are read, the
other leg is closed (which gives the close of our own to compare with), and both
are saved. Ctrl-C closes everything and saves what there is.

One leg is liquidated per run, so repeat until each venue has been the one taken.
For a single venue name one leg (`-legs binance:short`) and wait for the price to
move against it.

```bash
./cmd/liquidation-probe/run.sh gembo -legs bybit:long,okx:short
```

The same through Gembo: it starts every service on throwaway Redis and Postgres,
opens the pair with the built `gembo` at 50x (in a copy of `configs/config.yaml`
whose only change is the `ci` leverage cap), waits for the liquidation and checks
that the position records it, closes as `liquidated`, has the
`liquidation_detected` event and that the other leg was auto-closed. Run `run`
first: if a venue's trades are not marked, this will only say the same.

```bash
./cmd/liquidation-probe/run.sh collect -legs bybit:long -since 3h
./cmd/liquidation-probe/run.sh close -legs bybit:long,okx:short
```

`collect` saves the replies for what already happened; the side is the side the
position had. `close` closes what a run left behind, if it was killed or says
`NOT FLAT`.

Flags: `-symbol` (default `DOGE/USDT:USDT`), `-leverage` (default 50, at most 75;
OKX offers 50 on DOGE), `-max-wait` (default 6h, then everything is closed),
`-max-wallet`.

## What is saved

`backend/liquidation-results/<run>/`, ignored by git:

- `summary.txt`: per leg, whether Gembo's reading marks the trades as it should.
- `<venue>.json`: the trades as Gembo reads them, and the venue's replies to the
  signed requests: the position while open and once gone, the trades, the orders
  behind the closing trades. Account IDs and balances are replaced
  (`privatelive.Redact`), and a file that would hold a key is not written.
- `gembo-report.json` and `services.log` for `gembo`.

This repository is public: read a reply before it becomes a test fixture.

## What it costs and what it cannot test

A liquidated leg loses at most its isolated margin, about $0.11 at 50x on $5.50;
add the fees of a few orders. If the process is killed or the machine sleeps,
positions stay open: at most that margin is at risk, and `close` removes them.

Auto-deleveraging cannot be provoked, and positions this small are taken whole,
so partial liquidation stays untested.
