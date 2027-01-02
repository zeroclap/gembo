# gembo-admin

The command line of Gembo's staff (issue #401): halting and resuming the
platform, deleting its market data, and the order guard's totals over all users.
It is a client of the admin API
(`admin-api`, issue #398) and of nothing else. It has no command of trading:
those are [`gembo`](../gembo/README.md)'s, which has none of these.

It is built from the same module as `gembo` (`cli/`) and shares its client,
sign-in and output, and like it links none of the backend's code. It has no
database, Redis or venue access, so everything it causes passes the admin API's
checks. It has no image: it runs on the machine of whoever uses it, built from
the checkout.

```
make build                                       # from cli/: bin/gembo and bin/gembo-admin
go run ./cmd/gembo-admin -h
```

## Who may use it

A user is staff when `users.is_staff` is set, which is off until given:
`create-user -staff`, or in the database. The admin API reads it on each request,
so taking it away ends what that user may do at once.

```sql
UPDATE users SET is_staff = true WHERE email = 'someone@example.com';
```

Users are still created and deleted, and their rights given, on the server
(`create-user`, `delete-user`, the database).

## Which API

The admin API is an API of its own, on an address of its own: port 8082 of the
trading host, on that machine alone unless its configuration says otherwise, so
it is reached through a tunnel. Name it once:

```
gembo-admin api add prod http://localhost:18082
gembo-admin api use prod                         # the current API
gembo-admin auth login                           # staff only
```

It works as `gembo`'s [Which API](../gembo/README.md#which-api) does: `-api`
takes a name or an address for one command, with neither nothing is sent, a run
that takes the current API says so on stderr, plain `http` is accepted only for
this machine, a session belongs to an address, and a token is sent only to the
API that issued it. A password is typed, or read from stdin with
`-password-stdin`, and never taken from a flag or the environment.

What differs:

- **Its files are its own.** The named APIs are in `admin-config.json` and the
  sessions in `admin-sessions.json`, beside `gembo`'s in the same directory
  (`GEMBO_CONFIG_DIR`, or `gembo` in the user's config directory). Nothing
  `gembo` was told to use, and no token it holds, is read.
- **It signs in to the admin API alone.** `auth login` asks the address what it
  is (`GET /v1/health`) before it asks for a password, and refuses one that is
  not the admin API.
- **Its sign-in is of the admin API only.** That token is not good at the trading
  API, nor the other way round.

## Commands

`-api`, `-json` and `-timeout` go before the command. A command's own flags go
before its arguments: `gembo-admin -json halt history -limit 5`.

| Command | What it does |
|---|---|
| `auth login [-email E] [-password-stdin]` | Signs in to the admin API and keeps the session. |
| `auth status` | The API in use and how it was chosen, who is signed in and until when. Asks the API whether it still accepts the session, and exits 1 unless it does. A user who is no longer staff is refused. |
| `auth logout [-all] [-everywhere]` | Asks the API to end the stored token of the API in use, or of every API, then forgets it. `-everywhere` ends every token of the user. |
| `api add NAME URL`, `api use NAME`, `api list`, `api current`, `api remove NAME` | Names admin APIs and picks the current one. None asks anything of an API. |
| `health` | Whether the admin API answers, and its environment (`GET /v1/health`). Needs no sign-in. Exits 1 when it does not answer or is another API. |
| `halt [-kind incident\|maintenance] [-message TEXT] [-back TIME\|WAIT] [-note TEXT] [-yes]` | Sets the kill switch for every user: nothing that opens or increases exposure is sent. A close is never held back. Asks once (`POST /v1/order-guard/halt`). |
| `halt change [-message TEXT] [-back TIME\|WAIT\|none] [-note TEXT] [-notify] [-yes]` | Changes the halt that holds, after asking; `-notify` tells every user again (`PATCH /v1/order-guard/halt`). |
| `halt show` | The halt that holds, its note, and what of all users can open once it ends (`GET /v1/order-guard/halt`). |
| `halt history [-limit 20]` | Every earlier halt, with who started and ended it (`GET /v1/order-guard/halts`). |
| `resume [-yes]` | Says how many waiting trades and entries by rules can then open, asks, and ends the halt (`POST /v1/order-guard/resume`). Whether anything is then sent still depends on the mode, the caps and the switch of each automatic path (`gembo guard`). |
| `guard totals [-watch]` | What is in use of the order guard's caps, counted over all users: open positions, notional on each venue and today's realized loss (`GET /v1/order-guard`). No user is shown these. |
| `flush [-yes]` | Asks, then deletes the market data Gembo keeps in Redis, for every user (`DELETE /v1/flush`), and says how many keys went. |

Every command that changes something asks first and names the API in the
question. With `-json` a command that asks refuses to run without `-yes`. Output,
`-json` errors and the exit statuses are `gembo`'s
([Output](../gembo/README.md#output)): 0 done, 1 failed or not confirmed, 2 a
wrong command line.

## The platform halt

Halting and resuming the whole platform are staff's (issue #398). A halt has a
**kind** (`incident`, the default, or `maintenance`), a **message** that every
user is told (the suggested text of the kind when none is given), a time trading
is **expected back** and a **note** that staff alone see.

```
gembo-admin halt -kind maintenance -message "Back by noon." -back 90m
gembo-admin halt change -back 2h -notify
gembo-admin resume
```

`halt` asks once, with the message; `-yes` does not ask. A halt the order guard
makes by itself, on the daily loss cap, tells users a general message and keeps
the figures in the note. Halting while halted changes nothing: `halt change`
changes it, and `-notify` tells users again. Every halt is kept (`halt history`).

A user reads of a halt its kind, message, since when and until when, never the
note or who halted ([`gembo guard`](../gembo/README.md)). What the caps are held
against, over all users, is staff's (`guard totals`), and a refusal by such a cap
names it and quotes no figure.

`resume` first says how many waiting trades and entries by rules can open, over
all users, and asks. A user who wants only their own trading to stop uses
[`gembo trading pause`](../gembo/README.md#pausing-your-own-trading), which
neither command here touches.

## Flush

`flush` deletes the market data in Redis, which the collectors and the arbitrage
worker write again (the funding history is read from the venues again), and
prints how many keys it deleted. Users' balances and position feed heartbeats
stay, so `position-manager` goes on with its automatic orders, and tokens that
were logged out stay logged out. Until it has been read again, the funding
history shows as pending in `gembo health`.
