package api

// Everything the API serves can be done with gembo (issue #123) and, in the
// operator's browser, by the app in frontend/ (issues #270 and #272). A route is
// therefore accounted for twice, once for each client, and in each column it is
// on exactly one of three lists, so that a new route cannot go without a command
// or a browser entry point unnoticed (issues #141 and #272).
//
// The gembo column is below. The browser column, with the rule that makes it
// permanent, follows it, and the workflows that are not routes are in
// browser_workflows_test.go.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// coveredRoutes are the routes gembo exposes, each with the command that does.
var coveredRoutes = map[string]string{
	"GET /v1/arbitrage/funding":           "opportunities funding",
	"POST /v1/arbitrage/funding/simulate": "opportunities simulate funding",
	"GET /v1/arbitrage/spread":            "opportunities spread",
	"POST /v1/arbitrage/spread/simulate":  "opportunities simulate spread",

	"GET /v1/exchanges":                                   "exchanges",
	"GET /v1/exchanges/{exchange}/markets":                "markets EXCHANGE",
	"GET /v1/exchanges/{exchange}/markets/{symbol}":       "markets EXCHANGE SYMBOL",
	"GET /v1/tickers":                                     "tickers",
	"GET /v1/exchanges/{exchange}/tickers":                "tickers EXCHANGE",
	"GET /v1/exchanges/{exchange}/tickers/{symbol}":       "tickers EXCHANGE SYMBOL",
	"GET /v1/exchanges/{exchange}/funding-rates":          "funding-rates EXCHANGE",
	"GET /v1/exchanges/{exchange}/funding-rates/{symbol}": "funding-rates EXCHANGE SYMBOL",

	"GET /v1/account/credentials":             "credentials list",
	"POST /v1/account/credentials":            "credentials add",
	"PUT /v1/account/credentials/{id}":        "credentials update ID",
	"DELETE /v1/account/credentials/{id}":     "credentials remove ID",
	"POST /v1/account/credentials/{id}/check": "credentials check ID",
	"GET /v1/account/venue-accounts":          "accounts list",
	"PUT /v1/account/venue-accounts/{id}":     "accounts set ID",
	"POST /v1/account/venue-keys":             "accounts keys add",
	"DELETE /v1/account/venue-keys/{id}":      "accounts keys remove ID",
	"GET /v1/wallets":                         "wallets",
	"GET /v1/wallets/activity":                "wallets history",
	"PUT /v1/wallets/activity/{id}/purpose":   "wallets purpose ID",
	"GET /v1/wallets/networks":                "wallets networks",
	"GET /v1/wallets/addresses":               "wallets addresses",
	"GET /v1/transfers/plan":                  "transfers plan",
	"POST /v1/transfers":                      "transfers track",
	"GET /v1/transfers":                       "transfers list",
	"GET /v1/transfers/{id}":                  "transfers show ID",
	"POST /v1/transfers/{id}/match":           "transfers match ID RECORD",
	"POST /v1/transfers/{id}/confirm":         "transfers confirm ID",
	"POST /v1/transfers/{id}/cancel":          "transfers cancel ID",
	"GET /v1/rebalance":                       "rebalance",
	"PUT /v1/rebalance/settings/{coin}":       "rebalance set",
	"DELETE /v1/rebalance/settings/{coin}":    "rebalance clear",
	"GET /v1/moves/plan":                      "wallets move",
	"POST /v1/moves":                          "wallets move",
	"POST /v1/moves/{id}/continue":            "transfers continue ID",
	"POST /v1/moves/{id}/stop":                "transfers stop ID",
	"POST /v1/moves/{id}/resolve":             "transfers resolve ID",
	"POST /v1/moves/pause":                    "wallets pause",
	"DELETE /v1/moves/pause":                  "wallets resume",
	"GET /v1/move-limits":                     "wallets limits",
	"PUT /v1/move-limits/{coin}":              "wallets limits set",
	"DELETE /v1/move-limits/{coin}":           "wallets limits clear",
	"POST /v1/account/transfer-keys":          "accounts transfer-keys add",
	"DELETE /v1/account/transfer-keys/{id}":   "accounts transfer-keys remove ID",
	"GET /v1/balances":                        "balances",
	"GET /v1/exchanges/{exchange}/balances":   "balances -exchange E",

	"POST /v1/positions/preflight-open":       "positions preflight",
	"GET /v1/positions":                       "positions list",
	"GET /v1/positions/{id}":                  "positions show ID",
	"GET /v1/positions/{id}/margin/preview":   "positions add-margin -leg long|short ID AMOUNT|-to-distance PCT",
	"GET /v1/positions/{id}/margin/auto":      "positions auto-margin ID",
	"PUT /v1/positions/{id}/margin/auto":      "positions auto-margin ID on",
	"DELETE /v1/positions/{id}/margin/auto":   "positions auto-margin ID off",
	"GET /v1/positions/{id}/margin/close":     "positions margin-close ID",
	"PUT /v1/positions/{id}/margin/close":     "positions margin-close ID on",
	"DELETE /v1/positions/{id}/margin/close":  "positions margin-close ID off",
	"GET /v1/positions/{id}/orders":           "positions show ID",
	"POST /v1/positions/{id}/close":           "positions close ID, flatten",
	"POST /v1/positions/{id}/size":            "positions increase ID QTY, positions reduce ID QTY",
	"POST /v1/positions/{id}/margin":          "positions add-margin -leg long|short ID AMOUNT",
	"GET /v1/positions/{id}/margin-transfers": "positions show ID",
	"GET /v1/positions/{id}/funding":          "positions funding ID",
	"DELETE /v1/positions/{id}":               "positions delete ID",

	"POST /v1/deals":             "deals enter, positions open",
	"GET /v1/deals":              "deals list",
	"GET /v1/deals/report":       "deals report",
	"GET /v1/deals/{id}":         "deals show ID|POSITION_ID",
	"POST /v1/deals/{id}/cancel": "deals cancel ID",

	"GET /v1/work-orders":         "rules list",
	"POST /v1/work-orders":        "rules add POSITION_ID",
	"GET /v1/work-orders/{id}":    "rules show ID",
	"PUT /v1/work-orders/{id}":    "rules change ID",
	"DELETE /v1/work-orders/{id}": "rules cancel ID",

	"GET /v1/positions/{id}/pnl":            "pnl show ID",
	"GET /v1/positions/{id}/reconciliation": "pnl reconcile ID",
	"GET /v1/pnl/summary":                   "pnl summary",
	"GET /v1/pnl/reconciliation":            "pnl equity",
	"POST /v1/pnl/recompute":                "pnl recompute",

	"GET /v1/order-guard": "guard",

	// A user's pause of their own trading (#398).
	"GET /v1/trading/pause":    "trading status",
	"POST /v1/trading/pause":   "trading pause",
	"DELETE /v1/trading/pause": "trading resume",

	"POST /v1/auth/login":      "auth login",
	"POST /v1/auth/logout":     "auth logout",
	"POST /v1/auth/logout-all": "auth logout -everywhere",
	"GET /v1/account":          "auth status",

	"GET /v1/notifications":       "notifications list",
	"GET /v1/notifications/{id}":  "notifications show ID",
	"POST /v1/notifications/read": "notifications read ID...|-all",

	"GET /v1/notification-destinations":            "notifications channels list",
	"POST /v1/notification-destinations":           "notifications channels add webhook",
	"PUT /v1/notification-destinations/{id}":       "notifications channels update ID",
	"DELETE /v1/notification-destinations/{id}":    "notifications channels remove ID",
	"POST /v1/notification-destinations/{id}/test": "notifications channels test ID",

	"GET /v1/liquidation-warnings": "notifications liquidation-warnings",
	"PUT /v1/liquidation-warnings": "notifications liquidation-warnings -warn PCT -urgent PCT",

	"GET /v1/rule-warnings": "notifications rule-warnings",
	"PUT /v1/rule-warnings": "notifications rule-warnings -funding PCT -spread PCT",

	"GET /v1/health": "health",
}

