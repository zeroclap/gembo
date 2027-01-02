# e2e-browser

The API the browser tests of the operator's app run against (issue #273, task 2 of epic #270; the app is in [`frontend/`](../../../frontend/README.md)).

```bash
cd backend
make e2e-browser SESSION_FILE=/tmp/gembo-session.json     # builds, then serves until interrupted
go run ./cmd/e2e-browser -h                               # flags
```

Needs `redis-server` (7+) in `PATH` and the binaries of `make e2e-browser-build` (done by the target). It needs no exchange or account credentials, no Postgres and no network.

## What it is

A stack of **real** parts over **recorded** data, with **two** users and **one** member of staff:

| Part | Real or not |
|---|---|
| `redis-server` | A throwaway one, as `e2e-public` starts it. |
| `market-data-collector` | The real one, built with the `e2ereplay` tag as `bin/e2e/market-data-collector-replay` and nothing else (the rule of [`e2e-public`](../e2e-public/README.md)). It replays each venue's own recording (`internal/exchanges/<venue>/testdata/fixtures`), so the markets, tickers and funding rates are the same on every run. |
| `arbitrage-worker` | The real one, from two venues up, so that opportunities exist. |
| The API | The real handler of `internal/service/api`, in this process, wired as `cmd/api` wires it: the JWT secret is made for the run, the token denylist is the Redis store's, and every request goes through `requireAuth`. It says it is `dev`, and takes the browser's session cookie from the origins of `-web-origin` (default `http://localhost:3000`; the Playwright tests name the app they start). |
| The users | Three, in memory (`internal/e2ebrowser/users.go`), because there is no Postgres: `operator@gembo.invalid`, which the tests sign in as; `second@gembo.invalid`, for what one user never receives of another's (issue #275); and `staff@gembo.invalid`, who halts the platform. Their passwords are made for the run. Only the third is staff, and no test signs the app in as it. |
| The order guard | `e2eprivate.GuardRecords`, the guard's store of the fake world, in memory (issue #396): the platform's halt, each user's pause, and two open positions of the operator, which are only counted. The API serves `GET /v1/order-guard` and the pause's routes over it. No guard decides anything here, since nothing is sent. |
| The admin API | The real handler of `internal/service/adminapi`, on a listener of its own (`-control-listen`), with a signing secret of its own. A test halts and resumes the platform through it, as staff do. The app never speaks to it. |
| Venues | **None.** The registry holds the venues' ids and nothing that can reach one, so no route can read a venue (an order book, say). |

What it does not have, so that nothing a test does can send an order: an exchange credential, `account-data-collector`, `position-manager`, and a store of positions, deals or P&L. The routes that need one answer as the API does without a database (`503`); the routes of the guard and the pause are the exception, over the records above. A task of #270 that builds a screen on one gives the harness its store from the fake world of `internal/e2eprivate`, and not a new engine.

## What only a test switches

The control listener also takes two requests that no API has:

| Request | Effect |
|---|---|
| `PUT /harness/browser-trading` `{"on": true}` | Serves the guard and session routes with the browser order switch on, or off. It is off when a run starts. |
| `POST /harness/reset` | Switches it off, ends any halt and every pause, so that a test leaves nothing for the next one. |

## The session file

Once the API answers, the command has written `-session-file` (mode 0600, in a directory made for the owner alone) and removes it when it stops:

```json
{"url": "http://127.0.0.1:18080", "email": "operator@gembo.invalid", "password": "…", "second": {"email": "second@gembo.invalid", "password": "…"}, "environment": "dev", "exchanges": ["aster", "binance", "bybit", "gate", "okx"], "control_url": "http://127.0.0.1:41233", "staff": {"email": "staff@gembo.invalid", "password": "…"}}
```

The passwords are in no log and no flag. The tests read the file (`frontend/e2e/support/stack.ts`).

## Stopping

`SIGINT` or `SIGTERM` stops the API, then the collector, the worker and Redis, and removes the session file. Anything that stops it by `SIGKILL` leaves them behind: give a supervisor a grace period (Playwright's `gracefulShutdown`). If a process of the stack dies, the command exits non-zero with the tail of its log, since a test that ran on part of a stack proves nothing.

Exit status: `0` stopped on request, `1` the stack could not start or a process of it died, `2` bad flags.
