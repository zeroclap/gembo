# e2e-private

The private end-to-end run (issue #74, part of #64): the whole path an operator
uses, on the CI test accounts, **with real orders**. It starts every service,
picks the cheapest markets that pass the owner's rules, opens and closes
positions with the `gembo` CLI as a script would (issue #119), and checks what
`gembo` prints against what each venue says. Whatever happens, it ends with every
account flat.

Nothing runs it for you. No schedule and no push trigger starts it; the owner
runs it, or starts the private CI job (`infra/ci-private/`) on demand: see
[In the private CI job](#in-the-private-ci-job). A pull request label never runs
it.

## What it starts

Redis, Postgres, `market-data-collector`, `account-data-collector`, `api`,
`arbitrage-worker` and `position-manager`, all under `GEMBO_ENV=ci`, so they are
held to the same startup checks as production and to the `ci` caps of
`configs/config.yaml` (order $12, leg $15, venue gross $20, 2 positions, leverage
2). Every automatic path is on, in `live` mode (owner decision 8), armed entry,
exit by rules (`exit_order`), automatic margin top-up (`margin_topup`) and
closing before a liquidation (`margin_close`) included: they are on here so that
the `armed`, `rules`, `topup` and `margin_close` suites can test them, and stay
off everywhere else unless the owner switches them on. A position is topped up,
or closed in time, only when it is opted in, which only those two suites do.

- Redis and Postgres are throwaway and bound to loopback. With `-postgres-url` the
  run creates and drops a database on a server you name instead of starting one.
- The processes get a clean environment: the keys of the test accounts are **not**
  in it. The run stores them with `gembo credentials add`, as an operator would,
  and they are encrypted in the throwaway database.
- The run signs in as an operator it created, who is staff (`users.is_staff`, so
  that it can set and clear the kill switch), at the stack's API and at its admin
  API, which the run starts too. It drives `gembo`, and for staff's halt and
  resume `gembo-admin`, as a script does: `-api` names the API, every command
  takes `-json`, and the password and the keys go in on stdin.
  `GEMBO_CONFIG_DIR`, a directory that goes away with the run, is the whole
  environment of both, so no test account's key reaches them that way.
- Every read and every close the run makes at a venue itself uses a close-only
  order guard (`orderguard.NewCloseOnly`): it cannot open or increase exposure
  whatever it is asked.

## Use

```
e2e-private [-suites all|open_close,armed,rules,auto_paths,topup,margin_close,negative,funding]
            [-pairs all|cover|one] [-symbol SYM] [-close-leftovers]
            [-exchanges bybit,binance,okx,aster] [-deadline D] [-min-free-usdt N]
            [-expect-ip ADDRESS] [-ip-url URL] [-ip-wait 3m]
            [-bin-dir DIR] [-config FILE] [-redis-server PATH]
            [-postgres-url URL | -postgres-bin DIR]
```

From `backend/`: `make e2e-private` builds the services, `gembo` and
`gembo-admin` (from `../cli`) and the command and runs it;
`E2E_PRIVATE_ARGS="-suites open_close -pairs one"` narrows it. The image is
`make docker-build-e2e-private`, which gives Docker `../cli` as a second build
context. `-bin-dir` holds the five services, `admin-api`, `gembo` and
`gembo-admin`.

Keys come from the environment, the variables `private-smoke` reads
(`CI_<VENUE>_API_KEY`, `_API_SECRET`, and `_API_PASSPHRASE` for OKX). Only the CI
sub-accounts' keys go there.

| Flag | |
|---|---|
| `-suites` | What to run. A suite **named** here must run: one that cannot (no market in time, no settlement soon) is a failure, not a skip. Without the flag, or with `all`, a suite that cannot run is skipped, and a skip is never reported as a pass. `all` leaves out `topup` and `margin_close`, which run only when named. |
| `-pairs` | The pairs of venues the two-venue suites cover. `all`: every pair. `cover`: the two cheapest pairs that together trade every venue. `one`: the cheapest pair. A pair with no market that passes the rules is a failure under `all`, and under `cover` and `one` the mode is met or nothing is sent. |
| `-symbol` | Restrict the selection to one market, to repeat a run. It must still pass the rules. |
| `-close-leftovers` | Close a position found open on a test account at the start, and go on. Without it a leftover fails the run **and nothing is closed**: it may not be this run's. |
| `-deadline` | How long the suites may take. `0` allows for the suites chosen (26 minutes for `open_close` over every pair, 6 more with `rules`, 8 more with `topup` and 4 with `margin_close` beside others, more with `funding`). The cleanup runs after it with a time of its own. |
| `-min-free-usdt` | The free balance each derivatives wallet needs to start (default 10). The balance is never printed: the check says `ok` or `fail`. |
| `-expect-ip` | The public address the run must leave from. It is checked **first**, before a key is read, and waits up to `-ip-wait` (3 minutes) for the job's network to come up. It prints `egress_ip ok`, or `egress_ip fail` and sends nothing. Without the flag it is not checked, and an empty value is an error, not a way to switch the check off. |

Exit code: 0 when the run passed, 1 when it did not, or could not start, 2 for a
bad command line.

### In the private CI job

The job's own arguments, set by Terraform, are `-expect-ip=ADDRESS` and
`-exchanges=...`. A `gcloud run jobs execute --args` would replace them, and the
address check with them, so the workflow gives `-suites`, `-pairs`, `-symbol` and
`-close-leftovers` as variables of one execution instead. Each is the default of
its flag:

| Variable | Flag | Values |
|---|---|---|
| `E2E_PRIVATE_SUITES` | `-suites` | `all`, or suite names separated by commas |
| `E2E_PRIVATE_PAIRS` | `-pairs` | `all`, `cover`, `one` |
| `E2E_PRIVATE_SYMBOL` | `-symbol` | one market, or unset for the cheapest |
| `E2E_PRIVATE_CLOSE_LEFTOVERS` | `-close-leftovers` | `true` or `false` |

Hyperliquid is not in the default: name it to trade it (issue #246). Its smallest order is
worth 10 USDC, so with 10% headroom each order there is worth about $11. With a fifth
venue a run covers ten pairs and may take 58 minutes, so on the private CI job set
`job_timeout_seconds` to 4200 first.

WhiteBIT is not in the default either: name it to trade it (issue #337). It has no
isolated margin over its API, so the run starts `position-manager` with
`TRADER_CROSS_MARGIN_EXCHANGES=whitebit`, and the leverage set there, 2x, is the
whole account's. Its market list states no listing date, so a contract is taken
only if it was traded 30 days ago (`TradedOn`). Its smallest order on almost every
market is 5 USDT; BTC's smallest size is over the `ci` cap, so it is never picked.

`PRIVATE_ONLY_VENUES`, the workflow's `venues` input, narrows `-exchanges` to the
venues it names, here as in every private command. It never adds one.

A flag on the command line wins. An unset or blank variable changes nothing, and
a wrong one (a suite that does not exist, `close_leftovers=yes`) is a usage error
that stops the run before it starts: it is never read as a default.
`E2E_PRIVATE_SUITES=funding` binds the run to that suite exactly as `-suites
funding` does. The stack under test never sees these variables.

Start it from `infra/ci-private/README.md`, step 8: how to start a run, a
funding run (7 to 15 minutes before 00, 04, 08, 12, 16 or 20 UTC), how to read the
result and what to do on `NOT FLAT`. The job has an hour, 4 vCPU and 4 GiB; a
run's own deadline (45 minutes for the default run of six pairs, 38 with
`funding` alone named) and its cleanup (3 minutes) end inside the hour. With
every suite named it is 50, which leaves only a few minutes for the job's start,
so set `job_timeout_seconds` to 4200 for such a run.

## What goes through gembo

Everything the run asks of Gembo it asks with the binary (`gembo`, and
`gembo-admin` for what is staff's), and reads its JSON and its exit status. A command that exits non-zero, prints something else than it
should, or says something its exit status contradicts fails the step, and is not
tried again. (`pnl` and `positions preflight` exit 1 to answer "no"; the run
reads that answer.) When the API refuses a request, `gembo -json` prints the
error with the API's code, which is how the run knows to ask again on
`spread_threshold_met`.

| The run | Command |
|---|---|
| waits for the API to be up | `gembo health` |
| signs in | `gembo auth login -password-stdin` |
| stores the venue keys | `gembo credentials add -secrets-stdin` |
| reads the market data it picks the markets from | `gembo markets`, `gembo tickers`, `gembo funding-rates` |
| reads the order guard | `gembo guard` |
| checks that a size can be opened | `gembo positions preflight` |
| opens a position | `gembo positions open -yes` |
| waits for it to be open, closed or, when refused, failed | `gembo positions wait -for` |
| reads which way a pair is listed (`armed`) | `gembo opportunities funding` |
| arms a deal and cancels it (`armed`) | `gembo deals arm -yes`, `gembo deals cancel -yes` |
| arms a deal with rules (`rules`) | `gembo deals arm -enter ... -yes` |
| reads, adds, changes and cancels rules (`rules`) | `gembo rules show`, `gembo rules add -yes`, `gembo rules change -yes`, `gembo rules cancel -yes` |
| reads it and its orders | `gembo positions show` |
| finds it among the open or closed ones | `gembo positions list -status` |
| reads its funding payments (`funding` suite) | `gembo positions funding` |
| switches automatic top-up on and off (`topup`) | `gembo positions auto-margin ID on -yes`, `gembo positions auto-margin ID off` |
| switches closing in time on and off (`margin_close`) | `gembo positions margin-close ID on -yes`, `gembo positions margin-close ID off` |
| closes it | `gembo positions close` |
| reads the deal of a position it opened and closed (`open_close`, `armed`, `rules`, `topup`, `margin_close`) | `gembo deals show` |
| sets and clears the kill switch | `gembo-admin halt`, `gembo-admin resume` |
| reads the P&L and the ledger verdict | `gembo pnl show`, `gembo pnl reconcile` |
| compares each account's equity | `gembo pnl equity` |

The run exercises no other command, such as `flatten`, `pnl summary` or `pnl
recompute`.

After each open and close of `open_close`, the `deal recorded` step reads the
deal (issue #210): its offer is the typed one with the version `gembo` sent when
there was an opportunity to show, its events hold the operator's
`close_requested` and a `closed` with the reason the position has, and it is
closed. It reads only; no order is sent for it.

### What does not go through gembo, on purpose

- **One open under the kill switch, sent straight to the API.** `gembo` refuses
  such an open itself. The run checks that, and then sends one past it to check
  that `position-manager` refuses it too.
- **The [cleanup](#failure-and-cleanup)**, which must not depend on a program the
  run is testing. It has a sign-in of its own for that.
- **Reading and closing at a venue** with the account's own key, reading order
  books there, and restarting `position-manager`.
- **The execution log** (`rules`), a file of the run's directory that
  `position-manager` writes and no API serves. The `rules` suite holds it to what
  `gembo` prints.

## Suites

All checks read what the venue says, with the account's own key, not only what
`gembo` prints or Gembo's records say.

**`open_close`**: for every chosen pair, one funding and one spread position.
The funding one is opened with a max impact of 1 % and the spread one without
(issue #177). Preflight agrees that the size can be opened. Open; the position becomes `open`
and is listed as such; each venue holds its leg (the long on the long venue, the
short on the short one, the size that was sent); its orders have the venue's own
order IDs and are `filled`. Close; the position is `closed` with reason `normal`;
both accounts are flat; the close orders are recorded; it is listed as closed.

**`armed`** (issue #216): armed entry on the cheapest pair, the path that opens a
position with nobody asking. The direction is the one the funding opportunity of
the pair is listed in.
- A deal that waits for a net APR no market has: after several evaluations it is
  still armed, has no position and nothing has reached a venue; `deals cancel`
  ends it.
- A deal that any net APR meets, with a max impact of 1 %, armed for 5 minutes:
  `position-manager` must enter it by itself. The position becomes `open`, each
  venue holds its leg, the run closes it, both accounts are flat, and the deal
  holds the operator's arm, the strategy's entry on the offer it acted on, and the
  close. Its P&L, ledgers and equity are checked at the end with the others'. A
  deal that does not enter in time is cancelled, and the step says what the deal
  said holds it.

If the first deal does not wait, the second is not armed. The cleanup cancels, over
the API, every deal the run armed that still waits.

**`rules`** (issue #362): entry and exit by funding and spread rules, on the
cheapest pair, the other path that opens and closes with nobody asking. A market
cannot be made to move, so a rule is made to hold by a limit every market is
within, or never to hold by one none is, and a rule that holds later is one that
is changed. An order is stopped half way by the leg cap: three chunks are asked
for and only two fit under $15.
- A funding rule that does not hold: after several evaluations nothing has
  reached a venue. Changed to one that does, the position is entered. Exit rules
  are added to it, and the first of two closes it.
- A spread rule alone enters. Of two exit rules that close all at once, the
  second holds.
- Stopped half way: a restart of `position-manager` sends nothing again;
  cancelling the entry keeps what entered; a changed exit rule closes it by
  chunks.
- Stopped half way, an operator closes the position: the order ends and sends
  nothing more.
- Stopped half way, the entry expires: what entered is kept, and the run closes
  it.
- A stop-loss that the pair's spread has already reached closes the position as
  soon as it is there.
- A max hold of 45 s closes it.

The three scenarios that stop half way are a `skip` when the market's order is
too big for two of them to fit under the leg cap. Each scenario is checked from
the venues and the orders as the others are, and also:
- **from the execution log alone**, every order it sent, what each filled, at
  what price, how many chunks and how the order ended can be rebuilt, and agree
  with the order and the venue's orders. A gap fails;
- `deals show` tells what the rules did: the chunks, the spread they filled at,
  the rule or limit that ended it and why it ended.

Each scenario ends flat; one that does not is closed, and nothing more is armed
when it cannot be. A close that meets a chunk while it is out cannot be brought
about against real venues: `position-manager`'s unit tests have it.

**`auto_paths`**: on the cheapest pair.
- The reactor: one leg is closed **at the venue**, past Gembo, and position-manager
  must see it, close the other leg and record `auto_close`.
- The spread monitor: a spread position with a target and stop-loss a few hundredths
  of a point either side of the exit spread and a 45 s max hold. A target cannot be
  forced (the API refuses a threshold that is already met, issue #61), so the
  max hold is the backstop: the step says which of target, stop-loss or timeout
  closed it. When only the timeout did, the target and stop-loss path was **not
  tested**, and that is a skip.

**`topup`** (issue #377): automatic margin top-up, **only when named**
(`-suites topup`). On the run's pairs, until every venue of them has been
tested: a position at 2x, about half its price from liquidation, is opted in with
`gembo positions auto-margin ID on -trigger 70 -target 75`. It checks that
without `-now` this is refused (`trigger_met`), and that with it each leg is
topped up, then:
- no transfer is over the `ci` cap of one ($1), no leg is given more than $2 and
  no account more than $4;
- **the venue itself** shows the margin: the leg's liquidation price moved away,
  or its collateral grew;
- the deal tells each transfer, which is what the inbox is filled from;
- after `auto-margin off` nothing more is sent for 45 s.

Each account needs about $2 of free balance over what the position's margin takes
(the reserve), besides what is added, which comes back with the close. A day's
caps are counted from the run's own database, so a second run starts them again.
A leg on cross margin (WhiteBIT) is named as not covered. The run does not start
`notifier`, so no message is checked.

**`margin_close`** (issue #379): closing a pair before a venue takes a leg,
**only when named** (`-suites margin_close`). On the run's pairs, until every
venue of them has been tested: a position at 2x is opted in with `gembo positions
margin-close ID on -trigger 70`, a level over the distance it has, so nothing has
to move. It checks that without `-now` this is refused (`close_met`), and that
with it:
- **both legs** are closed, under the reason `liquidation_risk`;
- the venues are flat and the two close orders are recorded;
- the deal says what the close was decided on: the trigger, the distance seen and
  the level.

It costs what one `open_close` cycle does. A leg whose venue states no
liquidation price does not trigger it, and the other leg's does. It does not test
a leg the venue really is about to take, a venue that cannot be read, or a close
that meets a running stepped open: `position-manager`'s unit tests have those. The
run does not start `notifier`, so no message is checked.

**`negative`**: on the cheapest pair, each refused with nothing reaching a venue.
An open with a max impact no book can meet (0.0000001 %), refused before
anything is stored; an order three times the size (over the order cap); an open under the kill switch,
which `gembo` will not ask for and `position-manager` refuses when asked past it;
any open with `position-manager` restarted in `dry_run`. It also checks that a
**close** goes through under the kill switch. The kill switch is cleared
again, and the mode put back to `live`, whatever happens.

**`funding`**: holds a funding position through a settlement. It needs a market
whose two venues settle within two minutes of each other, at least a minute from
now. A default run takes one settling within 5 minutes and skips the suite if
there is none; `-suites funding` waits for one up to 10 minutes and fails if there
is none. It checks that the funding paid is recorded for both legs and that the
P&L's funding is the sum of the payments.

**At the end, for every position of the run**: the P&L is complete, each leg
opened and closed the same quantity, fees were paid and are plausible, net is
price plus funding less fees, and a position opened with a max impact has a
predicted fill on both legs, one without has none; the reconciliation against the venue's own ledger
says `matches` (it waits up to 8 minutes for the ledgers to be read); and each
account's equity change against the net P&L of its positions agrees, with no
position of the run differing.

The equity comparison needs a position between two records of the account's
balance with nothing open, and `position-manager` makes such a record when a
position closes. An account with one position of the run has none from before it,
so its comparison is a `skip`, also in a suite named by flag: a run of `armed`,
`funding` or `negative` alone does not check account equity. `open_close` does.

### Max impact

The positions opened with a max impact (`open_close`'s funding ones and the
`funding` suite's) have both books read by `position-manager` right before their
orders, and their P&L step prints, per leg, the quoted price, the average fill the
book predicted and the one that filled:

```
pass open_close / bybit/okx / funding P&L: long quoted 8.001 predicted 8.001 filled 8.002; short quoted 8 predicted 8 filled 7.999
```

The line is information: a difference between predicted and filled does not fail
the run. A live run exercises the refusal at create with the tiny limit. It cannot
make a book turn thin between the create and the order, so `position-manager`'s own
refusal is tested in its unit tests only.

## Which markets

Chosen automatically, never by hand, from what the stores hold. Owner decision of
2026-12-05; the values are `DefaultRules()` in `internal/e2eprivate/selection.go`
and may be adjusted if too few markets pass.

- crypto, trading (not pre-market), listed on both venues at least 30 days;
- 24 h volume at least 1,000,000 USDT on each venue; bid-ask spread at most 0.05%;
  the two venues' prices within 1%;
- at least 100 times the order's value resting within 0.1% of the best price, on
  both sides of the book, on each venue (read at the venue, one REST call);
- no funding settlement within 10 minutes (except the funding suite), and both
  venues must say when the next one is;
- the order is the smallest that both venues take (a whole number of steps on
  each, above each venue's minimum with 10% headroom on a minimum given in money),
  worth at least 5.50 and at most 10 USDT. **The same size is used on every
  venue.** Nothing is rounded to pass the check (`internal/pkg/ordersize`);
- the cheapest by estimated cost: fees on both sides plus the spread.

## What it spends

What the order guard's `ci` caps allow and what the orders cost in fees: cents.
It adds no limit of its own and keeps no account of money.

## Failure and cleanup

After the suites, always, with a time of its own, and also after a failed step,
the run's deadline or an interrupt (Ctrl-C):

1. position-manager is put back in `live` if a step left it in `dry_run`, because
   a close needs it;
2. the kill switch of the stack under test is set, so that no automatic path can
   open exposure while the accounts are flattened (a close is never held back by
   it, and the stack goes away with the run), and every deal the run armed that
   still waits, and every work order it armed or added, is cancelled;
3. each position that is still open is closed through the API, not with `gembo`.
   This includes one whose open `gembo` reported as failed;
4. every account is read at the venue and, if it holds anything, flattened with
   reduce-only orders that need neither the API nor the database, and read again.
   This works whether or not the API could be reached.

An account that still holds a position at the end fails the run, loudly (`NOT
FLAT`). If that happens, or the process was killed outright, close the accounts by
hand:

```
private-flatten            # see cmd/private-flatten/README.md; make docker-build-private-flatten
```

## Output

One line per step, then how each account ended, then `PASS` or `FAIL`. A
step names the suite, the pair and what it checked. A failing step says why. For a
failed run the last lines of each service's log follow. It holds no key, account
ID or balance.

```
pass open_close / bybit/okx / funding open (6.0s)
fail open_close / bybit/okx / spread legs at the venues: okx holds no short leg of SOL/USDT:USDT
cleanup bybit flat ok (found 0)
cleanup okx flat ok (found 1)
FAIL
```

## Not verified

Verified, with no key and no order:

- the suites, selection, cleanup and exit paths, against fakes that play the API,
  `gembo`, the venues and the clock and break one thing at a time
  (`internal/e2eprivate`'s tests, under the race detector);
- that the run's driver and the built `gembo` and `gembo-admin` agree on flags,
  exit statuses and JSON, against the APIs' real handlers
  (`TestGemboCLIDriverOfTheE2E...` in `internal/service/api`);
- the venues' **public** order book calls, live (`make test-integration`);
- that the real stack starts under the `ci` profile in the `e2e-private` image:
  Redis, Postgres, all five services, `gembo` finding the API healthy, signing in
  and reading the market data, position-manager in `live` with every automatic
  path on and the `ci` order cap, the kill switch set and cleared, and a restart
  into `dry_run` (`TestStackStartsUnderTheCIProfile`, build tag `e2e`; set
  `E2E_PRIVATE_BIN` to the directory of the built binaries).

Not verified: no order has been sent and no private key has been used since the
run drives `gembo` (issue #119). A real run will show what the fakes could not:
how long each venue takes to list a fill, a position and a ledger row, whether
the timeouts in `DefaultTiming()` are right, and whether the account collector
sees a leg closed at the venue in time for the reactor test.

The max impact of an open (issue #177) has not run on the test accounts: it is
verified against the fakes and the real handlers only, until the next run.

The `armed` suite (issue #216) has not run on the test accounts: armed entry is
verified against fakes, a real Postgres and the real API handlers only, until the
owner runs it.

The `rules` suite (issue #362) has not run on the test accounts, and no order by
rules has been sent on a real account: it is verified against fakes, a real
Postgres and the real API handlers only, until the owner runs it.

The `topup` suite (issue #377) has not run on the test accounts, and Gembo has
added no margin by itself on a real account: it is verified against fakes, a
real Postgres and the real API handlers only, until the owner runs it. Not seen
on a venue: what the ledger shows of a margin transfer.

The `margin_close` suite (issue #379) has not run on the test accounts, and Gembo
has closed no position before a liquidation on a real account: it is verified
against fakes, a real Postgres and the real API handlers only, until the owner
runs it.

The private CI job (`infra/ci-private/`) can run this image: `ci-private.yml` takes
`image: e2e-private` and the run flags as inputs, and the job has the time, the
room and the egress check for it. The owner applies the Terraform and starts the
first run; the workflow has not run yet.