// pendingRoutes are the routes that have no command yet, each with the number of
// the issue that will add it. Each is also on the checklist of issue #123.
var pendingRoutes = map[string]int{}

// notCountedRoutes are the routes that get no command, each with the reason.
var notCountedRoutes = map[string]string{
	"POST /v1/positions":         `the open without "enter", for a client that is not gembo: POST /v1/deals runs the same handler, and "gembo positions open" sends that`,
	"GET /v1/account/workspaces": "web UI only: the layout of its workspaces",
	"PUT /v1/account/workspaces": "web UI only: the layout of its workspaces",
	"/v1/arbitrage/ws":           `the web UI's live feed of one pair; "gembo opportunities ... -watch" shows the same data by polling`,
	// Halting and resuming the platform, and deleting its market data, are
	// staff's (issues #398, #401): "gembo-admin" does them at the admin API,
	// whose routes adminapi's TestTheRouteList covers, each with its command.
	"POST /v1/order-guard/halt":   refusesEveryUser,
	"POST /v1/order-guard/resume": refusesEveryUser,
	"DELETE /v1/flush":            refusesEveryUser,
	"POST /v1/auth/session":       `web UI only: signs the browser in with a cookie that no script can read (issue #275); gembo signs in with POST /v1/auth/login and keeps the token`,
	"GET /v1/auth/session":        `web UI only: who the browser's session is for, in which environment and until when; "gembo auth status" reads the same from its own token and GET /v1/account`,
}

