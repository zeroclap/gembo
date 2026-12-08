# gembo

The operator's command line for Gembo's API (issue #71): positions, the order
guard's halt and resume, and flatten.

It is a thin client. It signs in with the API's own authentication and calls
its routes. It has no database, Redis or venue access, and it links none of
their code, so everything it causes passes the API's checks and then
`position-manager`'s order guard (`internal/pkg/orderguard`). `gembo` itself
sends no order: `positions open` and `positions close` ask, and
`position-manager` decides.

The logic is in `internal/gembocli`, which the tests drive against a fake API.

## Build and run

From `backend/`. It has no `make` target and no image: it runs on the
operator's machine.

```
go build -trimpath -ldflags="-s -w" -o bin/gembo ./cmd/gembo
go run ./cmd/gembo -h
```

## Sign-in

By environment variable only. A flag would put a secret in the shell history
and the process list.

| Variable | Meaning |
|---|---|
| `GEMBO_API_URL` | The API. Default `http://localhost:8080`. Plain `http` is accepted only for this machine (`localhost`, `127.0.0.1`, `::1`): reach any other API over `https`, or through a tunnel to localhost. Redirects are not followed. |
| `GEMBO_TOKEN` | A token the API issued. |
| `GEMBO_EMAIL`, `GEMBO_PASSWORD` | Used to sign in for this run when there is no token. |

`-api URL` overrides `GEMBO_API_URL`.

## Commands

`-api`, `-json` and `-timeout` go before the command. A command's own flags go
before its arguments: `gembo -json positions list -status open`.

| Command | What it does |
|---|---|
| `positions preflight` | Checks an open against both venues' limits (`POST /v1/positions/preflight-open`). Sends and creates nothing. Exits 1 when it cannot open. |
| `positions open` | Looks up the two accounts, runs the preflight, shows it with the order guard's mode and kill switch, asks, then creates the position (`POST /v1/positions`). |
| `positions list` | Lists positions: `-status open,closing`, `-symbol`. Says how long each `closing` one has been so. |
| `positions show ID` | One position and its orders, as Gembo stores them, with how long it has been `closing`. |
| `positions close ID` | Asks `position-manager` to close a position. |
| `guard` | The order guard as `position-manager` published it: mode, kill switch, automatic paths, each cap with what is in use. |
| `halt [-reason TEXT]` | Sets the kill switch: nothing that opens or increases exposure is sent. A close is never held back. |
| `resume` | Clears the kill switch. Whether anything is then sent still depends on the mode, the caps and the switch of each automatic path (`guard`). |
| `flatten [-stale-after 5m]` | Asks for every open or partially open position to be closed. |

Not here yet: `pnl` (issue #71 waits on #69 and #70, which give the API
something to report) and the environment commands (`gembo env`, M3).

### Open

```
gembo positions open -symbol BTC/USDT:USDT -long bybit -short okx -size 0.002
```

- `-size` is in base units (`-size-type quantity`, the default) or in money
  (`-size-type price`, floored to whole steps by the server).
- `-long-credential` and `-short-credential` name the accounts by ID. Without
  them the one credential stored for that exchange is used. With two or more
  the command stops and lists them: a guess would trade the wrong account.
- `-target-spread`, `-stop-loss-spread` and `-max-hold 4h` make a spread
  position. Without them it is a funding position.
- It asks `Create this position? [y/N]` on stderr. Only `y` or `yes` goes
  ahead: an empty answer or a closed stdin does not. `-yes` skips the question.
- A preflight that refuses creates nothing.
- It says when nothing will be sent: the guard's mode is `off` or `dry_run`,
  the kill switch is on, a cap is not set, or `position-manager` has not
  published its settings. The position is still created in those cases, and
  `position-manager` records the refusal on it (`positions show`).

### Close and flatten

A close is a request: the position becomes `closing`, and it is closed when
`position-manager` has closed both legs. Watch it with `positions show` or
`positions list -status open,partially_open,closing`.

`flatten` lists what it will close, asks, then requests each close and goes on
if one fails. A position that is still `pending` or `opening` cannot be closed
yet: it is reported, and `flatten` exits 1 so that a script does not take
"requested" for "flat". `flatten` does not halt. Run `halt` first to stop new
opens.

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

## Output

Readable text, or with `-json` the API's own `data` and nothing else on
stdout. Commands that ask a question (`positions open`, `flatten`) refuse
`-json` without `-yes`, because there is no room for the question. Prompts and
errors go to stderr. Text from the API, a venue or an operator is printed with
control characters replaced by `?`.

`positions open -json -yes` prints `{"preflight": ..., "position": ...}`;
`positions show -json` prints `{"position": ..., "orders": ...}`; `flatten
-json` prints one result per position, with `closing_for_seconds` for one that
was already `closing`.

## Exit status

| | |
|---|---|
| 0 | Done. |
| 1 | It failed, was not confirmed, or could not write its output; or `positions preflight` cannot open; or `flatten` left a position it could not close, or found one `closing` for longer than `-stale-after`. |
| 2 | The command line is wrong. Nothing was sent. |
