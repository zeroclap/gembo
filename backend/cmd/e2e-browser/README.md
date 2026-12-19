# e2e-browser

The API the browser tests of the operator's app run against (issue #273, task 2 of epic #270; the app is in [`frontend/`](../../../frontend/README.md)).

```bash
cd backend
make e2e-browser SESSION_FILE=/tmp/gembo-session.json     # builds, then serves until interrupted
go run ./cmd/e2e-browser -h                               # flags
```

Needs `redis-server` (7+) in `PATH` and the binaries of `make e2e-browser-build` (done by the target). It needs no exchange or account credentials, no Postgres and no network.

## What it is

A stack of **real** parts over **recorded** data, with **two** users:

| Part | Real or not |
|---|---|
| `redis-server` | A throwaway one, as `e2e-public` starts it. |
| `market-data-collector` | The real one, built with the `e2ereplay` tag as `bin/e2e/market-data-collector-replay` and nothing else (the rule of [`e2e-public`](../e2e-public/README.md)). It replays each venue's own recording (`internal/exchanges/<venue>/testdata/fixtures`), so the markets, tickers and funding rates are the same on every run. |
| `arbitrage-worker` | The real one, from two venues up, so that opportunities exist. |
| The API | The real handler of `internal/service/api`, in this process, wired as `cmd/api` wires it: the JWT secret is made for the run, the token denylist is the Redis store's, and every request goes through `requireAuth`. It says it is `dev`, and takes the browser's session cookie from the origins of `-web-origin` (default `http://localhost:3000`; the Playwright tests name the app they start). |
| The users | Two, in memory (`internal/e2ebrowser/users.go`), because there is no Postgres: `operator@gembo.invalid`, which the tests sign in as, and `second@gembo.invalid`, for what one user never receives of another's (issue #275). Their passwords are made for the run. Neither may resume the order guard. |
| Venues | **None.** The registry holds the venues' ids and nothing that can reach one, so no route can read a venue (an order book, say). |

What it does not have, so that nothing a test does can send an order: an exchange credential, `account-data-collector`, `position-manager`, and a store of positions, deals, P&L or the order guard. The routes that need one answer as the API does without a database (`503`). A task of #270 that builds a screen on them gives the harness its store from the fake world of `internal/e2eprivate`, and not a new engine.

## The session file

Once the API answers, the command has written `-session-file` (mode 0600, in a directory made for the owner alone) and removes it when it stops:

```json
{"url": "http://127.0.0.1:18080", "email": "operator@gembo.invalid", "password": "…", "second": {"email": "second@gembo.invalid", "password": "…"}, "environment": "dev", "exchanges": ["aster", "binance", "bybit", "gate", "kucoin", "okx"]}
```

The passwords are in no log and no flag. The tests read the file (`frontend/e2e/support/stack.ts`).

## Stopping

`SIGINT` or `SIGTERM` stops the API, then the collector, the worker and Redis, and removes the session file. Anything that stops it by `SIGKILL` leaves them behind: give a supervisor a grace period (Playwright's `gracefulShutdown`). If a process of the stack dies, the command exits non-zero with the tail of its log, since a test that ran on part of a stack proves nothing.

Exit status: `0` stopped on request, `1` the stack could not start or a process of it died, `2` bad flags.