// The browser column (issue #272, task 1 of epic #270). The app in frontend/ is
// the operator's browser workspace, and it is held to the same rule as gembo:
// every route has a browser entry point, or a stated reason. The rule is not
// tied to the epic: it stays after #270 closes, so that the browser's coverage
// cannot decay with the next route. A pull request that adds a route:
//
//   - adds the screen that completes it, with a browser test (frontend/e2e) that
//     does it and checks its outcome, and lists the route in browserCoveredRoutes; or
//   - puts it in browserPendingRoutes with the issue that will add it; or
//   - puts it in browserNotCountedRoutes with the reason the browser does not
//     have it.
//
// A workflow that is not a route (a command that waits, flattens or only
// changes where gembo sends its requests) is in browser_workflows_test.go.

// browserEntry is how an operator does what a route is for, in the browser.
type browserEntry struct {
	// Screen is the path in the app where the operator does it.
	Screen string
	// Test is the Playwright spec, relative to frontend/, that completes it
	// and checks its outcome. A route is counted as covered when an operator
	// can complete it and verify its outcome in the browser, not when a
	// screen calls it.
	Test string
}

// browserCoveredRoutes are the routes the browser serves an operator with, each
// with where and the test that shows it.
var browserCoveredRoutes = map[string]browserEntry{
	// Task 4, #275: the session. The browser signs in with POST /v1/auth/session
	// (the token goes into a cookie that no script can read), says who and where
	// it is signed in on every page, and signs out of one session or of all.
	"POST /v1/auth/session":    {Screen: "/login", Test: "e2e/session.spec.ts"},
	"GET /v1/auth/session":     {Screen: "/dashboard", Test: "e2e/session.spec.ts"},
	"GET /v1/account":          {Screen: "/account", Test: "e2e/session.spec.ts"},
	"POST /v1/auth/logout":     {Screen: "/account", Test: "e2e/session.spec.ts"},
	"POST /v1/auth/logout-all": {Screen: "/account", Test: "e2e/session.spec.ts"},

	// Task 5, #276: saved workspaces, credentials, balances and stable detail links.
	"GET /v1/account/workspaces":            {Screen: "/arbitrage", Test: "e2e/workspaces.spec.ts"},
	"PUT /v1/account/workspaces":            {Screen: "/arbitrage", Test: "e2e/workspaces.spec.ts"},
	"GET /v1/account/credentials":           {Screen: "/account", Test: "e2e/account-workflows.spec.ts"},
	"POST /v1/account/credentials":          {Screen: "/account", Test: "e2e/account-workflows.spec.ts"},
	"PUT /v1/account/credentials/{id}":      {Screen: "/account", Test: "e2e/account-workflows.spec.ts"},
	"DELETE /v1/account/credentials/{id}":   {Screen: "/account", Test: "e2e/account-workflows.spec.ts"},
	"GET /v1/balances":                      {Screen: "/dashboard", Test: "e2e/account-workflows.spec.ts"},
	"GET /v1/exchanges/{exchange}/balances": {Screen: "/dashboard", Test: "e2e/account-workflows.spec.ts"},
	"GET /v1/positions/{id}":                {Screen: "/positions/{id}", Test: "e2e/detail-links.spec.ts"},
	"GET /v1/deals/{id}":                    {Screen: "/deals/{id}", Test: "e2e/detail-links.spec.ts"},

	// #396, part 3: on every signed-in page, the platform's halt as users are
	// told it and the user's own pause. The guard's settings and caps have no
	// screen yet: they are #279's.
	"GET /v1/order-guard":      {Screen: "/dashboard", Test: "e2e/trading-pause.spec.ts"},
	"GET /v1/trading/pause":    {Screen: "/dashboard", Test: "e2e/trading-pause.spec.ts"},
	"POST /v1/trading/pause":   {Screen: "/dashboard", Test: "e2e/trading-pause.spec.ts"},
	"DELETE /v1/trading/pause": {Screen: "/dashboard", Test: "e2e/trading-pause.spec.ts"},
}

