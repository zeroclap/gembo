# Gembo web app

The operator's browser workspace for Gembo: a private Next.js app (Next 16, React 19, Tailwind v4, shadcn/ui) that is a client of Gembo's API, as `gembo` is. It is being restored under [epic #270](https://github.com/zeroclap/gembo/issues/270) to cover every operator workflow; `gembo` stays for scripts, CI and direct operator access.

**What it does not do yet.** It is a client of the API and decides nothing: trading decisions, permissions and the order guard stay in the backend. Its order-sending screens are built behind the owner's sign-off on #270 ([#281](https://github.com/zeroclap/gembo/issues/281)), and the API refuses their orders from a browser session unless its browser order switch is on ([Trading from the browser](#trading-from-the-browser)). Nothing here authorizes live trading or a production deployment ([#158](https://github.com/zeroclap/gembo/issues/158)).

## In a release

The app is part of the trading stack's release: an image of Next's own server ([`Dockerfile`](Dockerfile)) behind an edge that sends `/api/` to the API, reached through a tunnel to the host ([release README](../backend/deployments/release/README.md#the-web-app-issue-396)). A release builds no gallery and nothing about where it runs. Its Node version is `.nvmrc`'s, and the release tests fail when the two differ.

## Which route has a screen

Every API route has a browser entry point, or a stated reason, and every `gembo` workflow has a browser task or a stated reason (issue #272). The lists are Go tests, so a pull request that adds a route cannot go without one:

- `backend/internal/service/api/route_coverage_test.go`: the routes. A route is **covered** when an operator can complete it in the browser and a test in `e2e/` shows it, **pending** with the issue of #270 that builds it, or **not counted** with the reason the browser does not have it. The same rule holds after #270 closes.
- `backend/internal/service/api/browser_workflows_test.go`: the workflows of `gembo` that are not routes (waits, flatten, the `api` commands, `-watch`), with the task that builds each, checked against the command table of `cli/cmd/gembo/README.md`.

A route you add to the app moves from pending to covered together with the browser test that does it.

## Setup from a clean checkout

You need the Node version in [`.nvmrc`](.nvmrc) (`engines` in `package.json` refuses another major) and npm. Every dependency is at an exact version, `package-lock.json` is the record, and `npm ci` is the install:

```bash
cd frontend
nvm use            # or any way to get the version in .nvmrc
npm ci
npm run lint
npm run typecheck
npm run test:unit
npm run build
```

The app's font, Public Sans, is a file in [`app/fonts`](app/fonts), so neither a build nor a page fetches anything from another site (see [Content Security Policy](#content-security-policy)).

### Settings

Nothing about where the app runs is committed. What differs between machines is read from the environment:

| Variable | Read by | Meaning |
|---|---|---|
| `GEMBO_API_URL` | `next build`, `next dev` | The origin of the Gembo API that `/api` is forwarded to. Default `http://localhost:8080`. It is fixed when the app is built: `next start` does not read it again, so build for the API you serve with. |
| `GEMBO_DEV_ORIGINS` | `next dev` | Hostnames other than `localhost`, comma-separated, that may open the dev server, such as a tailnet name. |
| `GEMBO_WEB_ORIGINS` | the **API**, not the app | The origin the app is opened at, such as `http://localhost:3000` (comma-separated for several). The API issues a session cookie to a request from these origins and to none other; with none set, nobody can sign in from the browser. `http` is accepted only for `localhost` and loopback addresses, since the cookie is `Secure`. |
| `E2E_API_PORT`, `E2E_APP_PORT` | `npm run test:e2e` | Ports of the harness and of the app under test. Default 18080 and 13000. |
| `E2E_CHROMIUM_PATH` | `npm run test:e2e` | A browser to drive instead of the one Playwright downloads. |
| `GEMBO_GALLERY` | `next build` | `1` builds the gallery of the shared components at `/gallery`. The dev server always has it, and a release build never does. The browser tests set it. |
| `GEMBO_STANDALONE` | `next build` | `1` writes the self-contained server the release image runs. |

### Against a private local stack

The app signs in to a Gembo API with the account of an operator. Two ways to have one on your machine:

**1. The harness: recorded market data, no database, no keys.** The same stack as the browser tests (below), kept running for you to use by hand. It replays the venues' recordings behind the real collector, worker and API handlers, and has one user. Needs Go and `redis-server`:

```bash
cd backend
make e2e-browser SESSION_FILE=/tmp/gembo-session.json E2E_BROWSER_ARGS="-listen 127.0.0.1:18080 -web-origin http://localhost:3000"
# in another terminal, once it says it is serving:
cat /tmp/gembo-session.json        # the emails and the passwords of this run
cd ../frontend
GEMBO_API_URL=http://127.0.0.1:18080 npm run dev
```

It says it is `dev`, has two users (the second is for the tests of what one user never receives of another's) and a member of staff who halts the platform through the admin API, and serves markets, tickers, funding rates, opportunities, balances, credentials, workspaces, the platform's halt and the pause of your own trading. Positions, deals and P&L answer as the API does without a database (`503`), since the harness has no store for them yet. It sends no order and reads no venue.

**2. The full stack, as the backend's README sets it up** ([Getting started](../README.md#getting-started)): Redis, Postgres, the collector, `arbitrage-worker` and `api` from `backend/` (or `make docker-up`), then a user with `go run ./cmd/create-user -email … -password …`, `GEMBO_WEB_ORIGINS=http://localhost:3000` for the `api`, and `GEMBO_API_URL=http://localhost:8080 npm run dev`. This is the stack that holds positions and the order guard. Use `GEMBO_ENV=dev` and no real exchange credentials unless you mean to trade: the API refuses to send an order with the guard `off`, which is how the repository ships.

## Browser tests

```bash
cd frontend
npx playwright install chromium     # once, with --with-deps on a machine that has none of its libraries
npm run test:e2e
```

`npm run test:e2e` is the whole of it: Playwright builds and starts the harness (`backend/cmd/e2e-browser`, its package is `backend/internal/e2ebrowser`) and the app built for production against it, runs the tests in `e2e/` in Chromium, and stops both. It needs the Go toolchain and `redis-server`. The first run also builds the Go binaries and the app, which takes a few minutes on a cold cache; later runs take well under a minute.

- **Real handlers, recorded data.** The API is Gembo's own handler. The data is what `market-data-collector` and `arbitrage-worker` stored from the recordings that `make test-integration` writes for each venue (`internal/exchanges/<venue>/testdata/fixtures`), so it is the same on every run. A task that builds a screen on positions, deals or the guard gives the harness its store from the fake world of `internal/e2eprivate`, not a new engine.
- **No live orders, no production.** The harness uses synthetic credentials and balance readings, runs no `position-manager`, and reads no venue. The user is made for the run, with a password that is written to a file for the owner alone (`.e2e/`, git-ignored) and removed when it stops.
- **A test that opens a page watches it** (`e2e/support/watch.ts`): a CSP violation, a script error, an error in the console, a failed request or an unexpected `4xx`/`5xx` from the API fails it. A test of a screen whose route the harness cannot serve says which answers it expects.
- Traces are off. Run a failing test again with `npx playwright test --trace on e2e/…`.

`e2e/smoke.spec.ts` is the smoke test: the app loads and an operator signs in.

`e2e/session.spec.ts` is the session (below): what holds it, what ends it, what a second user or environment never receives, and what another origin cannot do. It is what makes `POST` and `GET /v1/auth/session`, `GET /v1/account` and the two logouts covered in the route lists.

`e2e/trading-switch.spec.ts` runs with the browser order switch off, as the harness does: the app offers no order and says why, the API refuses one made past the screens, and a refusal is shown in the API's words.

The frame, which every signed-in page has, runs three times: as the other tests, on a phone size (`phone`) and in the dark theme (`dark`).

- `e2e/frame.spec.ts`: the menus and the navigation show only what exists, the theme, the session states, "not found", and accessibility (WCAG 2.1 A and AA, with axe).
- `e2e/trading-pause.spec.ts`: pausing and resuming your own trading, each read back; a refusal in the API's words; no answer shown as not known; and the platform's halt as a user is told it, set by staff through the harness's admin API.
- `e2e/gallery.spec.ts`: the gallery of shared components passes the contrast check in both themes.

`e2e/pair-picker.spec.ts` reads the opportunities the API serves as `lib/wire.ts` says they are shaped (a row for a pair, its funding part nested in it): the pair picker lists them with no script error. It is a guard on the wire types and does not cover a route, which waits for the screen of #277.

## Wire types

`lib/wire.ts` is the one module of what the app sends to the API and reads from it (issue #274). It holds only the fields a screen reads, with the JSON names and types the backend writes, and `backend/internal/service/api/frontend_wire_test.go` checks it against the backend's `internal/domain` in the backend job, as `gembocli_wire_test.go` does for the CLI: a field renamed in the API, a type changed, a value of a status that is added or removed, or a type here with nothing behind it fails there. A change to `lib/wire.ts` runs that job too.

- Add a field with the name and type the backend writes it with: a decimal is a `string`, a decimal the API can leave unknown is `string | null`, a field the API leaves out when empty is `field?:`. Then pair a new interface, union or constant in `defaultWirePairs` of the test, which says what it is read from.
- The file holds interfaces, unions of strings and string constants, and nothing else (its header says what exactly): the test reads it without running TypeScript, and fails on what it does not read.
- A screen does no arithmetic on figures, and the code that still does is named in the header of the file with the task of #270 that removes it.
- The messages of the live feed are not in it yet: they join it with #278.

## The frame

Every signed-in page is inside one frame (`components/frame`): the top bar and the account menu, or on a phone the header and the tabs; and the bands under the top.

- **Pause trading** is on every signed-in page. It stops what opens or adds to your own positions, and closes nothing. It asks once, sends, and then reads the pause back: what it says happened is what the read says, and with no answer it says that it does not know (`lib/pause-outcome.ts`). Pausing works from any session; resuming is refused while the browser order switch is off, and the app shows the API's reason.
- **A halt of the platform** is shown with the message, the kind, since when and when trading is expected back. Halting and resuming the platform have no screen here: they are staff's, through the admin API.
- **Figures** are drawn by one component (`components/ui/figure.tsx`), in one of its states: loading, current, old, unknown or unavailable. It rounds the API's decimal as text (`lib/decimal-text.ts`), never through floating point. An unknown figure is a dash with its reason, never a zero.
- **The gallery** (`/gallery`) shows the shared components and their states. It exists in development and in test builds only.

## The session

The app holds no token (issue #275). The API sets the session as a cookie that no script on the page can read, and the app asks it who is signed in:

- **Sign-in** is `POST /v1/auth/session`: the checks and the token of `POST /v1/auth/login`, but the token goes into `__Host-gembo_session` (`HttpOnly`, `Secure`, `SameSite=Strict`, `Path=/`) and the reply says only who, which environment and until when. `POST /v1/auth/login`, which hands the token to its caller, is for `gembo` and scripts and is not used here. Browsers keep a `Secure` cookie from `http://localhost` and `http://127.0.0.1` (Chromium and Firefox do; Safari does not, so use another browser for a local stack).
- **Same origin.** The app reaches the API through its own `/api` (`next.config.ts`), so the cookie is sent without any cross-origin setting. The API takes the cookie only from the origins it was given (`GEMBO_WEB_ORIGINS`) and refuses a write or a WebSocket upgrade from any other, because a browser sends the cookie whoever asked it to. The live feed opens at the app's own `/api/v1/arbitrage/ws`: Next forwards the upgrade.
- **What the app knows** is in `lib/session.ts`: signed in (with who, where and until when), signed out (and whether the session expired or was ended), or unable to check. A 401 from any request signs the app out; a 503 from the check does not, and the app says that what it shows is not verified until it can ask again. It asks every 30 s, when the tab is shown, when the network returns, at the time the session expires, and when another tab signs in or out.
- **A change of who or where** (a sign-in or sign-out in this tab or another, another user, another environment) cancels what is in flight, empties the query cache, forgets what the app keeps in the browser (`lib/client-state.ts` removes data left by earlier versions) and builds the screens again from nothing.
- **The environment** (`DEV`, `CI`, `PROD`) and the user are on every screen, as the API says them (`GET /v1/health` before sign-in, the session after). The app never infers the environment from the address it was opened at.
- **No service worker, no cache.** An older version cached the API's replies and served them when the network failed. `public/sw.js` is now a worker that deletes every cache and unregisters itself, for the browsers that still have the old one; the app does the same when it loads. Remove the file once installs have had time to update.

## Trading from the browser

The API holds the switch (`server.browser_trading`, `GEMBO_BROWSER_TRADING` for the **API**, off by default; issue #396), not the app. Off, it refuses from a browser session whatever sends or arms an order, switches a protection on or ends a pause of trading. The session reply says so (`permissions`), and the app then turns Open, Close and Modify off and shows the API's reason. A refusal of anything else is shown in the API's words too. `gembo` is not affected.

## Workspaces and account workflows

- Open an opportunity through its symbol and venue link on `/arbitrage`. The link can be opened separately from the account’s saved workspaces. Use **Add to workspaces** to add a linked opportunity, and **Save workspaces** to replace the server’s list. A failed save keeps the draft in memory for retry during the same session.
- Position and deal links open their own detail pages by ID. A link opened while signed out resumes after sign-in.
- When to enter a funding pair is shown in the pair picker and on `/arbitrage`, and what leaving comes to on an open funding position, there and on its own page (issue #366). The API works all of it out. A simulation takes an entry time and marks the charges that a shorter hold avoids. `e2e/funding-timing.spec.ts` covers them.
- `/account` lists exchange credentials and supports editing the title, choosing the default, adding or rotating the key, and confirmed removal. If the removal response is lost, **Check again** reads the credential list before another removal can be attempted.
- `/dashboard` shows each credential’s balance reading and its age. The venue filter reads the selected venue from the API.

`e2e/workspaces.spec.ts`, `e2e/detail-links.spec.ts`, and `e2e/account-workflows.spec.ts` exercise these workflows against the browser harness.

## Content Security Policy

Every page is served with a strict policy (`lib/csp.ts`, set by `proxy.ts`): scripts run only with the nonce of the request, there is no inline script without it and no third-party origin, and nothing can be framed or submit a form elsewhere. A nonce is made for each request, so every page is rendered on the request (`app/layout.tsx`). `e2e/csp.spec.ts` checks the header on the page as served, and that injected markup does not run. A new script, style or connection to another origin is a change to that policy, in review, not a setting.

`proxy.ts` is what Next 16 calls what used to be `middleware.ts`. Read `node_modules/next/dist/docs/` before writing code that touches routing, rendering or headers: this is not the Next.js of older documentation.

## Layout

```
app/          routes (App Router), the root layout and the font
components/   screens, the frame (components/frame) and shared components (components/ui)
hooks/        data and feed hooks
lib/          API client, wire types (wire.ts), formatting, the CSP
e2e/          Playwright tests and their support
proxy.ts      the nonce and the Content Security Policy of each page
```
