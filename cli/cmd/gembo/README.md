# gembo

The operator's command line for Gembo's API (issue #71): sign-in, exchange keys
and balances, market data, opportunities and what a trade on one would make,
positions, the order guard, the platform halt for staff, a pause of your own trading,
flatten, P&L, health, and a current API.

It is a thin client. It signs in with the API's own authentication and calls
its routes. It has no database, Redis or venue access, and it links none of
their code, so everything it causes passes the API's checks and then
`position-manager`'s order guard (`backend/internal/pkg/orderguard`). `gembo`
itself sends no order: `positions open` (also `deals enter`), `close`,
`increase`, `reduce` and `add-margin` ask, and `position-manager` decides.

It lives in `cli/`, a Go module of its own (`github.com/zeroclap/gembo/cli`,
issue #114), and the module requires nothing from the backend. It reads the
API's replies into types of its own (`internal/gembocli/wire.go`), with only
the fields a command reads. The logic is in `internal/gembocli`, which the tests
drive against a fake API; the backend's tests (`backend/internal/service/api/
gembocli_contract_test.go`) build this binary and run it against the real
handlers, so that a change to a route or a field the CLI reads fails there. They
run for a pull request that changes `backend/` and on every push to main, not
for one that changes only `cli/`: a route or field the CLI starts to read must
already be served by the backend, or come in the same pull request.

## Build and run

From `cli/`. It has no image: it runs on the operator's machine, built from
the checkout.

```
make build                                       # bin/gembo
go run ./cmd/gembo -h
```

`make test`, `vet`, `lint`, `tidy` and `vulncheck` check the module, and none of
them needs Redis, Postgres or a network. CI does not run the backend's contract
tests for a pull request that changes only `cli/`, so after a change that makes
the CLI read a new field or route, run `make test-cli-contract` from `backend/`
before pushing.

## Which API

Name your APIs once and pick one, the way `gcloud config set project` picks a
project (issue #113):

```
gembo api add prod https://gembo.example.com
gembo api add dev http://localhost:8080
gembo api use dev                                # the current API
gembo api use -admin staff                       # the current admin API, for halt and resume
gembo api list                                   # marks the current one, and says who is signed in to each
gembo api current
gembo api remove prod
```

`-api` takes the name of an API or its address, for one command. Without it a
command goes to the current API. With neither, nothing is sent: no address is
assumed, not even this machine's.

A current API means a command can reach production without naming it, so:

- **It is never silent.** A command that takes its API from the current one says
  so on stderr before it does anything (`gembo: using the current API prod
  (https://gembo.example.com)`). stdout, `-json` included, is the same as with
  `-api`.
- **Orders and the guard name their API.** Every command that asks first
  (`positions open`, `increase`, `reduce`, `add-margin` and `delete`, `deals enter`,
  `arm` and `cancel`,
  `credentials remove`, `flush`, `flatten`) puts it in the question; `positions
  close`, `halt` and `resume` put it in what they print. When `-api` chose it,
  the commands they suggest next repeat it.
- **A session belongs to an address, not a name.** Removing a name and adding it
  again with another address takes no token along: the new address has no session
  until you sign in to it. A name that is taken keeps its address until it is
  removed.
- **The same transport rules.** Plain `http` is accepted only for this machine
  (`localhost`, `127.0.0.1`, `::1`), checked when an address is added and again
  when it is used: reach any other API over `https`, or through a tunnel to
  localhost. Redirects are not followed.
- **An empty `-api` is an error**, so that an unset variable in a script does not
  mean "the current one".

The names are kept in `config.json`, beside `sessions.json` and as protected:
mode 0600 in a 0700 directory, replaced whole by a rename, refused when other
users can read it, and never written over when it is corrupt or from a newer
`gembo`. While it cannot be read, an address still works (`gembo -api
https://gembo.example.com halt`). A name is up to 32 lower case letters, digits,
`-` and `_`.

### The admin API

Staff's commands (`halt`, `halt change`, `halt show`, `halt history` and
`resume`) go to the admin API, which is an API of its own, on an address of its
own (issue #398). It is reached by `-api`, or else as the **current admin API**,
never as the current API:

```
gembo api add staff http://localhost:8082        # say, through a tunnel to the host
gembo api use -admin staff
gembo -admin auth login                          # staff only
gembo halt -kind maintenance -message "Back by noon." -back 90m
```

`-admin` before a command takes the current admin API where that command would
take the current one: `gembo -admin auth status`, `gembo -admin auth logout`.
`halt`, `resume` and `guard totals` need no `-admin`. A run that takes the current admin API
says so on stderr. The admin API has a sign-in of its own: its token is not good
at the private API, nor the other way round. `halt` and `resume` sent to the
private API are refused (`staff_only`) and say what to do instead.

## Sign-in

Sign in once; every command after it uses the session (issue #108).

```
gembo auth login                                 # asks for the email, then the password (not echoed)
gembo -api prod auth login                       # another API, by name or address
gembo auth status                                # who is signed in, until when, and does the API agree
gembo auth logout                                # end this token at the API, then forget it
gembo auth logout -everywhere                    # end every token of this user, on every machine
```

`auth login` says which API it is signing in to, before it asks for anything,
signs in with the API's own login (`POST /v1/auth/login`) and keeps the token it
gets in `sessions.json` in the user's config directory: `~/.config/gembo` on
Linux, `~/Library/Application Support/gembo` on macOS, `%AppData%\gembo` on
Windows.

- **One session per API address.** A token is sent only to the API it was issued
  by. Signing in does not change the current API: only `api use` does. `auth
  status` lists the sessions of the other APIs.
- **The file is private.** Mode 0600 in a 0700 directory, replaced whole by a
  rename so that a crash leaves the old one. A file that other users can read is
  refused (as `ssh` does a key) with the `chmod` that fixes it. A file that is
  corrupt or from a newer `gembo` is an error, and no sign-in replaces it.
- **It lasts as long as the API's token.** 24 hours by default (the API's
  `AUTH_TOKEN_TTL`), with no refresh: sign in again after it. A session that has
  ended is refused before anything is sent, with the command to run. If the API
  refuses a session that has not ended (its signing key was changed, say), the
  error says to sign in again.
- **The password is typed, never kept.** It is read without echo, or from stdin
  with `-password-stdin`, and is sent only to the API. It is never read from a
  flag or the environment, so none reaches a shell history, a process list or a
  child process.
- **`auth logout` ends the token at the API, then forgets it** (issue #112). It
  asks the API (`POST /v1/auth/logout`) to refuse that token from now on, on
  every route, and then removes the stored copy, so a copy that someone made
  stops working too. Only that token is ended: a session on another machine goes
  on. When the API cannot be reached or will not end it (an API older than this
  `gembo` has no such route), the session is forgotten all the same, and the
  command says the token stays valid until it expires, with the time, and exits
  1. `logout -all` does this for every API's session, and works on a file that
  cannot be read, by removing it; the tokens in a file that cannot be read are
  not asked to end.
- **`auth logout -everywhere` ends every token of the user** (issue #112), on
  every machine and for every sign-in, and not only the stored one: use it when
  a token may have leaked and no one can tell which copy. The API
  (`POST /v1/auth/logout-all`) records that every token of the user issued up to
  now is refused, and the same check that reads the denylist reads it, so no
  request costs more. It needs a token the API still accepts, since the API has
  to know who is asking: with a token the API already refuses (ended, expired, or
  a user that is gone) nothing is ended, the command says so (`not_asked` with
  `-json`), forgets the session all the same, and exits 1. Sign in again and run
  it again. `-all -everywhere` does it for every API's session, each with its own
  token.
  - Tokens carry their issue time in whole seconds, so everything issued in the
    second of the logout is ended with the rest, a sign-in made then included:
    wait a second, then sign in again. A token issued a second or more after is
    accepted.
  - It ends tokens issued up to the logout and no others: it is not a lock on
    the account. Someone who has the password signs in again. Change the password
    for that; there is no command for it yet.
  - It is one API's record (Redis): a flush does not wipe it, and it is kept for
    as long as a token lives.
- **Deleting a user ends its tokens.** The API looks the user up on every
  request, so a token whose user is gone gets 401 (`account no longer exists`)
  from every route on its next request, with no delay. Changing the API's
  `AUTH_JWT_SECRET` ends every user's tokens at once.
- **A token issued before the API could end tokens carries no id** and is
  refused: sign in again once after the API is upgraded.

A script signs in without a terminal, and names its API on every command, so
that it does not depend on which one is current:

```
pass show gembo/operator | gembo -api https://gembo.example.com auth login -email me@example.com -password-stdin
gembo -api https://gembo.example.com positions list
```

| Variable | Meaning |
|---|---|
| `GEMBO_CONFIG_DIR` | Where the sessions and the named APIs are kept, as an absolute path. Default: `gembo` in the user's config directory. A script that must not share the operator's sessions gets a directory of its own. |

`GEMBO_EMAIL` and `GEMBO_PASSWORD` are no longer read; a run that finds them set
and no sign-in says so.

## Commands

`-api`, `-json` and `-timeout` go before the command. A command's own flags go
before its arguments: `gembo -json positions list -status open`. `credentials
update` and `remove`, `deals cancel`, and `positions increase`, `reduce`,
`add-margin` and `delete`, take them on either side.

| Command | What it does |
|---|---|
| `auth login [-email E] [-password-stdin]` | Signs in and keeps the session (above). Asks for what it is not given, on a terminal; without one it needs `-email` and `-password-stdin`. |
| `auth status` | The API in use and how it was chosen, the current API, who is signed in, when the session ends, and the sessions of other APIs. Asks the API (`GET /v1/account`) whether it still accepts the session, and exits 1 unless it does. |
| `auth logout [-all] [-everywhere]` | Asks the API to end the stored token of the API in use, or of every API, then forgets it. `-everywhere` asks it to end every token of the user instead, which needs a token the API still accepts. Exits 1, after forgetting, when a token could not be ended, and says how long it stays valid. Exits 0 when there is no session. |
| `api add NAME URL` | Names an API ([Which API](#which-api)). A name that is taken keeps its address. |
| `api use [-admin] NAME` | Makes it the current API, or with `-admin` the current admin API, which `halt` and `resume` go to. |
| `api list` | The named APIs, the current one marked, and who is signed in to each, as stored on this machine. |
| `api current [-admin]` | The current API, or the current admin API. Exits 1 when there is none. |
| `api remove NAME` | Forgets a name; removing the current one leaves none. The session for its address stays. None of the `api` commands asks anything of an API. |
| `credentials list` | The exchange accounts stored for you: id, exchange, title, the last four characters of the key, and which is the default of its exchange (`GET /v1/account/credentials`). How the last check of each key ended is shown, with its warnings. Never a secret. |
| `credentials add -exchange E -title T [-default] [-secrets-stdin]` | Stores an exchange API key (`POST /v1/account/credentials`). The key, the secret and for OKX the passphrase are asked for without echo, never taken from a flag or the environment ([Exchange keys](#exchange-keys)). |
| `credentials update [-title T] [-default[=false]] [-new-key [-secrets-stdin] [-same-account]] ID` | Changes a stored account's title, default flag or key (`PUT /v1/account/credentials/{id}`). What is not given stays as it is. A new key must be of the same account ([Accounts and wallets](#accounts-and-wallets)). |
| `credentials check [ID]` | Asks the venue whose account a stored key is of, or every one, and what it may do (`POST /v1/account/credentials/{id}/check`). Warns of a trading key that can withdraw. Exits 1 when a key did not pass. |
| `credentials remove [-yes] ID` | Asks, then forgets a stored account and its key (`DELETE /v1/account/credentials/{id}`). Its stored ledger rows and equity snapshots are deleted with it. |
| `accounts list` | The accounts at the venues that your keys belong to: kind, master account, each key's permissions, and what can be done with the account or why not (`GET /v1/account/venue-accounts`) ([Accounts and wallets](#accounts-and-wallets)). |
| `accounts set [-label L] [-kind K] [-master ID] [-venue-name N] ID` | Names an account, or says what its venue does not state, such as the name it is moved by (`PUT /v1/account/venue-accounts/{id}`). |
| `accounts keys add -exchange E -title T [-master-of ID] [-secrets-stdin]` | Stores a key that can only read (`POST /v1/account/venue-keys`), for Binance, Bybit and OKX. Refused when it can do more. |
| `accounts keys remove [-yes] KEY_ID` | Asks, then forgets a read-only key (`DELETE /v1/account/venue-keys/{id}`). |
| `accounts transfer-keys add -account ID -title T [-secrets-stdin]` | Stores the key that may move money of an account (`POST /v1/account/transfer-keys`), sealed to the server's wallet-manager ([Moves Gembo sends](#moves-gembo-sends)). |
| `accounts transfer-keys remove [-yes] KEY_ID` | Asks, then forgets a transfer key (`DELETE /v1/account/transfer-keys/{id}`). |
| `wallets` | What every wallet of every account holds, and the sum per coin (`GET /v1/wallets`). A wallet that could not be read is unknown, never zero, and makes it exit 1. |
| `wallets history [-account ID] [-kind K] [-coin C] [-from DAY] [-to DAY] [-limit N]` | Every move of money and each day's trading on each account, and what was not read (`GET /v1/wallets/activity`) ([Activity](#activity)). |
| `wallets purpose ID TEXT`, `wallets purpose ID -clear` | Says what a move was for, or removes it (`PUT /v1/wallets/activity/{id}/purpose`). |
| `wallets networks [COIN]` | Every route of a coin (by default USDT and USDC) between Binance, Bybit and OKX: open or why not, fee and minimum (`GET /v1/wallets/networks`). |
| `wallets addresses [COIN]` | Each account's deposit addresses, by verified network (`GET /v1/wallets/addresses`). |
| `wallets move -from A[:WALLET] -to A[:WALLET] -coin C -amount N [-purpose TEXT] [-origin O] [-yes] [-wait]` | Has Gembo move a coin inside one venue: shows every call and whose key makes it, asks, then records the confirmation (`GET /v1/moves/plan`, `POST /v1/moves`). **Moves real money** ([Moves Gembo sends](#moves-gembo-sends)). |
| `wallets limits` | What your moves are held to, what was used today, and whether the server sends (`GET /v1/move-limits`). |
| `wallets limits set -coin C -per-move N -per-day N -per-account-day N -in-transit N` | Sets your limits of a coin (`PUT /v1/move-limits/{coin}`). |
| `wallets limits clear -coin C` | Removes them: none of the coin is then moved (`DELETE /v1/move-limits/{coin}`). |
| `wallets pause`, `wallets resume` | Holds your moves, or lets them go on (`POST` and `DELETE /v1/moves/pause`). |
| `transfers plan -from A[:WALLET] -to A[:WALLET] -coin C -amount N [-network NAME]` | How to make a move by hand: network, fee, each step, and what every account holds after it against what its positions need (`GET /v1/transfers/plan`). Sends nothing. Exits 1 when it cannot be planned ([Moving money by hand](#moving-money-by-hand)). |
| `transfers track -from ... -to ... -coin C -amount N [-network NAME] [-purpose TEXT] [-origin O]` | Follows a move you are making until it arrives (`POST /v1/transfers`). Sends nothing. |
| `transfers list [-all]` | The moves that are followed, and those ended in the last day (`GET /v1/transfers`). |
| `transfers show ID` | One move: its steps, the fee and time planned and seen, and the venues' records of it (`GET /v1/transfers/{id}`). |
| `transfers match ID RECORD...` | Says which record is a move's, when more than one fits (`POST /v1/transfers/{id}/match`). |
| `transfers confirm ID` | Says that a move arrived, where no venue lists an arrival (`POST /v1/transfers/{id}/confirm`). |
| `transfers cancel ID` | Stops following a move (`POST /v1/transfers/{id}/cancel`). Nothing changes at a venue. A move Gembo sends is cancelled only when nothing of it is on its way. |
| `transfers continue [-yes] [-wait] ID` | Confirms again what is left of a move Gembo sends that stopped (`POST /v1/moves/{id}/continue`). |
| `transfers stop ID` | Sends nothing more of a move (`POST /v1/moves/{id}/stop`). |
| `transfers resolve ID -step N -sent\|-not-sent [-yes]` | Says what became of a call whose outcome is not known (`POST /v1/moves/{id}/resolve`). |
| `rebalance [-coin C]` | How far each venue has drifted from its share of a coin, and the moves that would fix it (`GET /v1/rebalance`). Exits 1 when something is not known ([Rebalance](#rebalance)). |
| `rebalance set -coin C -target VENUE=PCT... [-buffer N] [-buffer-pct P] [-drift-pct P] [-drift-amount N]` | A coin's share per venue (`PUT /v1/rebalance/settings/{coin}`). |
| `rebalance clear -coin C` | Forgets a coin's targets (`DELETE /v1/rebalance/settings/{coin}`). |
| `balances [-exchange E] [-all] [-stale-after 2m] [-watch]` | What each account holds per currency, and how old each reading is (`GET /v1/balances`). Marks a reading older than `-stale-after` and exits 1 ([Balances](#balances)). |
| `exchanges` | The exchanges the API serves market data for (`GET /v1/exchanges`). |
| `markets [-symbol TEXT] [-limit N] EXCHANGE [SYMBOL]` | An exchange's contracts, or one in full: contract size, order limits, trading status and fees (`GET /v1/exchanges/{exchange}/markets`, `.../markets/{symbol}`) ([Market data](#market-data)). |
| `tickers [-symbol TEXT] [-limit N] [-watch] [EXCHANGE [SYMBOL]]` | Bid, ask, last price and each quote's age: of every exchange, of one, or of one contract (`GET /v1/tickers`, `GET /v1/exchanges/{exchange}/tickers`, `.../tickers/{symbol}`). |
| `funding-rates [-symbol TEXT] [-limit N] [-watch] EXCHANGE [SYMBOL]` | Funding rates with interval, next funding time, mark and index price, and each reading's age (`GET /v1/exchanges/{exchange}/funding-rates`, `.../funding-rates/{symbol}`). |
| `opportunities funding [-watch] [flags]` | The funding-rate opportunities, highest APR first, with what each pair actually paid, both legs' prices, rates, fees and quote ages, and the `positions open` command that enters each (`GET /v1/arbitrage/funding`) ([Opportunities](#opportunities)). |
| `opportunities spread [-watch] [flags]` | The price-spread opportunities, highest net spread first (`GET /v1/arbitrage/spread`). |
| `opportunities simulate funding -symbol S -long A -short B -size N [flags]` | What a funding position of that size would make over a hold (`POST /v1/arbitrage/funding/simulate`). Sends no order and creates nothing ([What a trade would make](#what-a-trade-would-make)). |
| `opportunities simulate spread -symbol S -buy A -sell B -size USD -target-spread PCT` | What a spread trade would make if its spread narrowed to the target (`POST /v1/arbitrage/spread/simulate`). Sends no order and creates nothing. |
| `positions preflight` | Checks an open against both venues' limits (`POST /v1/positions/preflight-open`), and warns of a net funding charge due within 2 hours, which keeps nothing from opening. Sends and creates nothing. Exits 1 when it cannot open. |
| `positions open [REF]` | Looks up the two accounts, runs the preflight, shows it with the edge being bought and whether the order guard's mode, a platform halt or your own pause would stop it, asks, then creates the position (`POST /v1/deals` with `"enter": "now"`). Creates nothing when the guard would refuse it, `position-manager` is not listening, the edge is below `-min-net-apr` or `-min-net-spread`, or its quotes are older than `-max-offer-age` ([Open](#open)). |
| `positions list [-watch]` | Lists positions: `-status open,closing`, `-symbol`. Says how long each `closing` one has been so, and how far each leg is from liquidation; `-sort risk` puts the nearest first ([Distance to liquidation](#distance-to-liquidation)). |
| `positions show [-watch] ID` | One position and its orders, as Gembo stores them, with how long it has been `closing`, each leg the venue liquidated or auto-deleveraged (`venue took`, [Liquidations](#liquidations)), and its margin transfers ([Adding margin](#adding-margin)) For an open funding position, its next payments and what leaving comes to ([Leaving](#leaving-a-funding-position)). |
| `positions close ID` | Asks `position-manager` to close a position. |
| `positions funding ID` | Each funding payment recorded for a position (`GET /v1/positions/{id}/funding`): when, leg, exchange, rate and amount, and the sums ([Funding payments](#funding-payments)). |
| `positions wait ID [-for closed] [-timeout 5m]` | Waits until a position is `closed`, or `open` or `failed` with `-for`. Sends nothing. |
| `positions increase ID QTY [-wait 5m]`, `positions reduce ID QTY [-wait 5m]` | Asks, then asks `position-manager` to change both legs of an open position by `QTY` in the base asset (`POST /v1/positions/{id}/size`) ([Changing the size](#changing-the-size)). |
| `positions add-margin ID -leg long\|short AMOUNT\|-to-distance PCT [-wait 5m] [-after-unknown TRANSFER]` | Asks, then asks `position-manager` to add isolated margin, `AMOUNT` in the coin the leg settles in (USDT; USDC on Hyperliquid), to one leg (`POST /v1/positions/{id}/margin`) ([Adding margin](#adding-margin)). |
| `positions auto-margin ID [on [-trigger PCT] [-target PCT] [-now] [-after-unknown TRANSFER] [-yes] \| off]` | Shows whether margin is added by itself to the position's legs; `on` asks and switches it on, `off` switches it off (`GET`/`PUT`/`DELETE /v1/positions/{id}/margin/auto`) ([Adding margin by itself](#adding-margin-by-itself)). |
| `positions margin-close ID [on [-trigger PCT] [-now] [-yes] \| off]` | Shows whether both legs are closed by themselves before one is liquidated; `on` asks and switches it on, `off` switches it off (`GET`/`PUT`/`DELETE /v1/positions/{id}/margin/close`) ([Closing before a liquidation](#closing-before-a-liquidation)). |
| `positions delete [-yes] ID` | Asks, then removes a `pending` position, one that never opened (`DELETE /v1/positions/{id}`). Sends no order and closes nothing: a position that has traded is ended with `positions close`. The API refuses any other status, and the command exits 1. |
| `deals enter [REF]` | The same command as `positions open`, under the name of the deal it makes: same flags, checks, question and result ([Open](#open)). |
| `deals arm [REF]` | Asks, then stores a deal that `position-manager` opens **by itself, with real orders**, once its conditions are met and before it expires (`POST /v1/deals` with `"enter": "when"`). With `-enter` it is entered, and exited, by rules on funding and spread in chunks. Sends no order ([Armed entry](#armed-entry), [Entry and exit by rules](#entry-and-exit-by-rules)). |
| `rules list [-all]` | The entry and exit orders that run by rules, and with `-all` the ended ones (`GET /v1/work-orders`) ([Entry and exit by rules](#entry-and-exit-by-rules)). |
| `rules show [-watch] ID` | One of them (`GET /v1/work-orders/{id}`): its rules, what it has filled, what each condition reads now against its limit, what holds it and how long it has left. |
| `rules add POSITION_ID -exit RULE -max-hold D -at-max-hold close\|keep` | Asks, then gives an open position rules that `position-manager` closes it by, **with real orders** (`POST /v1/work-orders`). |
| `rules change ID [flags]` | Asks, then replaces a running order's rules or their terms (`PUT /v1/work-orders/{id}`). Sends no order. |
| `rules cancel [-yes] [-side entry\|exit\|all] ID` | Asks, then cancels a work order, or its entry or exit rules (`DELETE /v1/work-orders/{id}`). Sends no order. |
| `deals cancel [-yes] ID` | Asks, then cancels a deal that has not entered, a `proposed` or `armed` one (`POST /v1/deals/{id}/cancel`). Sends no order. A deal that has a position is ended through the position, and the API refuses it here. |
| `deals list [-state S] [-strategy S] [-from DAY] [-to DAY]` | Lists deals, newest first (`GET /v1/deals`): the edge the offer showed, the stored net P&L, the net that offer promised for what was filled, the share of it captured, and why there is none ([Deals](#deals)). |
| `deals show ID [-orders]` | One deal by phase (`GET /v1/deals/{id}`): offer, entry, held, funding, exit and result, what is missing, the orders by client order ID and each event with who did it; `ID` is a deal or a position ID. `-orders` also reads the position's orders and venue fills. |
| `deals report [-from DAY] [-to DAY] [-by B] [-strategy S]` | Expected against realized over many deals (`GET /v1/deals/report`), grouped by `venue`, `strategy`, `close_reason`, `actor`, `apr_band` or `top_usd_band`, and every deal the edge figures leave out, with why. |
| `pnl show ID [-fills]` | One position's realized net P&L (`GET /v1/positions/{id}/pnl`): price P&L, funding and fees, per leg, beside what the opportunity snapshot expected. `-fills` lists the venue fills it was computed from. Exits 1 when the report is incomplete. |
| `pnl summary [-from DAY] [-to DAY] [-by close-reason\|venue]` | Realized net P&L by UTC day, venue and strategy (`GET /v1/pnl/summary`); a day is like `2026-12-01`, both ends included. `-by close-reason` shows it by why each position closed and how long positions were held; `-by venue` shows it by venue, with how the opening fills compared with the offers' quotes and spreads. Exits 1 when it leaves a position out or holds one that is incomplete. |
| `pnl recompute` | Computes every stored P&L again from the stored fills and funding payments (`POST /v1/pnl/recompute`). Asks no venue. |
| `pnl reconcile ID [-entries]` | One position's P&L against what each venue's own ledger says (`GET /v1/positions/{id}/reconciliation`): price P&L, funding and fees per leg, and the net, each with the tolerance. `-entries` lists the ledger rows matched to it. Exits 1 unless the ledgers agree and could be judged. |
| `pnl equity [-from DAY] [-to DAY] [-entries]` | Each account's equity change over a period against the net P&L of Gembo's positions on it, with what was deposited, withdrawn or transferred, and what no position owns, taken out (`GET /v1/pnl/reconciliation`); and the positions closed in the period that do not match their ledger. With no days, the last 7. Exits 1 unless everything agrees and could be judged. |
| `guard [-watch]` | Whether `position-manager` is listening now, then the order guard as it published it when it started: mode, automatic paths and each cap. Then whether the platform is halted, with what users are told of it, and whether you paused your own trading (`GET /v1/order-guard`). |
| `guard totals [-watch]` | Staff only, at the admin API. What is in use of the caps, counted over all users: open positions, notional on each venue and today's realized loss (`GET /v1/order-guard`). |
| `halt [-kind incident\|maintenance] [-message TEXT] [-back TIME\|WAIT] [-note TEXT] [-yes]` | Staff only, at the admin API ([The platform halt](#the-platform-halt-staff)). Sets the kill switch for every user: nothing that opens or increases exposure is sent. A close is never held back. Asks once (`POST /v1/order-guard/halt`). |
| `halt change [-message TEXT] [-back TIME\|WAIT\|none] [-note TEXT] [-notify]` | Staff only. Changes the halt that holds; `-notify` tells every user again (`PATCH /v1/order-guard/halt`). |
| `halt show` | Staff only. The halt that holds, its note, and what of all users can open once it ends (`GET /v1/order-guard/halt`). |
| `halt history [-limit 20]` | Staff only. Every earlier halt, with who started and ended it (`GET /v1/order-guard/halts`). |
| `resume [-yes]` | Staff only. Says how many waiting trades and entries by rules can then open, asks, and ends the halt (`POST /v1/order-guard/resume`). Whether anything is then sent still depends on the mode, the caps and the switch of each automatic path (`guard`). |
| `trading status` | Whether you paused your own trading, and how many waiting trades and entries by rules can open once you resume (`GET /v1/trading/pause`) ([Pausing your own trading](#pausing-your-own-trading)). |
| `trading pause` | Pauses your own trading: nothing that opens or adds to your positions is sent (`POST /v1/trading/pause`). |
| `trading resume` | Ends your pause (`DELETE /v1/trading/pause`). |
| `flatten [-stale-after 5m] [-wait 5m]` | Cancels every deal that waits to enter, naming it, then asks for every open or partially open position to be closed. |
| `notifications list [-unread] [-severity S] [-limit N] [-before NUMBER] [-watch]` | The inbox, newest first (`GET /v1/notifications`): what happened to your positions, what is unread, and a warning, with exit 1, when the notifier has not been seen. |
| `notifications show ID` | One notification (`GET /v1/notifications/{id}`): its text, the position and deal it is about, the figures, the venue's or Gembo's error behind it, which never leaves the inbox, and how its delivery to each channel went. |
| `notifications read ID...\|-all` | Marks notifications read (`POST /v1/notifications/read`). Marks none when one ID is not yours. |
| `notifications channels list` | Where notifications are pushed besides the inbox (`GET /v1/notification-destinations`): what each takes, what waits to be sent, what was given up in the last day and why the last attempt failed ([Channels](#channels)). |
| `notifications channels add webhook -name NAME [-severity S] [-topics T,T] [-minimal] [-url-stdin]` | Adds a webhook (`POST /v1/notification-destinations`). The URL is asked for without echo, or read from standard input, never taken from a flag. Prints the signing secret once. |
| `notifications channels update [-name N] [-enable] [-disable] [-severity S] [-topics T] [-minimal] [-new-url] [-url-stdin] [-rotate-secret] ID` | Changes a channel, switches it off or on, replaces its URL or signing secret (`PUT /v1/notification-destinations/{id}`). |
| `notifications channels test [-wait D] ID` | Sends one channel a test and waits to say whether the receiver took it (`POST /v1/notification-destinations/{id}/test`). |
| `notifications channels remove [-yes] ID` | Asks, then removes a channel (`DELETE /v1/notification-destinations/{id}`). |
| `notifications liquidation-warnings [-warn PCT] [-urgent PCT]` | Shows the distances to liquidation at which a leg is told about (`GET /v1/liquidation-warnings`); with `-warn` or `-urgent`, sets them (`PUT /v1/liquidation-warnings`) ([Liquidation warnings](#liquidation-warnings)). |
| `notifications rule-warnings [-funding PCT\|off] [-spread PCT\|off]` | Shows how near its limit an entry or exit rule must be to be told as close (`GET /v1/rule-warnings`); with `-funding` or `-spread`, sets the distances (`PUT /v1/rule-warnings`) ([Messages of an entry or exit by rules](#messages-of-an-entry-or-exit-by-rules)). |
| `health` | Whether the API answers (`GET /v1/health`), and how much funding history is stored for each venue. Needs no sign-in. Exits 1 when the API does not answer, whatever else it says ([Health and flush](#health-and-flush)). |
| `flush [-yes]` | Asks, then deletes the market data the API keeps in Redis (`DELETE /v1/flush`), and says how many keys went. |

### Accounts and wallets

```
gembo credentials check
gembo accounts list
gembo wallets
gembo wallets history -from 2026-12-01
gembo wallets networks USDT
```

They show; none of them moves money (issue #374). `account-data-collector` reads
Bybit, Binance, OKX, Aster and Hyperliquid: balances every minute, movements
every 5, networks every 10, addresses every 30, and each key every hour.

- **An account is not its key.** The venue says whose a key is, and the account
  stays the same when the key is replaced. A key of another account is refused in
  place of a stored one, because positions and the ledger refer to that account.
  Where a venue cannot tell, `-same-account` says that you are sure; it never
  overrides what the venue does say. Two keys of one account count once.
- **A read-only key** shows an account without being able to trade, and nothing
  that sends an order can use it. Bybit shows withdrawals and a sub-account's
  addresses only to the master account's key: add one with `-master-of`.
- **Unknown is not zero.** A wallet that could not be read, or was read more than
  3 minutes ago, is in no total and is named. A fee the venue does not state is
  `unknown`.
- **Networks.** Only a network known by its name and by its token contract at both
  venues is a route. An address that says `NOT VERIFIED` is not one to send to.
- WhiteBIT's wallets are not read yet: `wallets` names them as unknown.

### Activity

`wallets history` is one list of everything that changed the accounts' balances
(issue #344), the last 30 days unless `-from` says otherwise.

- **Moves** are what the venues list: deposits, withdrawals, transfers between an
  account's own wallets and between accounts, whoever made them. `MADE` says
  where a move came from: "on the exchange", unless it is a step of a transfer,
  one followed or one Gembo sends, whose origin it then has.
- **One transfer is one row.** A withdrawal and its deposit are joined by their
  transaction id, or, where one side states none, by the same address, amount and
  day. Where more than one fits, none is joined: each row says `undecided` and
  names the others. Hyperliquid states neither, so a move to or from it is two
  rows.
- **Trading** is realized price P&L, funding and fees from each venue's ledger,
  by account, coin and UTC day. A ledger is read for a key that positions use.
  `other` in the detail is a balance change that no listed move explains.
- **VALUE USD** counts USDT and USDC one to one, and is `unknown` for any other
  coin: Gembo keeps no price of the past.
- `wallets purpose ID "margin for the hedge"` records what a move was for.
- Below the list is what was not read, by account and period: rows may be missing
  there. Movements are read at most 29 days back from when an account was added.
- A move that is followed (below) names its transfer, and `MADE` says why it was
  made.

### Moving money by hand

```
gembo transfers plan -from BINANCE_ID -to BYBIT_ID -coin USDT -amount 500
gembo transfers track -from BINANCE_ID -to BYBIT_ID -coin USDT -amount 500 -purpose "margin"
gembo transfers list
```

These commands send nothing (issue #382): a plan lists the steps, you make them at
the venues, and Gembo follows the move in what the venues list. `ACCOUNT` is the id
of an account (`accounts list`), or `ID:funding`, `ID:spot` or `ID:trading`.

- **A plan** names the network (the cheapest open one that is verified, unless
  `-network` says), its fee, what arrives, the deposit address where Gembo has
  read it, and what each account holds after the move against what its positions,
  armed deals and entry orders need. A balance that is not known, a wallet read
  too long ago, or no verified network gives no plan, and says why. A coin that
  no venue's address was read for is read within half an hour after it was first
  planned.
- **Tracking** takes a venue's record of up to 30 minutes before the move was
  declared. A move nothing is seen of in 7 days is no longer followed.
- **A record that fits more than one move, or more than one record that fits a
  move, is taken by none**: `transfers show` lists them, and `transfers match`
  says which.
- Where no venue lists an arrival (a wallet's withdrawal to your main wallet),
  `transfers confirm` says that it arrived, on your word, and is shown so.

### Moves Gembo sends

```
gembo accounts transfer-keys add -account BYBIT_ID -title "moves"
gembo wallets limits set -coin USDT -per-move 500 -per-day 2000 -per-account-day 1000 -in-transit 1000
gembo wallets move -from BYBIT_ID:funding -to BYBIT_ID:trading -coin USDT -amount 100 -wait
```

Gembo moves money between wallets, and between a master account and its
sub-accounts, inside Binance, Bybit and OKX (issue #384). **This moves real
money.** Nothing leaves a venue.

- **A move is sent only when** the server's transfer guard is `live` with
  internal moves on (`wallets limits` says), your user may move money, the coin
  has your limits and the server's ceiling, and each account that sends has a
  transfer key. The server's kill switch and `wallets pause` hold it back.
- **A transfer key** is a key of its own that can move funds and cannot withdraw
  nor, at Binance and Bybit, trade. Restrict it to the server's address. The
  server seals it so that only its wallet-manager can open it.
- **Binance** names a sub-account by its email and **OKX** by its name: give it
  with `accounts set -venue-name`. Binance moves between accounts with the master
  account's key; Bybit and OKX also let a sub-account's own key send to the
  master.
- **A confirmation lasts 15 minutes.** A move between two sub-accounts is two
  calls, through the master account. One that stopped says where the money is;
  `transfers continue` sends what is left.
- **A call whose outcome is not known is never sent again by itself.** Look at
  the venue, then `transfers resolve`: `-not-sent` of a call that was made moves
  the money twice.

### Rebalance

```
gembo rebalance set -coin USDT -target binance=40 -target bybit=40 -target okx=20 -buffer-pct 20
gembo rebalance
```

A venue's target is its share of what the venues you named hold of the coin,
but never below what it needs: the margin of its positions, armed deals and
entry orders, with the buffer (the larger of `-buffer` and `-buffer-pct` of the
margin). A venue has drifted when its gap is over `-drift-pct` of the total
(default 10) **and** over `-drift-amount` (default 100 for USDT and USDC, none for
other coins), and one that is short of its need has drifted whatever they are.
Each suggested move comes with its network and fee, and takes no more than the
source can let out without going below its own need. Money a followed transfer is
bringing counts where it goes. Nothing is suggested for a coin when a targeted
venue's wallet or need is not known.

### The platform halt (staff)

Halting and resuming the whole platform are staff's (issue #398), through the
admin API ([The admin API](#the-admin-api)). A user is staff when
`users.is_staff` is set, which is off until given: `create-user -staff`, or in
the database. The admin API reads it on each request, so taking it away ends
what that user may do at once.

```sql
UPDATE users SET is_staff = true WHERE email = 'someone@example.com';
```

A halt has a **kind** (`incident`, the default, or `maintenance`), a **message**
that every user is told (the suggested text of the kind when none is given), a
time trading is **expected back** and a **note** that staff alone see. `halt`
asks once, with the message; `-yes` does not ask. A halt the order guard makes
by itself, on the daily loss cap, tells users a general message and keeps the
figures in the note. Halting while halted changes nothing: `halt change` changes
it, and `-notify` tells users again. Every halt is kept (`halt history`).

A user reads of a halt its kind, message, since when and until when, never the
note or who halted (`guard`). What the caps are held against, over all users, is
staff's (`guard totals`), and a refusal by such a cap names it and quotes no
figure.

`resume` first says how many waiting trades and entries by rules can open, over
all users, and asks. `halt` and `resume` never mean anything else: a user who
wants only their own trading to stop uses `trading pause`.

### Pausing your own trading

`trading pause` stops what opens or adds to **your** positions, and touches
nobody else: an open, each later part of an open in portions, an increase, an
armed deal, an entry by rules, and `position-manager` putting a leg back. The API
refuses an open, an arm and an increase at once (`trading_paused`), and
`preflight` says so. Closing, reducing, stop-losses, exit rules and added margin
go on. An order already sent can still fill.

Waiting trades and entries are held, not cancelled: they still expire, and can
open after `trading resume`, which is why `trading status` counts them. Your
pause is apart from the platform halt, which holds every user, and neither
`resume` nor `trading resume` ends the other's.

Any signed-in user may pause and resume their own trading. From a browser
session, resuming needs the server's browser order switch; pausing always works.

### Is position-manager running

`guard` says `listening for requests`, `NOT LISTENING` (stopped, or still
starting: opens and closes are refused) or `unknown` (Redis could not say). It
is read from Redis at that moment, so a process that is hung but still connected
reads as listening.

Not here yet: the environment commands (`gembo env`, M3), and the P&L
reconciliation with each venue's ledger (issues #70 and #74), which the API does
not serve yet.

### Deals

```
gembo deals list -state closed -from 2026-12-01
gembo deals show -orders POSITION_ID
gembo deals report -from 2026-12-01 -to 2026-12-31 -by apr_band
gembo -json deals show DEAL_ID
```

Every position has a deal (issue #210), named on `positions show` and on the
position in `-json`. It holds the offer that was accepted and the request that
accepted it, and an append-only timeline of what was asked and what happened:
who asked for a close and what the market showed, a portion the guard, the venue
limits or the max impact kept from being sent, an automatic order held while a
position feed was not current, a rollback, an order whose result was unknown.
Venue facts (orders, fills, funding) are not copied into it: `deals show` names
the orders by client order ID, and `-orders` reads them and the fills. A deleted
`pending` position leaves its deal as `cancelled`. Positions from before deals
have a `legacy` deal with what their row held, and derived events.

A deal is entered at once with `deals enter`, which is `positions open`, or
later with `deals arm` ([Armed entry](#armed-entry)). The states `armed`
(waiting to be entered) and `expired` are of deals that have no position: they
can be listed and, the first, cancelled with `deals cancel`. `proposed` is
reserved: nothing makes one yet.

**A refused open is a deal too** (issue #215), so that "why didn't I enter" has
an answer. It is `failed`, ended `refused`, with the offer as it was read at the
time and a `not_sent` event that names the check:

- The API refuses the create of `deals enter` (`POST /v1/deals`) for the size
  (`order_size_rejected`, `market_data_unavailable`), the books (`depth_limit`,
  `depth_unavailable`), a spread target or stop-loss (`spread_threshold_met`,
  `spread_quotes_unusable`) or a bound on the offer (`edge_below_minimum`,
  `offer_stale`, `offer_gone`, `offer_unavailable`). Such a deal has no
  position. A request that is wrong in itself keeps nothing.
- `position-manager` does not send the open of a position that was created: the
  order guard (a platform halt, your pause, its mode or caps), the max impact, a venue limit, or
  the price range of a stepped open's first portion. The position is `failed`
  and its deal `refused`.

The API keeps the same refusal (trade, check, size and bounds) once a UTC day,
and at most 50 refused deals a day; past that the refusal is only returned.
`POST /v1/positions` keeps nothing it refuses. `deals list -state failed` and
`deals show` show refused deals; `deals report` counts them in `DEALS` and in
`ENDED BY refused`, names each with why, and puts them in no other figure.

**What `gembo` holds back itself is not recorded.** `positions open` and `deals
enter` send no create when the preflight refuses (the size, or the books with
`-max-impact`), when the guard would refuse, or when the edge they read is below
`-min-net-apr` or `-min-net-spread`. A refused deal is left by what only the API
checks (`-max-offer-age`, a spread threshold), by what changed between those
checks and the request, and by `position-manager`.

Nothing in `list`, `show` or `report` is estimated: a figure that what is stored
does not give is shown as `-`, with the reason. The stored P&L is read, not
computed again, and counts only when it is complete and of the position's present
status (`pnl recompute` stores it again). The rules of each figure are:

- **Expected net**, of a closed deal. Funding: the offer's rates held constant at
  each settlement held, less its taker fees on what was filled, plus its price
  difference on the quantity both legs opened with. Spread: its spread less the
  position's target, on that quantity, less the fees; with no target there was no
  promise.
- **Edge captured**: net over expected net, when expected net is above zero.
- **Paid-7d baseline**: what the pair had paid in the 7 days before the offer,
  held over the same settlements. It shows whether the offered rate was
  optimistic, whatever the execution did.
- **Entry slippage**: each leg's average opening fill against the offer's quote,
  in basis points; positive is worse.
- **Exit quality**: the exit spread the closing fills gave less the one quoted
  when the close was asked for, in percentage points; positive cost more. Not
  known when a leg was reduced before the close.

A report places a deal in the UTC day it was created. Its bands are fixed: net
APR `<10`, `10-25`, `25-50`, `50-100`, `>=100` %, and top of book `<1k`,
`1k-10k`, `>=10k` USD. Grouped by `venue`, a deal is in the group of each of its
two venues with its whole result, so the groups do not add up to the total.
`-json` prints everything; for `show`, every payload and both offers in full,
where the table cuts a long one.

A deal that ran by rules ([Entry and exit by rules](#entry-and-exit-by-rules))
also says, in `show` and in `report`, which rule fired on each side, the spread
it got against the spread when armed, the funding APR when armed, at the first
fill and at the end, the funding received, how long it waited and lasted, its
chunks and how it ended. A figure that is not known is shown as `—` and named
with why.

### Armed entry

```
gembo deals arm -symbol BTC/USDT:USDT -long bybit -short okx -size 0.002 -min-net-apr 25 -max-impact 0.2 -expires-in 4h
gembo deals arm AE9AV2 -size-type price -size 200 -min-net-apr 25 -min-top-usd 5000 -max-impact 0.2 -expires-in 4h
gembo deals list -state armed
gembo deals show DEAL_ID
gembo deals cancel DEAL_ID
```

An armed deal waits for its offer, and `position-manager` opens it with **real
orders, with nobody asking** (issue #216). It is an automatic path of the order
guard, `armed_entry`, and **off unless the operator of `position-manager`
switches it on** (`ORDER_GUARD_ARMED_ENTRY=true`). `guard` shows the switch, and
`deals arm` says when it is off.

**What it takes.** The open as `positions open` describes it (its size is held to
both venues' limits when armed), and:

| Flag | |
|---|---|
| `-min-net-apr`, or `-min-net-spread` for a spread position | **Required.** The edge after fees to wait for. |
| `-max-impact` | **Required.** Both books are read before each order, and an open over it is not sent. |
| `-expires-in` or `-expires-at` | **Required.** At most 24 hours from now. |
| `-min-top-usd` | Also wait until this much can be traded at the quoted prices. |
| `-max-offer-age` | Wait for quotes at most this old. Quotes older than `position-manager`'s limit (10 s unless configured) are never acted on. |

At most 10 deals of a user wait at once.

**When it opens.** `position-manager` looks every 2 seconds, and reads the
opportunity itself: what you were shown when arming is not used. It opens when
all of this holds:

- the opportunity is listed in this direction, its quotes are fresh and its edge
  and top of book meet the deal;
- both legs' position feeds are current;
- both credentials can still be used;
- a spread position's target and stop-loss are not already met;
- the size passes both venues' limits, and a stepped open's price range holds;
- the order guard would approve it: mode `live`, no platform halt, your trading
  not paused, the switch on, every cap set and room under each;
- both books fill the first order within `-max-impact`.

While only the offer is short of the deal nothing is written: that is what it
waits for. When the offer is met and something else holds it, `deals show` says
what, once: a `not_sent` event (the guard, the books, the limits, a spread
threshold, a credential) or `feed_held`. The deal stays `armed` and is tried
again. In `dry_run` it never opens, and its `not_sent` event says what would have
been sent.

**What it does then.** The deal gets its position and is opened as any position
is: the guard approves both legs before the first order, both books are read
again before each order, and the fills and P&L are recorded. The deal holds the
offer it acted on, and its events `armed`, `triggered` and the open's are under
the actor `strategy`. A stepped open also checks the offer and the feeds before
each portion, and stops with `stop_reason` `conditions` when either no longer
holds; what is already open stays, and you close it as usual. A spread
position's target, stop-loss and max hold are the spread monitor's from then on;
a funding position is closed by you, or by the automatic paths that close any.

**It enters once.** A deal that was claimed is never armed or sent again: if
`position-manager` stops between the two, the next start fails the position
with nothing sent. An open that fails ends the deal as any failed open does. Arm
a new one to try again.

**What stops it.** `deals cancel` ends it. It expires at its time and is then
`expired`. The kill switch, the mode and the switch keep it from opening and
cancel nothing: it opens when they allow, if it has not expired. Nothing about
an armed deal holds back a close.

`deals arm` asks before it arms (`-yes` for a script), and `-json` prints
`{"preflight": ..., "opportunity": ..., "deal": ...}`. Arming only stores the
deal, so it does not need `position-manager` to be running; nothing is evaluated
until it is.

### P&L

```
gembo pnl show POSITION_ID -fills
gembo pnl summary -from 2026-12-01 -to 2026-12-09
gembo pnl summary -by close-reason
gembo pnl summary -by venue -from 2026-12-01
gembo pnl recompute
gembo pnl reconcile POSITION_ID -entries
gembo pnl equity -from 2026-12-03 -to 2026-12-09
```

What the API computed from the venues' own trades and funding payments (issue
#69), printed as it is: price P&L + funding - fees = net, in the settle
currency, realized only (the unrealized P&L is not part of it). Nothing is
estimated. A report that misses something, such as a fill the venue did not
return or a fee in a currency with no recorded price, says so (`complete  NO`
and the issues), and the command exits 1 after printing all of it, so that a
script does not take its net for the whole answer. `pnl summary` does the same
for a position it counts that is incomplete, and for a closed position that has
no stored P&L, which it counts nowhere. `pnl recompute` exits 0 and lists the
positions that are still incomplete.

`pnl show` also prints, beside what was filled, what the offer taken at open
promised: the entry spread, slippage per leg (positive is worse than the quote),
funding and fees. A position with no offer says so. For a position opened with
[`-max-impact`](#max-impact) it also prints, per leg, the best price in the book
right before each order, the average fill that book predicted for its size, and
what filled, each weighted by what the orders filled.

`pnl recompute` stores a new report per position from what is stored. It reads
no venue and sends no order, so it asks nothing first. Fills themselves are
collected by `position-manager`.

#### By close reason and by venue

`pnl summary` adds up, besides the P&L, what the same stored reports and positions
say (issue #208). The default output is the P&L by day, venue and strategy; a `-by`
shows one breakdown with the figures that go with it, and `-json` always has all
of them. Nothing is estimated and nothing is stored for it.

- `-by close-reason`: the P&L by why each position closed (`normal`, `auto_close`,
  `liquidated`, `target_reached`, `stop_loss`, `timeout`, `close_failed`; `(none)`
  for one that has no reason, such as one still held; `liquidated` is below,
  [Liquidations](#liquidations)), and how long the closed
  positions were held, from opening to closing: the mean, median, shortest and
  longest, for all of them and for each close reason. A position is placed in the
  day it **closed**.
- `-by venue`: the P&L by venue; the **entry slippage** of each venue, how the
  average fill of the opening orders compared with the quote of the offer that
  opened the position, in basis points, positive worse than the quote, each leg
  weighted by what its quote was worth (the base quantity it opened with times
  the quoted price), so that the figure is the cost of the fills against the
  quotes over the value of the quotes; and the **entry spread**, the spread the
  offer showed beside the spread the fills gave, in percent, the mean over the
  positions of each strategy. A position is placed in the day it **opened**.
  Weighting by base quantity alone would count a symbol by how cheap it is, so
  it is not used.

A position that cannot be compared is not counted, and the command names it with
the reason (`Left out of the entry figures` and `Left out of the hold time`),
because nothing is estimated in its place: a position whose P&L is incomplete (it
is in `pnl show`), one with no offer to compare with (made before the offer was
kept, or the offer was gone), one that never finished opening, and a report stored
before base quantities were kept, which `pnl recompute` stores again. That is not
a failure of the summary, whose sums still count the position, so the command
exits 0; a position the summary counts that is incomplete, or a closed one with
no stored P&L, still makes it exit 1.

#### Against the venues' ledgers

`pnl reconcile` and `pnl equity` compare that P&L with what each venue says it
charged and paid (issue #70): Bybit's transaction log, Binance's income history
and OKX's bills, which `position-manager` reads for every account a recent or
open position used. Both read what is stored and ask no venue.

- `pnl reconcile` matches the ledger's rows to the position by trade ID, then
  order ID, and funding rows by account, market and the time the leg held its
  contract, and prints the two sums side by side, per leg: price P&L, funding,
  fees and net. A row that belongs to no position (a transfer, a fee of an order
  Gembo did not send) belongs to none and is not counted against it. A fee
  paid in another currency than the net is in (BNB on Binance) is compared in
  that currency and is not in the net; the command says so in a `note`.
- `pnl equity` takes, per account, its first and last equity snapshot of the
  period at which none of Gembo's positions held exposure on it, and explains
  the change as the positions' net P&L, plus what the ledger moved that no
  position owns, plus what is left, which is unexplained.

A part is `OFF` when the two differ by more than the tolerance: the larger of
0.001 in the settle currency and 0.1% of the larger amount. The command then
exits 1. A comparison that cannot be judged says why under `issue` and exits 1
too: the position is not closed, its own P&L is incomplete, a ledger was not
read for the whole time the position was held, a fill has no row, a position was
open at a snapshot (a venue may count its unrealized P&L in the balance), or a
funding row could belong to two positions on the same account and market. Both
commands print what they have in either case; a verdict is only given when none
of these applies. Venue ledgers go back about a week, so no older position can
be compared.

### Liquidations

A leg that the venue closed by itself, a liquidation or an auto-deleveraging
(ADL), looks in the position feed like one closed by hand. `position-manager`
tells them apart from the venue's trades, a few seconds after the contracts are
gone (issue #221):

- `positions show` has a `venue took` line for the leg: which, on which venue,
  `liquidation` or `adl`, and when. `part of` means the venue took only some.
- The deal's timeline (`deals show`) has a `liquidation_detected` event for each
  order of the venue's own, with its contracts and average price.
- A leg taken whole makes the position's close reason `liquidated`, whatever
  closes the other leg: the reactor, you, or a restart's reconciliation. Until
  then the position is as it was: with `auto_close` off, the other leg stays
  open until you close it. A position that lost only part of a leg keeps the
  reason of what closed it.

The close of the other leg does not wait for this, so a `closed` position can
read `auto_close` for a few seconds first.

### Exchange keys

```
gembo credentials list
gembo credentials add -exchange bybit -title "Bybit main" -default     # asks for the key and the secret
printf '%s\n' "$KEY" "$SECRET" | gembo -api prod credentials add -exchange bybit -title "Bybit main" -secrets-stdin
```

`credentials add` stores a key for `position-manager` and `account-data-collector`
to trade and read an account with (issue #130). The exchanges are aster, binance,
bybit, gate, hyperliquid, okx and whitebit.

For **Aster** the two are wallets, not a key and its secret: the key is the
address of your main wallet (`0x` and 40 hex digits) and the secret is the
private key of an API wallet made for it at
<https://www.asterdex.com/en/api-wallet>. The API refuses the main wallet's own
private key. The account must be in one-way position mode and single-asset margin
mode, and Aster serves an account's data only after a deposit. Give the API
wallet leave to trade futures and nothing else, and allow it from the production
address only.

For **Hyperliquid** they are the same two: the main wallet's address and the
private key of an API wallet made for it at <https://app.hyperliquid.xyz/API>. An
API wallet can trade and cannot withdraw. Use one for Gembo alone, since the
venue counts the actions of each API wallet by itself, and note the date it
expires, after which every order is refused. The key can only be checked by using
it: if the wallet is not the account's, the first open fails and sends no order.

For **WhiteBIT** they are an API key and its secret. The venue has cross margin
alone and one leverage for the whole account, which it changes only while the
account holds no position and no order. `position-manager` opens there while
`whitebit` is named in its `trader.cross_margin_exchanges` setting, as it is by
default (`TRADER_CROSS_MARGIN_EXCHANGES=none` turns it off). The account must be in one-way position mode.
The key needs no permission to transfer or withdraw; without the permission to
transfer, which also lets it read transfers, the ledger holds none, so a change of
equity from money moved is not explained.

- **The secrets are typed, never kept.** The key, the secret and, for OKX only,
  the passphrase are read without echo on a terminal, or with `-secrets-stdin`
  from standard input, one per line in that order (the passphrase line only for
  OKX; a script that sends one for another exchange has it ignored). No flag or
  environment variable takes any of them, so none reaches a shell history, a
  process list or a child process, and the command writes nothing to disk. A
  message names which secret was missing and never what was read.
- **It names the API first.** Before it asks for anything it checks that there is
  a session for the API and says `Storing a bybit key on prod (https://...)`, so
  that a key does not go to the wrong API. With no session, nothing is asked.
- **The API never serves a secret back.** `credentials list` and the reply of an
  add show the key as `********` and its last four characters.
- **A running `account-data-collector` picks the key up within a few seconds.**
  While it is not running, `balances` stays empty and the account's position feed
  is not collected.
- Use a key that may read and trade and may not withdraw or transfer, and that
  only the production address may use. The key's own limits are set at the
  venue; `gembo` cannot check them.

```
gembo credentials update -title "Bybit hedge" ID
gembo credentials update -default=false ID
gembo credentials update -new-key ID                     # asks for the new key and secret
gembo credentials remove ID
```

`credentials update` and `remove` take an ID from `credentials list` (issue
#142).

- **An update changes only what you give it.** The API wants the title every time
  and reads a missing default flag as false, so the command reads the account
  first and sends back what you did not change. An empty key keeps the stored one.
- **A new key comes whole**: the key, its secret and, for OKX, its passphrase,
  read exactly as `credentials add` reads them. `-secrets-stdin` goes with
  `-new-key`.
- **A removal asks first**, naming the API, the exchange and the title, and
  deletes the account's stored ledger rows and equity snapshots with it. The API
  refuses to remove an account that any position refers to, a closed one too
  (`credential_in_use`); its key can still be changed. Removing a key here does
  not revoke it at the venue.
- **A new key and a removal need no restart.** `position-manager` reads the
  account each time it uses it, and `account-data-collector` reads the accounts
  every few seconds.

### Balances

```
gembo balances
gembo balances -exchange bybit -all
gembo balances -watch                  # until Ctrl-C
```

What each account holds, per credential and currency, as `account-data-collector`
last stored it (issue #131): free, used and total, and how old the reading is by
the API's clock. It is not a read of the venue made now: use it to check
collateral, and compare it with the venue's own screen.

- **A reading that is too old is marked.** The collector reads each venue every
  15 seconds, but the API keeps a stored balance until it is replaced, so when
  the collector stops, its last readings stay and grow old without anything
  expiring. A reading older than `-stale-after` (default `2m`), or with no time
  to judge it by, is marked `STALE` and the command exits 1 after printing all
  of it. A balance of zero counts too, since a stopped collector leaves those
  old as well.
- A balance of zero is hidden unless `-all`, and the count of those hidden is
  printed. `-json` prints every row the API serves.
- A removed account's balances are not listed.

### Market data

```
gembo exchanges
gembo tickers -symbol BTC                                # BTC contracts on every exchange
gembo tickers bybit BTC/USDT:USDT                        # one quote, in full
gembo funding-rates okx BTC/USDT:USDT
gembo markets gate BTC/USDT:USDT                         # contract size, order limits, trading status
gembo tickers -watch -interval 5s bybit BTC/USDT:USDT    # again every 5s (Watching, below)
```

What the opportunities are computed from, as `market-data-collector` last stored
it (issue #134). When a number in `opportunities` differs from a venue's screen,
look here: it tells a wrong reading from a wrong calculation. It reads the API
and asks no venue.

- **Every quote and rate has an age**, by the API's clock: for a ticker the time
  since the venue made the quote, for a funding rate the time since it was
  fetched. `STALE` is the API's own judgement, the one the opportunities use:
  older than 10s for a quote and 150s for a rate, unless the API is configured
  otherwise (`quote_quality`). `INVALID` is a quote that cannot be one, such as a
  bid that is not below the ask, with the reason. The command exits 0 either way:
  it showed what there is.
- **A price has a size** where the API has one: `tickers EXCHANGE SYMBOL` shows
  how much of the base asset rests at the bid and at the ask, and `-json` has it
  as `bid_qty` and `ask_qty`. Venues that state contracts are converted. It is
  null for a venue whose unit is not known.
- **A ticker is kept for 60 seconds**, so when the collector stops, tickers go
  stale and then disappear. Funding rates and markets are kept until they are
  replaced, so theirs only grow old.
- **A symbol is written as the API has it**, `BTC/USDT:USDT`, after the
  exchange. One the venue does not list exits 1, with the command that shows what
  it has.
- `-symbol` keeps the symbols of a list that contain the text, so `BTC` matches
  `WBTC/USDT:USDT` too. (In `opportunities` it is the whole symbol or a base
  coin.)
- A list is ordered by symbol. `-limit` defaults to 20 on a screen and says when
  it cut the list; `-limit 0` shows all. With `-json` every row is printed unless
  `-limit` is given.
- A market's contract size, minimum amount, amount step, minimum cost and
  minimum notional are the limits `positions preflight` checks a size against;
  the amounts are in contracts. A `-` is something the venue does not report. An
  opportunity is built only on a contract whose trading status is `trading`.

### Watching

```
gembo positions list -status open,closing -watch
gembo positions show -watch POSITION_ID
gembo guard -watch
gembo balances -watch
gembo notifications list -watch
gembo opportunities funding -short -watch
gembo tickers -watch -interval 5s bybit BTC/USDT:USDT
```

The commands that show live data take `-watch`: `positions list`, `positions
show`, `guard`, `balances`, `notifications list`, `opportunities funding`,
`opportunities spread`, `tickers` and `funding-rates` (issue #122). They read again every `-interval`
(default `2s`) until Ctrl-C, which exits 0. A watch only reads.

- On a terminal the screen is redrawn, headed by the API and the time of the last
  reading. Otherwise each reading is appended, with no escape codes, and with
  `-json` each is one line.
- A read that fails for a passing reason (an API restart, a 429 or a 5xx) is
  tried again, and what was read last is marked `STALE`, with how long ago it was
  read and why. With `-json` that goes to stderr, so every line on stdout is a
  reading.
- A read the API refuses (any other 4xx, such as an ended session, or a ticker
  that has expired) stops the watch with exit 1.
- `balances` does not exit on an old reading while it watches: it marks it
  `STALE`, says so on stderr after each such reading, and goes on.
- A list taller than the terminal scrolls on every redraw. `-short` and `-limit`
  keep `opportunities` to one screen.
- Everything is read by polling, `opportunities` too: the API's WebSocket
  (`/v1/arbitrage/ws`) is not used.

### Notifications

```
gembo notifications list -unread -severity warning
gembo notifications list -watch
gembo notifications show NOTIFICATION_ID
gembo notifications read -all
```

The inbox holds what happened to your positions: a liquidation, a leg that is
close to one ([warnings](#liquidation-warnings)), contracts that
are gone and Gembo did not close, a close or an open that failed, an order in
doubt, a margin transfer, a spread stop or target, an armed deal that expired,
a halt or resume of the order guard, each position opened or closed (issue
#356), [margin added by itself](#adding-margin-by-itself) or not added when a leg
needed it (issue #377), and what an [entry or exit by rules](#messages-of-an-entry-or-exit-by-rules)
does. The `notifier` service fills it from what `position-manager` records.
To be told without looking, add a [channel](#channels).

- `list` shows the newest 20 (`-limit`, at most 500); `-before NUMBER` reads the
  older ones, as the last line of a full page says.
- A list exits 1 and says why when `notifier` has not been seen for a minute:
  what happened since then is not in the inbox yet.
- A title and a body hold no account, balance or error text. `show` has the
  error of the venue or of Gembo, when there is one.
- `read -all` marks everything unread, including what arrived since you last
  listed.
- A notification is kept for a year.

### Channels

```
gembo notifications channels add webhook -name pager -severity warning
gembo notifications channels list
gembo notifications channels test CHANNEL_ID
gembo notifications channels update -disable CHANNEL_ID
```

A channel is where Gembo pushes what reaches your inbox (issue #358). The only
kind is a webhook: Gembo posts JSON to your address, and `notifier` does the
sending. The API stores the address and the signing secret encrypted with a key
of their own, and neither is served again: a list shows the host and the last
characters.

- The address usually holds a token, so `add` and `update -new-url` ask for it
  without echo, or read it from standard input with `-url-stdin`. It is never a
  flag or an argument.
- It must be `https` and reach a public address. An internal one is refused when
  it is added, and again by `notifier` each time it connects. An operator allows
  a private network in the server's configuration
  (`NOTIFICATIONS_ALLOWED_NETWORKS`); no request can. In `dev` and `ci`, plain
  `http` to this machine is taken too.
- `-severity` is the least urgent severity pushed, and `-topics` the topics,
  such as `position.*,liquidation`; without them everything is. `-minimal` sends
  only how urgent a notification is, for a receiver you would not tell more.
- A receiver that answers 410 switches its channel off, and the others are told.
  Any other answer but a 2xx is tried again, with growing waits, for 24 hours;
  `Retry-After` is honoured up to an hour. Redirects are not followed.
- What happened over 24 hours ago is listed in the inbox and not pushed.
- A delivery is tried until the receiver takes it, so it can arrive twice: the
  `webhook-id` header is the same both times.

#### What a webhook receives

```json
{"version":1,"id":"NOTIFICATION_ID","type":"position.close_failed","timestamp":"2027-01-05T10:00:00Z",
 "data":{"severity":"critical","title":"...","body":"...","symbol":"BTC/USDT:USDT","venue":"bybit",
         "position_id":"...","deal_id":"...","group_key":"...","figures":{}}}
```

With `-minimal`, `type` is `notification` and `data` holds only the severity and
a title and body that say to look. No message holds a key, an account, an email,
a balance or a venue's error text.

It is signed by the [Standard Webhooks](https://www.standardwebhooks.com/)
headers: `webhook-id`, `webhook-timestamp` (seconds since 1970) and
`webhook-signature`, `v1,` then the base64 HMAC-SHA256 of
`<id>.<timestamp>.<body>` with the secret, which is the base64 after `whsec_`.
Check it, and refuse a timestamp far from your clock, so that a copied request
cannot be replayed. Answer with a 2xx within 10 seconds.

### Opportunities

```
gembo opportunities funding -recommended -min-net-apr 10 -max-age 10s -limit 5
gembo opportunities spread -exchange okx -min-net-spread 0.1
gembo opportunities funding -short                         # one line per row
gembo opportunities funding -short -sort paid7d -max-against-7d 3
gembo opportunities funding -short -min-top-usd 500
gembo opportunities funding -short -min-book-rt -0.3 -sort book-rt
```

The opportunities the arbitrage worker has computed (issue #132), ranked as the
API ranks its list. The list routes take two kinds of query. `symbol`, spelled as
in the reply, is what `positions open` and `opportunities simulate` send to read
the few rows of one pair. `limit` (and `after`, the cursor of the page before)
is how a command that needs every row reads them. Every filter and order is
applied here and applies to `-json` too, so a list reads every row.

- **The whole list is read a page at a time** (issues #203 and #231): it holds a
  row of about 2.3 KB for every pair of venues of every symbol, 7.8 MB for four
  venues, and grows with the square of the venues. `opportunities funding`,
  `opportunities spread` and a `REF` ask for 500 rows at a time and rank what
  comes back, so no reply is larger than any other and a list of any size can be
  read. It costs the same bytes as the whole list would, once for each `-watch`
  tick; `-symbol` does not make it smaller, since it is applied here. A page
  cannot end the list: the command stops with an error when the API sends the
  same cursor twice, or more than 10,000 pages.
- **Every row has a `REF`** (issue #209), 6 characters that name it in the next
  command: `positions open REF` needs no symbol or venues. It is a hash of the
  strategy, the symbol and the two legs, so it is the same on every machine and
  for as long as that trade is listed; a pair that turns the other way round is
  another row with another `REF`. `-json` carries what it comes from, `key`, and
  `version`, a hash of the row's terms that changes with them.
- **A row is what you compare with the venues' screens.** For funding: both
  legs' bid, ask, mark price, funding rate, interval, next funding time and taker
  fee; the APR, the net APR after fees, the net rate for 8 hours, the open
  spread and the next payment; and `RECOMMENDED` when the API recommends it. For
  spread: the two prices, the spread, the round-trip fees and the net spread.
  Percentages are in percent; a funding rate is shown as a percent too
  (`0.0001` is `0.01%`).
- **`enter` says when the funding alone says to enter** (issue #366; `ENTER` with
  `-short`). The legs can be paid at different intervals, so the next hours can
  cost what a day earns. `wait until T: saves 0.08%` is the payment to let pass,
  with a minute's margin, and what an entry then makes beyond an entry now closed
  at the same time; it holds until the next payment, which is named. `now` means
  that no payment ahead leaves the position below where it began. An unknown
  payment time or interval gives no advice (`—` with `-short`), and so does a
  direction that pays over a whole cycle (`pays`). The next payment of each leg
  is beside it, each at its own time. It assumes that today's rates and intervals
  hold, and says nothing of the spread, or of an opportunity that is gone after
  the wait. It changes no rank and no recommendation.
- **What closing right now would cost is beside the entry spread** (issue #236).
  A row shows two figures the API works out, so that every client only displays
  them, both at the same two quotes as the entry spread and both in percent:
  - **The exit spread** (`EXIT` on a spread list, `exit spread` in a block): the
    long leg is sold at its bid and the short leg bought back at its ask, over
    their midpoint. It is the unit of `-target-spread` and `-stop-loss-spread` of
    a spread position, and **positive is a cost**. A spread's exit spread is
    always above its entry spread.
  - **The book round trip** (`BOOK RT`): the entry spread less the exit spread,
    **so it is never above 0**. It is what opening and closing at once loses to
    the two books' widths, before fees: the sum of the two legs' bid-ask widths
    over the midpoint, whatever the gap between the venues. It is a liquidity
    figure, not an opportunity figure. "Round trip" alone, as in `net APR after
    fees (round trip 0.21%)`, is the round-trip *fees*, which this is not part of.

  One reading at the touch, as fresh as the entry spread beside it: a typical
  width over time is not shown. `—` is a row the worker stored before the figures
  were served. `-min-book-rt PCT` keeps the rows whose book round trip is at
  least that, so `-0.3` hides a row that loses more than 0.3% to its books, and
  a row with none is hidden as one with no `top $` is. `-sort book-rt`, funding
  only, puts the cheapest first and such rows last. A spread block also shows
  the bid of the buy venue and the ask of the sell venue, the prices closing
  trades at. None of it changes what the API ranks, recommends or holds
  `-min-net-apr` and `-min-net-spread` against: there is no net figure that
  includes the exit.
- **What a pair actually paid is beside the APR** (issue #171). The APR is one
  rate extrapolated over a year; `paid 24h` and `paid 7d` are what the pair paid
  in its current direction over that time, also as a year's rate, and `against
  7d` is how many of the 8-hour periods of the last 7 days it paid the wrong way
  in, like `3/21`. `-short` keeps only `PAID 7D`. A time that the stored funding
  history of either leg does not cover shows `—`, and `-json` says why, in
  `history`. Paid is not earned: price moves and fees are not in it, and it is
  no forecast.
- **Filters and order on what was paid**, funding only: `-min-paid-apr-7d PCT`,
  `-max-against-7d N` and `-complete-only` (the history covers the last 7 days).
  A row that does not have the value is not taken as 0: it fails the filter.
  `-sort paid7d` puts the most paid over 7 days first and such rows last;
  `-sort apr`, the default, is the API's order (highest APR first, or for spreads
  highest net spread first). The sort comes before `-limit`.
  Neither changes what the API ranks or recommends.
- **A pair whose two rates are equal now has an APR of `0%`**, and its long leg
  is only the exchange first in the alphabet, so the sign of what it paid says
  nothing about which way to open it. Add `-min-apr 0.01` to leave such pairs out
  of a list sorted or filtered on what was paid.
- **Net APR is not what a short hold earns.** It is the APR less one round trip
  of taker fees taken once for the whole year. A position held for a day pays all
  of those fees against one day of funding.
- **`top $` is how much can be traded at the quoted prices** (issue #174), in
  USD, on both legs at once: going in, the smaller of the long leg's ask and the
  short leg's bid, each its size times its price; coming out, the smaller of the
  long leg's bid and the short leg's ask. A row shows both, and `-short` the
  value to go in. It is one level of the book, so more may rest behind it: a
  small value does not say that a larger order cannot fill, only that it would
  not all fill at these prices. `—` is a size the API does not know.
  `-min-top-usd USD` hides a row whose value to go in is less or is not known.
  It changes neither what the API ranks nor what it recommends. The size is as
  old as the price it belongs to; Binance sends each symbol's book only about
  every 5 s, so its size, like its price, can be that old (issue #166).
- **Every quote has an age**, the API's time less the venue's own time of the
  quote, so the clock of this machine plays no part; the funding rate's age is
  how long ago it was fetched. `-max-age 10s` hides a row whose older quote is
  older than that, and one whose age cannot be told: no time on the quote or on
  the API's reply is not taken as fresh.
- `-exchange` matches either leg. `-symbol` matches the whole symbol or a base
  coin: `BTC` is `BTC/USDT:USDT` and is not `WBTC/USDT:USDT`.
- `-limit` defaults to 20 rows on a screen and says when it cut the list;
  `-limit 0` shows all. With `-json` every row is printed unless `-limit` is given.
- **Every row ends with the `positions open` command that enters it**, with
  `-size` left for you. A spread row also has `-target-spread TARGET
  -stop-loss-spread STOP`: without one of them the position would be a funding
  position. The buy exchange is the long leg and the sell exchange the short.
- A row without the data of its kind is left out and counted, and is not shown
  as zeros.

### Leaving a funding position

`positions show` says of an open funding position, in the direction held (issue
#366): the next payment of each leg at its own time, and for the next net charge
when it is due, how much, and when the payments after it have made up for it, or
that they do not within a cycle. Then what three choices come to by one cycle
after the charge: closing for good before it, holding, and closing and opening
again after it, less a second round trip (the taker fees and both books' widths
as they are now). What was received before now is in none of them.

All of it is at today's rates, and a venue may charge an order that fills within
seconds of a payment, so the times keep a minute clear. A reopening can fail or
find a worse spread. When a leg's payment time, interval or rate is not known,
there is no advice. Nothing closes by itself, and no order is decided by it.

### What a trade would make

```
gembo opportunities simulate funding -symbol BTC/USDT:USDT -long bybit -short okx -size 1000 -size-type price -slippage 0.05 -hold 30h
gembo opportunities simulate funding -symbol BTC/USDT:USDT -long bybit -short okx -size 1 -hold 30h -enter-at 2026-12-31T08:01:00Z
gembo opportunities simulate spread -symbol BTC/USDT:USDT -buy bybit -sell okx -size 1000 -target-spread 0.05
```

The API's what-if for one opportunity (issue #135). Both routes are `POST`s that
store nothing: no order is sent and nothing is created, so nothing is asked.

- `funding` shows the size after it is floored to whole contracts, what both
  order books say of it, what getting in and out costs, the funding per 8 hours
  and over the hold, when it breaks even, each funding time in the hold with
  what each leg pays or receives, and the expected net. `-size` and `-size-type`
  mean what they do in `positions preflight`. `-hold` is a duration like `30h`;
  without it the API takes 24 hours.
- `spread` takes the size of each side in money and the spread you expect to
  close at, and shows the gross, the books, the costs, the break-even spread and
  the expected net.
- **What filling the size costs comes from the venues' books** (issue #176):
  50 levels of each, read when you ask and never cached. The `books` lines give,
  per leg, the average fill going in and coming out, its impact (how far from
  the middle of the book it is), and how old the book was; and the spread of the
  pair at that size, in and out, a gain being positive.
  - The costs add only what they do not count already. `funding` adds the whole
    impact of each leg, both ways, and going in the gap between the two books'
    middles when the long venue is the dearer; a gap the other way is never
    counted (issue #202). `spread`, whose two spreads are at the best prices,
    adds only what lies beyond them, both ways. The books are today's: the one
    you close into is not known.
  - `-slippage`, in percent, is an allowance on top, for the book moving between
    reading it and filling, on the way in and again on the way out. The default
    is 0.
  - **A book that cannot be used gives no number.** When a book cannot be read,
    is older than the API allows (`quote_quality.max_book_age`, 60 s), or its
    levels do not hold the size, the costs that need it, the break-even and the
    net print `unknown`, the leg and the reason are named, and the command exits
    1, also with `-json`.
  - The API limits how often it reads each venue's books. A script that loops
    over many pairs gets `depth_rate_limited` (429) and must slow down.
- **A pair is named in its direction**, as `opportunities` shows it. With no
  opportunity for it, the command says so, names the pair and exits 1. A swapped
  pair is a different trade and has none: `gembo` reads the list first, so that
  it can say there is one the other way round.
- It is a projection from the rates and quotes of now. Rates change at each
  funding, and the prices you will close at are not known.
- `funding` also shows what the pair actually paid: over 24 hours and 7 days,
  as in `opportunities`, and the least, most and mean it paid per 8 hours over
  the last day (`funding_range_24h`). What the stored funding history does not
  cover shows `—` with the reason. It prints a `Warning` when the current APR is
  more than 3 times what was paid over 7 days, or when the pair paid nothing or
  the wrong way over them: the projection then assumes a rate the pair has not
  paid recently. Without 7 days of history there is nothing to warn from.
- `-json` prints the simulation reply as it came. What was paid over 24 hours
  and 7 days is not in it: it is in `history` of `-json opportunities funding`.

A funding simulation also says (issue #366):

- With `-enter-at TIME`, what entering then makes and what entering now does,
  both closed when `-hold` from now is over, and the difference. The books and
  rates are today's for both.
- Which charges are `avoidable`: no later payment of the hold makes up for them,
  so closing before the first of them pays more.
- What the pair really paid at its latest payments of the last 24 hours, eight at
  most (`paid lately`). When the stored history of a leg does not cover them, it
  says which and lists none.

### Open

```
gembo positions open -symbol BTC/USDT:USDT -long bybit -short okx -size 0.002
gembo positions open -symbol BTC/USDT:USDT -long bybit -short okx -size 0.002 -min-net-apr 15
gembo positions open EHS69J -size 0.002 -min-net-apr 15 -max-offer-age 5s
```

`gembo deals enter` is the same command. The position it creates is the deal
entered now, and both send `POST /v1/deals` with `"enter": "now"`.

- **The trade is named** by `-symbol`, `-long` and `-short`, or by the `REF` that
  `opportunities` shows, not both. A `REF` is looked up among the funding
  opportunities, or among the spread ones when `-target-spread` or
  `-stop-loss-spread` is given, and the command says so when it is one of the
  other list. One that names two trades (`ambiguous REF`) opens nothing: name
  the trade in full.
- `-size` is in base units (`-size-type quantity`, the default) or in money
  (`-size-type price`, floored to whole steps by the server).
- `-long-credential` and `-short-credential` name the accounts by ID. Without
  them the one credential stored for that exchange is used. With two or more
  the command stops and lists them: a guess would trade the wrong account.
- `-target-spread` and `-stop-loss-spread` make a spread position, and
  `-max-hold 4h` limits how long it is held. Without a target or a stop-loss it
  is a funding position, which has no time limit, so `-max-hold` alone is
  refused.
- It asks `Create this position on prod (https://gembo.example.com)? [y/N]` on
  stderr, with the API it will go to. Only `y` or `yes` goes ahead: an empty
  answer or a closed stdin does not. `-yes` skips the question.
- A preflight that refuses creates nothing.
- The preflight shows what both books say of the size, and of one `-portion` of
  it: the average fill and impact of each leg, in and out, or why it is not
  known. It warns (`thin_depth`) of a leg whose impact is above
  `depth.warn_impact_pct` (0.5 %), and (`depth_exhausted`) of one the 50 levels
  cannot fill. **A warning never changes `can open`, and `-yes` does not stop at
  one.** `-max-impact` does.
- **`-max-impact P` sets a limit, in percent** ([Max impact](#max-impact)).
  Without it nothing is refused for depth.
- **It shows the edge you are buying** (issue #136), from the opportunity of the
  pair as read just before the question: for a funding position the net APR after
  fees, the APR, the net rate, the open spread, the exit spread and the book
  round trip, and the next payment; for a spread position the net spread, the
  spread and the round-trip fees, and a line with the exit spread now (the unit
  its target and stop-loss are in) and the book round trip; and how old the
  quotes are. With no opportunity for the pair in that direction, it says so, and
  that nothing is compared.
- `-min-net-apr`, for a funding position, and `-min-net-spread`, for a spread
  position, are the least edge to open at, in percent. When the edge is lower,
  there is no opportunity, or it cannot be read, nothing is created and the
  command exits 1. `-yes` does not skip the check, and when you answer the
  question yourself the edge is read again after your answer. The flag of the
  other strategy is a usage error.
- **The API holds them too** (issue #209). The request carries the minimum, and
  the API reads the opportunity itself when it receives it and creates nothing
  when that read does not meet it: `edge_below_minimum`, `offer_gone` when the
  opportunity is no longer there, `offer_unavailable` when it could not be read.
  `-max-offer-age 5s` asks the same of the age of the older quote behind the
  API's read (`offer_stale`). With none of the three flags the API refuses
  nothing for the opportunity. The edge can still change before
  `position-manager`'s orders fill.
- **What was accepted is kept on the position's deal** (`deal.offer_at_create`
  in `-json deals show POSITION_ID`): the opportunity as the API read it, with its
  `version`, or why there was none. The command sends what it showed you, and
  when that was another version by the time the API read it, both are kept, with
  how far apart they are (`deal.offer_shown`, `deal.offer_drift`).
- It says when nothing will be sent. When the open would be refused outright
  (`position-manager` is not listening, the platform is halted, you paused your
  trading, the mode is `off`, or a cap is not set) it creates nothing and exits 1,
  saying which, and both when both a halt and your pause hold. In `dry_run`, and when the guard cannot be
  read or `position-manager` has not published its settings, the position is
  created and `position-manager` decides.

### Max impact

```
gembo positions preflight -symbol BTC/USDT:USDT -long bybit -short okx -size 0.02 -max-impact 0.2
gembo positions open -symbol BTC/USDT:USDT -long bybit -short okx -size 0.02 -portion 0.005 -max-impact 0.2
```

`-max-impact P` is the most, in percent, that the average fill of an order may be
from the middle of its book, going in, on either leg. It is judged on the size of
each order: the whole of a single open, one `-portion` of a stepped one.
`-slippage` is the older name of the same limit; give one of the two. Zero is
refused: leave the flag out for no limit.

- **At create**, the preflight says `can open  no` with `depth_limit` when a leg
  is over it or the 50 levels cannot fill it, and `depth_unavailable` when a book
  cannot be read or used. The API checks the same when it is asked to create the
  position, and creates none when it refuses (it keeps a
  [refused deal](#deals)). The error names the leg, the impact and the book's
  age.
- **Before each order**, `position-manager` reads both books again. An order over
  the limit, or one that cannot be checked, is not sent: the open stops with
  `stopped depth` and the reason as the position's error. A single open, or the
  first portion, leaves the position `failed` with nothing sent; a later portion
  leaves it open with what was already filled, which you close as usual.
- **No close is held back by it**: not yours, not an automatic one. A close
  asked for while an open is under way waits for that open, as before.
- `positions show` prints the limit and what closing would have cost in the books
  at the open, and `pnl show` sets the quoted and predicted prices of each leg
  beside what filled. A book is a snapshot: a market order still pays what is in
  the book when it arrives.
- It does not apply to `positions increase`.

### Entry and exit by rules

One command arms a whole trade: enter when the funding difference and the spread
are over their limits, in chunks, and exit when either falls, in chunks, with a
stop-loss and a longest hold (issue #362).

```
gembo deals arm -symbol BTC/USDT:USDT -long bybit -short okx -size 500 -size-type price \
  -max-impact 0.2 -expires-in 4h \
  -enter "funding_apr > 5 and spread > 1" -chunk 100 \
  -exit "funding_apr < 0" -exit "spread < 0" \
  -stop-loss-spread 3 -max-hold 7d -at-max-hold close
gembo rules list
gembo rules show ID -watch
gembo rules change ID -exit "spread < -0.5"
gembo rules cancel ID -side entry
gembo rules add POSITION_ID -exit "spread < 0" -chunk 0.01 -max-hold 2d -at-max-hold keep
```

`position-manager` sends **real orders, with nobody asking**. Both directions are
automatic paths of the order guard, and **off unless the operator of
`position-manager` switches them on**: an entry is `armed_entry`
(`ORDER_GUARD_ARMED_ENTRY=true`), and exit rules, their stop-loss and their max
hold are `exit_order` (`ORDER_GUARD_EXIT_ORDER=true`). `guard` shows both, and
`deals arm` and `rules add` say when one is off.

**Rules.** A rule is conditions joined by `and`, all of which must hold. Several
rules of one side (`-enter` or `-exit` repeated) are alternatives: any one is
enough. A condition is a figure, `>`, `>=`, `<` or `<=`, and a number in percent.

| Figure | |
|---|---|
| `funding_apr` | The short leg's funding rate less the long leg's, a year. Positive is paid to the position. |
| `funding_8h` | The same, per 8 hours. |
| `spread` | Going in, how far the short venue's bid is above the long venue's ask (the entry spread of an opportunity). Coming out, how far it costs to buy the short back above what the long sells for. Exit spread `0` closes at no cost; negative is a gain. So `-exit "spread < 0"` waits for that. |
| `net_apr` | `funding_apr` less the round-trip fees. Entry rules only. |

A figure that is unknown, or read from a quote or a funding rate that is too old,
never satisfies a condition. An exit rule that looks at funding alone closes
whatever the spread costs, and arming says so.

**Chunks.** `-chunk` is the size of each chunk, in the unit of `-size`
(`-exit-chunk` for the exit's, `0` all at once), and each chunk is one order on
each leg. A chunk is sent only when a whole rule has held for `-confirm-for` (5 s
unless stated), judged again at the books' prices for that size, and, going in,
within `-max-impact`. Between chunks the position is an ordinary hedged one. The
exit's `-exit-all RULE` closes all that is left in one order per leg when it
holds.

**What the entry does not wait for.** While a rule of the exit holds, nothing more
is entered. Exit rules send nothing until the entry has ended, but the stop-loss
and the max hold apply from the first chunk.

**Stop-loss and max hold.** `-stop-loss-spread` closes all when the exit spread
reaches it, and `-max-hold` after that long from the first fill (from the
position's opening for rules added to one). Neither waits to be confirmed, and
neither reads a book. `-at-max-hold close` closes all; `keep` ends the exit
rules and leaves the position, which you then close. Both are required with exit
rules.

**How it ends.** `rules show` says. An entry ends when the whole size is in, at
its expiry (what has filled stays open and hedged, and its exit rules apply),
when you cancel it, or when a chunk goes wrong: one leg filled and not the other
(`leg_failed`: the positions are cut back to equal legs), a result that cannot be
told (`unknown_order`), or `position-manager` stopped in the middle of a chunk
(`interrupted`). A chunk that was claimed is never sent again. An exit ends
when the position is closed, when a remainder is too small for the venues, or
when a chunk's result is unknown. After an end that leaves something open, close
or look after it yourself.

**Holds.** When a rule holds and something else keeps the chunk from being sent
(the guard, a venue limit, thin books, a feed that is not current), the order
waits and says why (`held:`), and tries again. The kill switch, the mode and the
caps hold an entry and never an exit; the `exit_order` switch holds an exit.

**Changing and cancelling.** `rules change` replaces rules or terms and keeps what
you do not state; changed rules are confirmed from the start. `rules cancel`
sends no order: `-side entry` stops entering and leaves what is held to its exit
rules, `-side exit` removes exit rules, stop-loss and max hold, and `all` (the
default) both. While a chunk is being sent a cancel waits for it (up to 30 s).
`flatten` and `deals cancel` cancel a deal that has not entered. An operator's
`positions close` always goes ahead and ends the order.

Exit rules cannot be added to a position with a spread target, stop-loss or max
hold of its own, or while its max hold has passed or its stop-loss is already
reached; a position with a running order takes no `positions increase` or
`reduce`.

### Messages of an entry or exit by rules

```
gembo notifications rule-warnings
gembo notifications rule-warnings -funding 5 -spread 0.05
gembo notifications rule-warnings -funding off
```

What the rules of a deal do is put in your [inbox](#notifications), from where it
goes to your [channels](#channels), so that nobody has to watch `rules show`
(issue #371).

| Topic | Severity | When |
|---|---|---|
| `deal.triggered` | info | The first entry rule held, and the first chunk is being sent. |
| `deal.entry_ended` | info or warning | The entry is complete, or ended another way: cancelled, expired, at its longest hold, or stopped by a chunk that went wrong (warning). It says what was entered, at which spread and funding, and which rule sent the last chunk. |
| `position.closed` | info or warning | The position closed. When the exit's own close did it, it says what the exit closed, at which spread and funding, and what sent it. |
| `deal.exit_ended` | info or warning | The exit ended and left the position: cancelled, at its longest hold with `keep`, or stopped by a chunk that went wrong (warning). |
| `deal.rule_close` | info | A rule of the side that is waiting is within your distance of holding. |
| `deal.stuck` | warning, or critical | Something other than the market holds the order: a switch or a cap of the guard, a credential, a venue's limits, a failed close or a position feed that is not current. Also a stop-loss (critical) or max hold that was reached and has not closed the position, and rules that cannot be judged because a figure is unknown. |

- **Close is off until you set a distance.** `-funding` is in points of APR, for
  `funding_apr`, `net_apr` and, scaled to a year, `funding_8h`; `-spread` is in
  points of the spread's percentage, at the best prices. A rule is close when
  each of its conditions holds or is within the distance of its limit, and at
  least one does not hold yet.
- **Once for each approach.** A rule that stays close, or holds, is not told
  about again, also after a restart. It is news again once the rule has been more
  than one and a half times the distance away for 5 minutes, or was changed.
- **Stuck is told after a minute**, and once for each reason and chunk: a hold
  that clears by itself is not news. The same hold is news again after being gone
  for 30 minutes. A thin book, a price outside the range and an exit rule that
  holds an entry back are the market's, and are not told.
- A figure unknown for 2 minutes is told: the order waits for it, and when it is
  the spread, a stop-loss is not being checked either.
- Nothing is told while `position-manager` is down, and nothing waits for a
  message: the orders are sent whether or not you are told.
- In `dry_run` a rule that holds is told as stuck, since nothing is sent.

### What a dry run shows

In `dry_run` an open ends `failed`: `positions show` gives `order guard refused
(dry_run)` as its error and lists the orders that would have been sent with
status `dry_run`. It never becomes `open`, so a dry run cannot rehearse `close`
or `flatten` on what it opened. (`stop_reason` `order_guard` is something else:
a stepped open that the guard stopped at one of its portions.)

### Close and flatten

A close is a request: the position becomes `closing`, and it is closed when
`position-manager` has closed both legs. Watch it with `positions show` or
`positions list -status open,partially_open,closing`.

The kill switch never holds a close back, but the guard's mode does. In `off`
or `dry_run` both commands still ask (`dry_run` records the orders), say that
nothing will be sent, and exit 1. When the mode cannot be told they warn and
carry on.

`flatten` lists what it will cancel and close, asks, cancels the waiting deals
first, so that none enters while the positions are closing, then lists the
positions again and requests each close, going on if one fails. A deal it could
not cancel is reported, and `flatten` exits 1: it may have entered. A position that is still `pending` or `opening` cannot be closed
yet: it is reported, and `flatten` exits 1 so that a script does not take
"requested" for "flat". `flatten` does not stop new opens. Run `trading pause`
first for that.

### Changing the size

```
gembo positions increase POSITION_ID 0.002              # both legs grow by 0.002 of the base asset
gembo positions reduce POSITION_ID 0.002 -wait 5m       # and wait to see it done
```

`positions increase` and `positions reduce` change both legs of an `open` or
`partially_open` position by the same quantity (issue #143). The question names
the API, the position, what each leg holds, the quantity and the order guard's
mode. `-yes` skips it.

- The API refuses, before anything is asked of `position-manager`, a size a venue
  would not take (`order_size_rejected`, with each limit that failed), a
  reduction of more than the position holds (`reduce_exceeds_position`), a
  position of another status, and a request while `position-manager` is not
  listening.
- **The API accepts before any order is sent.** Without `-wait` the command says
  only that it asked.
- With `-wait` it reads the position every second until both legs have moved by
  the quantity, and exits 0. It exits 1 when the position records that the change
  failed, the order guard's refusal included, when the position is `closed` or
  `failed`, or when the time is up. It follows the quantities, so do not ask for
  two changes to one position at once.
- **A failed change can leave the legs unequal.** When one leg fails,
  `position-manager` tries to put the other back. The position's error, which the
  command prints as it is, says whether it could.
- When the guard will refuse (its mode sends nothing; or, for an increase, the
  platform is halted, you paused your own trading or a cap is not set) the
  command says so before it asks. It still makes the request, so that the API or
  `position-manager` answers it, and exits 1. Neither a halt nor your pause holds
  a reduction back.
- A refusal that repeats the one already on the position is not written again, so
  `-wait` cannot see it and waits until the time is up. It then shows the message
  and says it was there before.

### Distance to liquidation

`positions list` and `positions show` say how far each leg of a position that
holds something is from liquidation (issue #352): the move of the price against
it, in percent, that reaches its liquidation price. The API works it out as it
serves the position, from the liquidation price the venue last stated and the
worse of the venue's mark price and the live quote (the lower for a long leg,
the higher for a short one). `0` or less is at or past it.

A leg that cannot be judged says why. It is not safe, and it is not a zero:

| Shown | Why |
|---|---|
| `unknown (not read)` | The venue's figures for the leg have never been read. |
| `unknown (stale)` | They were last read over a minute ago; `position-manager` reads them about every 15 s. |
| `unknown (none stated)` | The venue states no liquidation price for it. |
| `unknown (no price)` | There is neither a mark nor a usable quote to measure from. |

`positions list -sort risk` lists first the positions with a leg that cannot be
judged, then the rest by their nearest leg. A leg whose venue states no
liquidation price leaves the other leg to judge the position by; when neither
venue states one, the position is listed with those that cannot be judged.

You are also [warned](#liquidation-warnings) when a leg gets close. Nothing acts
on a distance, unless you have switched [adding margin by itself](#adding-margin-by-itself)
on for the position and the server sends it.

### Liquidation warnings

```
gembo notifications liquidation-warnings
gembo notifications liquidation-warnings -warn 25 -urgent 10
```

`position-manager` judges each leg of your open and partly open positions every 5
seconds, as `positions list` does, and puts what is new in your
[inbox](#notifications), from where it goes to your [channels](#channels) (issue
#360).

| Topic | Severity | When |
|---|---|---|
| `position.liquidation_near` | warning, then critical | A leg went to `-warn` or under, to `-urgent` or under, or to half of `-urgent` or under. |
| `position.liquidation_clear` | info | A leg told about has been at least a tenth above `-warn` for 5 minutes. |
| `position.risk_unknown` | warning | A leg could not be judged for 2 minutes, with the reason. It is not safe for that. |
| `position.risk_known` | info | A leg told as unknown has been judged for 5 minutes. |

- **Once for each level.** A leg that stays under a level, or moves back and forth
  between two, is not told about again, also after a restart. Once told clear,
  the next time is news again.
- The defaults are 30 and 15. A level you do not name stays as it is. `-warn`
  is at most 90, and `-urgent` over 0 and at most `-warn`.
- They are the levels of a leg at up to 2x, and of a leg on cross margin. At
  more than 2x they are smaller in proportion, since such a leg starts closer to
  liquidation: at 5x the defaults are 12 and 6.
- A long leg at 1x on margin of its own has no liquidation price to state, and is
  not told as unknown. `positions show` still says `unknown (none stated)`.
- A warning names the command that adds margin, with the distance to add to. On
  cross margin it says to add funds to the account or to close.
- A position that is opening or closing is not judged, and nothing is judged
  while `position-manager` is down. Do not take silence for safety then:
  `positions list` says `unknown (stale)`.

### Adding margin

```
gembo positions add-margin POSITION_ID -leg short 25 -wait 2m
gembo positions add-margin POSITION_ID -leg short -to-distance 35
gembo positions add-margin POSITION_ID -leg short 25 -after-unknown TRANSFER_ID
```

`positions add-margin` adds isolated margin, in the coin the leg settles in
(USDT; USDC on Hyperliquid), to one leg, for a leg that
is close to liquidation (issue #144). The question names the API, the position,
the leg's exchange and the amount, with the leg's collateral, margin ratio and
liquidation price as the position has them, and what the transfer is expected to
do: where the liquidation price goes, how far away that is, and what the account
held free. `positions show` prints the collateral and margin ratio too.

- **`-to-distance PCT`** takes the place of `AMOUNT`: the API works out the margin
  expected to put the liquidation price `PCT` percent from the price, and what is
  sent is the amount shown. It is an estimate, from the venue's figures as last
  read and its maintenance rate at the current size, so check the distance after.
  It is refused when the leg cannot be judged
  ([Distance to liquidation](#distance-to-liquidation)) and when the leg is that
  far already. An explicit `AMOUNT` is still sent then, without an expected result.

- **Margin can only be added.** A zero or negative `AMOUNT` is a usage error and
  nothing is sent; the API refuses one as well, and refuses a leg on cross
  margin, which takes no margin of its own.
- **The API accepts before the transfer is made.** It stores the transfer and
  asks `position-manager`, which sends it once, reads the leg at the venue and
  records it (issue #352). `positions show` lists a position's transfers. Without
  `-wait` the command says only that it asked, and names the transfer.

| State | Meaning |
|---|---|
| `requested`, `sending` | Not ended. No other transfer is taken for that leg meanwhile. |
| `done` | The venue shows the margin on the leg. |
| `failed` | The venue was not changed. An error that begins with `not sent:` never left Gembo. |
| `unknown` | It was sent, and the venue does not show whether it was made: a lost reply, or a restart at that moment. Nothing sends it again. |

- With `-wait` it follows the transfer: `done` exits 0; `failed`, `unknown` and
  a transfer that has not ended when the time is up exit 1.
- **After an `unknown` transfer**, check the leg at the venue. To add again, name
  that transfer with `-after-unknown`; without it the API refuses.
- A transfer changes nothing else about the position: a close asked for while one
  is under way goes through, and a transfer does not wait behind an open.
- Only the guard's mode holds margin back, as it does a close. The kill switch
  and the caps do not.

### Adding margin by itself

```
gembo positions auto-margin POSITION_ID
gembo positions auto-margin POSITION_ID on
gembo positions auto-margin POSITION_ID on -trigger 20 -target 35
gembo positions auto-margin POSITION_ID off
```

`position-manager` can add isolated margin by itself to a leg that gets close to
liquidation (issue #377). It is **off** for every position until you switch it
on, and it moves real money, so `on` asks first. It needs both:

- your choice for the position, which these commands show and set, and
- the server: the order guard `live`, its `margin_topup` switch on and its four
  top-up caps set (`gembo guard` shows them). Without that the choice is stored,
  nothing is added, and you are told once a leg needs it.

What it does, every 2 seconds, for each leg you switched it on for:

- A leg under `-trigger` percent from liquidation is read again at the venue, and
  the margin expected to put it back to `-target` percent is sent once. With no
  levels a position keeps what it has, or takes 20 and 35, smaller in proportion
  above 2x leverage as the [warning levels](#liquidation-warnings) are.
- The amount is the smallest of what the target needs, the cap of one transfer,
  what is left of the day's cap of the leg and of the account, and the account's
  free balance less the reserve. It can be less than the target needs; the next
  one comes no sooner than 30 seconds after.
- A transfer that failed is tried again only after 5 minutes, doubling to an hour.
- After a transfer that may or may not have been made (`unknown`), nothing more
  is added to that leg until you have looked at the venue and switched it on
  again with `on -after-unknown TRANSFER_ID`.
- A leg under the trigger when you switch it on would be topped up at once, so
  `on` is refused until you add `-now`.
- A leg on cross margin takes none. A position that is opening, closing or
  changing size is left alone, and so is one already waiting for a transfer.
- The kill switch does not stop it: adding margin makes a position that is
  there safer. `dry_run` sends nothing and tells what it would have sent.

Each transfer is listed by `positions show` marked `by itself`, is in the deal's
timeline and reaches your [inbox](#notifications) as `margin.added`. When a leg
needs margin and gets none, `margin.blocked` says why, once per reason until the
leg has been over its trigger for 5 minutes. A transfer that failed or is unknown
is told as any margin transfer is.

### Closing before a liquidation

```
gembo positions margin-close POSITION_ID
gembo positions margin-close POSITION_ID on
gembo positions margin-close POSITION_ID on -trigger 8
gembo positions margin-close POSITION_ID off
```

`position-manager` can close a position by itself before a venue takes one of its
legs (issue #379). It is **off** for every position until you switch it on, and
it sends real orders, so `on` asks first. It needs both:

- your choice for the position, which these commands show and set, and
- the server: the order guard `live` and its `margin_close` switch on (`gembo
  guard` shows them). Without that the choice is stored, nothing is closed, and
  you are told once a position is due.

It is apart from [adding margin by itself](#adding-margin-by-itself): a position
can have either, both or neither. With both, the level that closes has to be
under the trigger that adds margin, so that a leg is topped up first and closed
only when that was not enough.

What it does, every 2 seconds, for each position you switched it on for:

- A leg `-trigger` percent from liquidation or nearer is read again at the venue,
  and **both legs** are closed at the market, under the close reason
  `liquidation_risk`. With no level a position keeps what it has, or takes 8,
  smaller in proportion above 2x leverage.
- The distance is the worse of the venue's mark price and a fresh quote. A quote
  that alone is past the level has to stay past it for 3 seconds; the venue's
  mark price does not wait.
- **It never closes one leg by itself.** The other leg is read at the venue too.
  When it cannot be read, or the venue or Gembo holds nothing there, nothing is
  sent and you are told (`margin.close_blocked`).
- A close that did not go through is not sent again. You are told, and you close
  the position yourself.
- A leg that just got margin on its way is waited for, for at most 20 seconds.
- It goes ahead of everything `position-manager` has not sent yet, also between
  the portions of a stepped open, which goes on afterwards.
- A leg on cross margin counts as any.
- The kill switch and the caps do not stop it, since it only reduces. The guard
  `off` or in `dry_run` does, and `dry_run` tells what it would have sent.
- A position at the level when you switch it on would be closed at once, so `on`
  is refused until you add `-now`.

It is in the deal's timeline with what was seen when it was decided, and the
close reaches your [inbox](#notifications) as `position.closed`.

### Funding payments

```
gembo positions funding POSITION_ID
```

Each funding payment recorded for a position (issue #133), oldest first: when it
was paid, the leg and exchange, the rate that applied (in percent) and the
amount, positive when received and negative when paid, then the sum per leg and
in total, in the position's settle currency. `pnl show` has only the sum; this is
for comparing each payment with the funding history in the venue's screen. It
reads what is stored and asks no venue, and a payment shows once
`position-manager` has collected it, some time after the venue paid it.

The funding route answers an empty list for an ID that is no position of yours,
so the position is read first: a wrong ID is an error and not "nothing paid yet".
`-json` prints the list of payments.

### Waiting for it

```
gembo positions close ID && gembo positions wait ID
gembo flatten -wait 5m
```

`positions wait` reads the position every second until it has the status, and
exits 0. It exits 1 when `-timeout` is up (the `-timeout` before the command is
for a single request), and at once when the position will not get there by
itself: waiting for `closed`, it `failed`, or it is still held after a close
that was not sent or failed; waiting for `open`, it is anything but `pending`,
`opening` or a whole `open`; waiting for `failed`, it is anything but `pending`,
`opening` or `failed`. A read that fails for a passing reason, such as an API
restart, is tried again.

`-for failed` is for an open that is expected to be refused, as a test of the
order guard's rules: `positions wait -for failed ID` exits 0 once
`position-manager` has failed it, and the position says why.

`flatten -wait` waits in the same way for the closes it asked for and the ones
already under way, and reports each as `closed` or `not closed`. It does not
wait when the guard's mode holds closes back. `closed` is what Gembo recorded
from its own orders; it does not read the venues again.

### A close that fails

A close that `position-manager` cannot complete leaves the position `open` or
`partially_open`, not `failed`, with `close failed: ...` as its error. What a
leg's order filled is taken off that leg; the rest still counts against the
caps and `flatten` still lists it. Nothing sends it again by itself, the spread
monitor included: once the cause is gone, run `positions close` or `flatten`.
An order whose result is unknown takes nothing off (issue #67), so check the
venue.

The same goes for the two other ways a leg can be left behind:

- **An auto-close that fails.** One leg is gone at its venue and the order for
  the other did not complete. The position holds that leg alone.
- **An open that is not undone.** The rollback of a failed open or step did not
  complete, or a venue could not say what it holds. The error starts with
  `open failed and was not undone:`, and a leg the venue could not be asked
  about is recorded as holding what was ordered.

No order is sent for a leg recorded as empty. If its venue turns out to hold
something there, the close says so and the position stays until it is closed at
the venue.

A position left `opening` by a restart, whose venue cannot be reached at the
next start, stays `opening`. It counts against the caps, cannot be closed from
here, and is looked at again at each start.

### A close that does not finish

A position stays `closing` if `position-manager` takes a close and does not
finish it, and the API takes no second close. So the age of a `closing`
position matters:

- `flatten` reports one that has been `closing` for at most `-stale-after`
  (default `5m`) as `already closing`. An older one is `stale closing`, and
  `flatten` exits 1.
- `positions close` on a `closing` position fails, and says for how long it has
  been so. `positions list` and `show` print the same age.
- The age is the time of the API's reply less the position's `updated_at`, so
  the clock of the operator's machine plays no part. An age that cannot be
  worked out counts as stale.

For a stuck one, check `position-manager` and both venues. A restart of
`position-manager` retries the close. Where the order guard does not allow that
retry (`automatic.reconcile` is off by default), it puts the position back to
`open` or `partially_open` instead, to be closed again.

### Health and flush

```
gembo -api prod health
gembo -api dev flush
```

`health` says whether the API answers, with no sign-in, and exits 1 when it does
not (issue #146). An answer says nothing about its database or
`position-manager`.

It also shows how far `market-data-collector` has come with the funding
settlements it keeps for the last 7 days (issue #169):

```
Funding history of the last 7 days:
VENUE    CONTRACTS  COMPLETE  PENDING  ERRORS  NEWEST SETTLEMENT
binance  776        776       0        0       12m ago
bybit    842        840       2        0       3m ago
okx      not reported by market-data-collector
```

`CONTRACTS` counts the USDT perpetuals the collector keeps history for.
`COMPLETE` have been read by the running collector, `PENDING` not yet, and the
last read of `ERRORS` failed. After a start or a `flush` every contract is
pending until it is read, which takes some minutes. `not reported` means that no
collector has said anything of the venue lately. None of this changes the exit
status.

`flush` deletes the market data the API keeps in Redis, which the collectors and
the arbitrage worker write again (the funding history is read from the venues
again), and prints how many keys it deleted. It asks
first. Users' balances and position feed heartbeats stay, so `position-manager`
goes on with its automatic orders, and tokens that were logged out stay logged
out.

## Output

Readable text, or with `-json` the API's own `data` and nothing else on
stdout. (The `auth` and `api` commands print a result of their own, which never
holds a token, and so do `positions delete` and `credentials remove`, which the
API answers with no content: `{"position_id": ..., "deleted": true}` and
`{"credential_id": ..., "removed": true}`.) Commands that ask a question refuse
`-json` without `-yes`, because there is no room for the question. Prompts and
errors go to stderr. Text from the API, a venue or an operator is printed with
control characters replaced by `?`.

With `-json` a command that fails before it has printed anything also says why on
stdout, so that a script need not read stderr:

```json
{
  "error": {
    "message": "target_spread_pct is already met",
    "code": "spread_threshold_met",
    "status": 400
  }
}
```

When the API answered with an error, this is that error: its `message`, `code`
and `details`, and the HTTP `status`. Otherwise (the API could not be reached, or
nobody is signed in) there is only a `message`, what stderr says. A command that
has printed its answer and exits 1, such as `positions preflight` that cannot
open, prints no second document, and neither does a wrong command line (exit 2).

`positions open -json -yes` and `deals enter -json -yes` print `{"preflight": ...,
"opportunity": ..., "position": ...}`, where `opportunity` is the one that was read, or `null` when
there was none, and `position` is `null` when nothing was created; `positions
show -json` prints `{"position": ..., "orders": ..., "margin_transfers": ...}`; `positions wait -json`
prints the position as last read, reached or not, and so do `positions increase`,
`reduce` and `add-margin` with `-wait` (without it they print the position as the
API had it when it accepted); `add-margin` adds the transfer as
`margin_transfer`, with `-wait` and without; `flatten -json` prints one
result per position, with `closing_for_seconds` for one that was already
`closing` and was not waited for; `deals arm -json -yes` prints `{"preflight":
..., "opportunity": ..., "deal": ...}`; `deals cancel -json` prints the deal as it
was cancelled. A `-watch` prints one document a line.

## Exit status

| | |
|---|---|
| 0 | Done, or a `-watch` was interrupted. |
| 1 | It failed, was not confirmed, or could not write its output; or `auth status` found no session the API accepts; or no `-api` was given and there is no current API; or `positions preflight` cannot open; or the order guard would refuse `positions open`; or `positions open` found the edge below `-min-net-apr` or `-min-net-spread`, or none to hold against it, or the API refused the open for its offer; or `opportunities simulate` found no opportunity for the pair, or printed a result whose costs the books could not give; or the API does not have what `markets`, `tickers` or `funding-rates` was asked for, or refused a read of a `-watch`; or `positions close` or `flatten` found the guard's mode sends nothing; or `flatten` left a position it could not close, or found one `closing` for longer than `-stale-after`; or `positions wait` or `flatten -wait` did not see the status it waited for; or `pnl show` or `pnl summary` printed a P&L that misses something; or `pnl reconcile` or `pnl equity` printed a comparison that differs from a venue's ledger or could not be judged; or `balances` without `-watch` printed a reading older than `-stale-after`; or `health` got no answer; or `positions increase`, `reduce` or `add-margin` found the order guard will refuse, or with `-wait` did not see the change made. |
| 2 | The command line is wrong. Nothing was sent. |