// browserPendingRoutes are the routes that have no browser entry point yet, each
// with the number of the issue, one of the tasks of epic #270, that will add it.
// A route leaves this list for browserCoveredRoutes with the browser test of its
// task, and the list is empty when the last task is done (issue #285).
var browserPendingRoutes = map[string]int{
	// Task 6, #277: market discovery and opportunity comparison.
	"GET /v1/exchanges":                                   277,
	"GET /v1/exchanges/{exchange}/markets":                277,
	"GET /v1/exchanges/{exchange}/markets/{symbol}":       277,
	"GET /v1/tickers":                                     277,
	"GET /v1/exchanges/{exchange}/tickers":                277,
	"GET /v1/exchanges/{exchange}/tickers/{symbol}":       277,
	"GET /v1/exchanges/{exchange}/funding-rates":          277,
	"GET /v1/exchanges/{exchange}/funding-rates/{symbol}": 277,
	"GET /v1/arbitrage/funding":                           277,
	"GET /v1/arbitrage/spread":                            277,

	// Task 7, #278: the selected-pair live feed (from #150).
	"/v1/arbitrage/ws": 278,

	// Task 8, #279: position and guard views, and Halt.
	"GET /v1/health":                 279,
	"GET /v1/positions":              279,
	"GET /v1/positions/{id}/orders":  279,
	"GET /v1/positions/{id}/funding": 279,

	// Task 9, #280: the evaluation ticket.
	"POST /v1/arbitrage/funding/simulate": 280,
	"POST /v1/arbitrage/spread/simulate":  280,
	"POST /v1/positions/preflight-open":   280,

	// Task 10, #281: enter now, arm and cancel deals. POST /v1/positions is the
	// open without "enter" and moves to the not-counted list as an alias of
	// POST /v1/deals, once a real-handler test shows that both share createPosition.
	"POST /v1/deals":             281,
	"POST /v1/deals/{id}/cancel": 281,
	"POST /v1/positions":         281,

	// Task 11, #282: position and operations actions.
	"POST /v1/positions/{id}/close":  282,
	"POST /v1/positions/{id}/size":   282,
	"POST /v1/positions/{id}/margin": 282,
	// What became of a transfer, beside the action that asks for it (#352).
	"GET /v1/positions/{id}/margin-transfers": 282,
	"GET /v1/positions/{id}/margin/preview":   282,
	"GET /v1/positions/{id}/margin/auto":      282,
	"PUT /v1/positions/{id}/margin/auto":      282,
	"DELETE /v1/positions/{id}/margin/auto":   282,
	"GET /v1/positions/{id}/margin/close":     282,
	"PUT /v1/positions/{id}/margin/close":     282,
	"DELETE /v1/positions/{id}/margin/close":  282,
	"DELETE /v1/positions/{id}":               282,

	// Task 12, #283: deals, P&L and reconciliation views.
	"GET /v1/deals":                         283,
	"GET /v1/deals/report":                  283,
	"GET /v1/positions/{id}/pnl":            283,
	"GET /v1/pnl/summary":                   283,
	"GET /v1/positions/{id}/reconciliation": 283,
	"GET /v1/pnl/reconciliation":            283,
	"POST /v1/pnl/recompute":                283, // stores every P&L again: shows what it changed, and asks first

	// Notifications (#354): the bell, the list and the pop-ups.
	"GET /v1/notifications":       355,
	"GET /v1/notifications/{id}":  355,
	"POST /v1/notifications/read": 355,
	// And where they are pushed (#358): adding a webhook takes its address, a
	// secret, under the rule of an exchange key.
	"GET /v1/notification-destinations":            355,
	"POST /v1/notification-destinations":           355,
	"PUT /v1/notification-destinations/{id}":       355,
	"DELETE /v1/notification-destinations/{id}":    355,
	"POST /v1/notification-destinations/{id}/test": 355,

	// Entry and exit by rules (#362): no task of #270 has its screens yet, so they
	// are under the epic that restores the browser.
	"GET /v1/work-orders":         270,
	"POST /v1/work-orders":        270,
	"GET /v1/work-orders/{id}":    270,
	"PUT /v1/work-orders/{id}":    270,
	"DELETE /v1/work-orders/{id}": 270,

	// The levels of liquidation warnings (#360), with the notifications.
	"GET /v1/liquidation-warnings": 355,
	"PUT /v1/liquidation-warnings": 355,

	// The distances at which a rule is close (#371), with the notifications.
	"GET /v1/rule-warnings": 355,
	"PUT /v1/rule-warnings": 355,

	// The accounts at the venues, their keys, wallets and movements (#374): the
	// wallets screen is task 9 of #344, after the browser work of #270.
	"POST /v1/account/credentials/{id}/check": 344,
	"GET /v1/account/venue-accounts":          344,
	"PUT /v1/account/venue-accounts/{id}":     344,
	"POST /v1/account/venue-keys":             344,
	"DELETE /v1/account/venue-keys/{id}":      344,
	"GET /v1/wallets":                         344,
	"GET /v1/wallets/activity":                344,
	"PUT /v1/wallets/activity/{id}/purpose":   344,
	"GET /v1/wallets/networks":                344,
	"GET /v1/wallets/addresses":               344,

	// Planning and following moves made by hand, and the rebalance (#382): their
	// screens are task 13 of #344.
	"GET /v1/transfers/plan":               344,
	"POST /v1/transfers":                   344,
	"GET /v1/transfers":                    344,
	"GET /v1/transfers/{id}":               344,
	"POST /v1/transfers/{id}/match":        344,
	"POST /v1/transfers/{id}/confirm":      344,
	"POST /v1/transfers/{id}/cancel":       344,
	"GET /v1/rebalance":                    344,
	"PUT /v1/rebalance/settings/{coin}":    344,
	"DELETE /v1/rebalance/settings/{coin}": 344,

	// Moves Gembo sends inside a venue (#384): their screen is task 19 of #344.
	"GET /v1/moves/plan":                    344,
	"POST /v1/moves":                        344,
	"POST /v1/moves/{id}/continue":          344,
	"POST /v1/moves/{id}/stop":              344,
	"POST /v1/moves/{id}/resolve":           344,
	"POST /v1/moves/pause":                  344,
	"DELETE /v1/moves/pause":                344,
	"GET /v1/move-limits":                   344,
	"PUT /v1/move-limits/{coin}":            344,
	"DELETE /v1/move-limits/{coin}":         344,
	"POST /v1/account/transfer-keys":        344,
	"DELETE /v1/account/transfer-keys/{id}": 344,
}

// refusesEveryUser is the reason neither client has halt, resume or flush of the
// private API: they are staff's, and the admin API is where they are done.
const refusesEveryUser = "refuses every user and says what to do instead: it is staff's, done with gembo-admin through the admin API, which the browser does not speak to (issues #398, #401)"

// proposedCLIOnly starts the reason of a route that the browser is proposed not
// to have: the owner confirms it on #270, and a route the owner wants in the
// browser stays on browserPendingRoutes with the task that builds it. Four were
// proposed in #272 (credential entry, P&L recompute, flush, and resuming the
// order guard) and the owner kept them in the browser. Resuming (#398) and flush
// (#401) have since become staff's, and credential entry and P&L recompute are
// covered or pending under the task that builds each, so nothing is proposed
// now.
const proposedCLIOnly = "CLI only, proposed for the owner to confirm on #270: "

// browserNotCountedRoutes are the routes the browser does not have, each with
// the reason. Every other route is built, or will be, by a task of #270. A route
// goes here only when the browser should not have it (a secret it should not
// hold, an operator's repair that is not a step of a trade), and the owner
// confirms it on #270 before it does.
var browserNotCountedRoutes = map[string]string{
	// The owner's decision on #398: the staff routes are not for the browser. Flush
	// became one of them with #401.
	"POST /v1/order-guard/halt":   refusesEveryUser,
	"POST /v1/order-guard/resume": refusesEveryUser,
	"DELETE /v1/flush":            refusesEveryUser,
	// The owner's decision on #275: no API token in the browser's JavaScript or
	// storage. Login hands the token to its caller, which is what gembo and
	// scripts need and what a page must not hold.
	"POST /v1/auth/login": `the browser signs in with POST /v1/auth/session, which keeps the token in an HttpOnly cookie: this route returns the token to the caller, for gembo and scripts (issue #275)`,
}

// ---- the checks -----------------------------------------------------------------

// routeColumn is what one client says about every route: the three lists a route
// is on for it.
type routeColumn struct {
	client     string            // "gembo" or "browser"
	entry      string            // what a covered route is listed with, in the messages: "its command"
	covered    map[string]string // route -> its command or entry point
	pending    map[string]int    // route -> the issue that will add it
	notCounted map[string]string // route -> the reason
	fix        string            // what to do about a route that is on no list
}

var gemboColumn = routeColumn{
	client:     "gembo",
	entry:      "its command",
	covered:    coveredRoutes,
	pending:    pendingRoutes,
	notCounted: notCountedRoutes,
	fix: "add its gembo command and list it in coveredRoutes, " +
		"or put it in pendingRoutes and on the checklist of issue #123, " +
		"or, if only the web UI needs it, in notCountedRoutes",
}

func browserColumn() routeColumn {
	screens := map[string]string{}
	for route, e := range browserCoveredRoutes {
		screens[route] = e.Screen
	}
	return routeColumn{
		client:     "browser",
		entry:      "its entry point",
		covered:    screens,
		pending:    browserPendingRoutes,
		notCounted: browserNotCountedRoutes,
		fix: "add the screen that completes it and a browser test, and list it in browserCoveredRoutes, " +
			"or put it in browserPendingRoutes with the issue that will add it, " +
			"or, if the browser should not have it, in browserNotCountedRoutes with the reason",
	}
}

// servedRoutes are the patterns of the route table, the one place a route is
// registered.
func servedRoutes() []string {
	var served []string
	for _, r := range NewHandler(nil, nil).routes() {
		served = append(served, r.pattern)
	}
	return served
}

func TestEveryRouteHasAGemboCommandOrAReason(t *testing.T) {
	for _, problem := range routeCoverageProblems(servedRoutes(), gemboColumn) {
		t.Error(problem)
	}
}

func TestEveryRouteHasABrowserEntryPointOrAReason(t *testing.T) {
	for _, problem := range routeCoverageProblems(servedRoutes(), browserColumn()) {
		t.Error(problem)
	}
}

// routeCoverageProblems says what is wrong with a client's lists, naming the
// route: one that is served and on no list or on several, one that is listed and
// not served, and an entry that does not say its command or entry point, issue
// or reason.
func routeCoverageProblems(served []string, col routeColumn) []string {
	var problems []string
	lists := map[string][]string{} // route -> the lists it is on
	add := func(route, list string, explained bool, missing string) {
		lists[route] = append(lists[route], list)
		if !explained {
			problems = append(problems, fmt.Sprintf("%s is on the %s %s list without %s", route, col.client, list, missing))
		}
	}
	for route, entry := range col.covered {
		add(route, "covered", strings.TrimSpace(entry) != "", col.entry)
	}
	for route, issue := range col.pending {
		add(route, "pending", issue > 0, "the issue that will add it")
	}
	for route, reason := range col.notCounted {
		add(route, "not-counted", strings.TrimSpace(reason) != "", "a reason")
	}

	for _, route := range served {
		switch on := lists[route]; len(on) {
		case 0:
			problems = append(problems, fmt.Sprintf("%s is on no %s list: %s", route, col.client, col.fix))
		case 1:
		default:
			problems = append(problems, fmt.Sprintf("%s is on %d %s lists, %s: keep it on one", route, len(on), col.client, strings.Join(on, " and ")))
		}
	}
	for route, on := range lists {
		if !slices.Contains(served, route) {
			problems = append(problems, fmt.Sprintf("%s is on the %s %s list and the API does not serve it: take it off", route, col.client, strings.Join(on, " and ")))
		}
	}
	slices.Sort(problems)
	return problems
}

// A route is counted as covered in the browser when an operator can complete it
// and verify the outcome there, so each entry names the browser test that does,
// and the test is there.
func TestBrowserCoveredRoutesNameATestThatIsThere(t *testing.T) {
	frontend, err := filepath.Abs(browserFrontend)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(frontend, "package.json")); os.IsNotExist(err) {
		t.Skip("there is no frontend at " + frontend)
	}
	for route, e := range browserCoveredRoutes {
		if !strings.HasPrefix(e.Screen, "/") {
			t.Errorf("%s: the screen %q is not a path in the app", route, e.Screen)
		}
		if !strings.HasPrefix(e.Test, "e2e/") || !strings.HasSuffix(e.Test, ".spec.ts") {
			t.Errorf("%s: the test %q is not a spec under frontend/e2e", route, e.Test)
			continue
		}
		if _, err := os.Stat(filepath.Join(frontend, filepath.FromSlash(e.Test))); err != nil {
			t.Errorf("%s: its browser test is not there: %v", route, err)
		}
	}
}

// browserFrontend is the app, beside the backend's module.
const browserFrontend = "../../../../frontend"

// The check itself fails on each thing it is there to catch, in both columns.
func TestRouteCoverageProblemsNamesTheRoute(t *testing.T) {
	const a, b = "GET /v1/a", "POST /v1/b"
	for _, tc := range []struct {
		name       string
		served     []string
		covered    map[string]string
		pending    map[string]int
		notCounted map[string]string
		want       []string // one per problem, each a part of it
	}{
		{
			name:    "each route on one list",
			served:  []string{a, b},
			covered: map[string]string{a: "a"},
			pending: map[string]int{b: 1},
		},
		{
			name:    "on no list",
			served:  []string{a, b},
			covered: map[string]string{a: "a"},
			want:    []string{b + " is on no %s list"},
		},
		{
			name:    "covered and pending",
			served:  []string{a},
			covered: map[string]string{a: "a"},
			pending: map[string]int{a: 1},
			want:    []string{a + " is on 2 %s lists, covered and pending"},
		},
		{
			name:       "covered and not counted",
			served:     []string{a},
			covered:    map[string]string{a: "a"},
			notCounted: map[string]string{a: "web UI only"},
			want:       []string{a + " is on 2 %s lists, covered and not-counted"},
		},
		{
			name:       "pending and not counted",
			served:     []string{a},
			pending:    map[string]int{a: 1},
			notCounted: map[string]string{a: "web UI only"},
			want:       []string{a + " is on 2 %s lists, pending and not-counted"},
		},
		{
			name:    "listed and no longer served",
			served:  []string{a},
			covered: map[string]string{a: "a", b: "b"},
			want:    []string{b + " is on the %s covered list and the API does not serve it"},
		},
		{
			name:    "pending and no longer served",
			served:  []string{a},
			covered: map[string]string{a: "a"},
			pending: map[string]int{b: 7},
			want:    []string{b + " is on the %s pending list and the API does not serve it"},
		},
		{
			name:       "entries that explain nothing",
			served:     []string{a, b, "GET /v1/c"},
			covered:    map[string]string{a: ""},
			pending:    map[string]int{b: 0},
			notCounted: map[string]string{"GET /v1/c": " "},
			want: []string{
				a + " is on the %s covered list without ENTRY",
				"GET /v1/c is on the %s not-counted list without a reason",
				b + " is on the %s pending list without the issue",
			},
		},
	} {
		for _, col := range []routeColumn{gemboColumn, browserColumn()} {
			t.Run(col.client+"/"+tc.name, func(t *testing.T) {
				got := routeCoverageProblems(tc.served, routeColumn{
					client: col.client, entry: col.entry, fix: col.fix,
					covered: tc.covered, pending: tc.pending, notCounted: tc.notCounted,
				})
				if len(got) != len(tc.want) {
					t.Fatalf("problems = %q, want %d", got, len(tc.want))
				}
				for i, want := range tc.want {
					want = strings.NewReplacer("ENTRY", col.entry).Replace(strings.ReplaceAll(want, "%s", col.client))
					if !strings.Contains(got[i], want) {
						t.Errorf("problem %d = %q, want it to say %q", i, got[i], want)
					}
				}
			})
		}
	}
}
