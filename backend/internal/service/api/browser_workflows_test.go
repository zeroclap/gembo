package api

// The workflow inventory of the browser (issue #272, task 1 of epic #270).
//
// route_coverage_test.go accounts for every route. Not everything an operator
// does with gembo is a route: a command can ask for several of them, wait for a
// result, check one against another, or only change where gembo sends its
// requests. Each is listed here with the task of #270 that gives the browser its
// path, or the reason the browser does not have it. "No operator workflow
// requires falling back to the CLI" (the epic's done-when) is read from this
// table and from the lists of routes: what is left on the CLI is on a list with
// a reason the owner has seen.
//
// A row of kind "command" or "local" is a row of the Commands table in
// cli/cmd/gembo/README.md, and the test below fails on a command of that table
// with no row, and on a row whose command is no longer there, so that a new
// gembo command cannot go without a browser task or a reason. Like the rest of
// the CLI's contract tests it runs with the backend job, so a pull request that
// changes only cli/ finds out on main.

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

type workflowKind string

const (
	// commandWorkflow is a command of the README's table that asks the API.
	commandWorkflow workflowKind = "command"
	// localWorkflow is a command of the table that asks no API: it changes what
	// gembo is set to send to, on this machine.
	localWorkflow workflowKind = "local"
	// compositeWorkflow is something gembo does for the operator that is not a
	// command of its own: a flag that waits, watches or checks, or the way it
	// assembles an open from several requests.
	compositeWorkflow workflowKind = "composite"
)

// browserWorkflow is one thing an operator does with gembo and where it goes in
// the browser: to a task of epic #270, or, with a reason, nowhere.
type browserWorkflow struct {
	// name is the command as the README's table starts it ("positions open"),
	// or, for a composite, what it is called here.
	name string
	kind workflowKind
	// what the operator does, in a line.
	what string
	// task is the issue, one of the tasks of #270, that gives the browser a
	// path to it. Its tests are what makes the workflow counted as covered.
	task int
	// cliOnly is the reason the browser does not have it, proposed to the owner
	// to confirm on #270 (proposedCLIOnly), when there is no task.
	cliOnly string
	// routes are the routes this workflow alone needs, which route_coverage_test
	// must then agree with: on the browser's covered or pending list under the
	// same task, or on its not-counted list when the workflow is CLI only. A
	// route that more than one workflow uses is left out here.
	routes []string
}

// staffOnly is why the browser has no command of the admin API (issue #398).
const staffOnly = "CLI only: staff, through the admin API, which the browser does not speak to (issue #398)"

// gemboWorkflows is every workflow of gembo and its place in the browser.
var gemboWorkflows = []browserWorkflow{
	// ---- Access and accounts
	{name: "auth login", kind: commandWorkflow, task: 275, routes: []string{"POST /v1/auth/session"},
		what: "sign in to an API with an email and a password; the browser's session is a cookie that no script can read, so it signs in with POST /v1/auth/session and not with the route that hands the token to its caller"},
	{name: "auth status", kind: commandWorkflow, task: 275, routes: []string{"GET /v1/account", "GET /v1/auth/session"},
		what: "who is signed in, until when, and whether the API still accepts the session"},
	{name: "auth logout", kind: commandWorkflow, task: 275, routes: []string{"POST /v1/auth/logout", "POST /v1/auth/logout-all"},
		what: "end this session at the API, or every session of the user (-everywhere); -all, every stored API's, has no counterpart: the browser has one origin and one environment"},
	{name: "api add", kind: localWorkflow, task: 275,
		what: "name an API. The browser is configured with one environment per private origin and shows it (#275); a switcher between several is built only if the owner asks for one on #270"},
	{name: "api use", kind: localWorkflow, task: 275,
		what: "choose the current API (see api add)"},
	{name: "api list", kind: localWorkflow, task: 275,
		what: "the named APIs and who is signed in to each (see api add)"},
	{name: "api current", kind: localWorkflow, task: 275,
		what: "the API in use: the browser shows its environment and user at all times, as the API states them"},
	{name: "api remove", kind: localWorkflow, task: 275,
		what: "forget a name (see api add)"},
	{name: "credentials list", kind: commandWorkflow, task: 276, routes: []string{"GET /v1/account/credentials"},
		what: "the exchange accounts stored for the user, never a secret"},
	{name: "credentials add", kind: commandWorkflow, task: 276, routes: []string{"POST /v1/account/credentials"},
		what: "store an exchange API key, which gembo asks for without echo and never from a flag: in the browser, the key, secret and passphrase appear in no log, URL, cached form state or error"},
	{name: "credentials update", kind: commandWorkflow, task: 276,
		what: "change an account's title or default (PUT /v1/account/credentials/{id}); the new key (-new-key) is its own workflow below"},
	{name: "credentials update -new-key", kind: compositeWorkflow, task: 276,
		what: "replace an account's key, under the same rule as adding one"},
	{name: "credentials remove", kind: commandWorkflow, task: 276, routes: []string{"DELETE /v1/account/credentials/{id}"},
		what: "ask, then forget an account and its key"},
	{name: "credentials check", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/account/credentials/{id}/check"},
		what: "ask the venue whose a key is and what it may do"},
	{name: "accounts list", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/account/venue-accounts"},
		what: "the accounts at the venues, their keys, and what can be done with each"},
	{name: "accounts set", kind: commandWorkflow, task: 344, routes: []string{"PUT /v1/account/venue-accounts/{id}"},
		what: "name an account, and say what the venue does not: its kind and master account"},
	{name: "accounts keys add", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/account/venue-keys"},
		what: "store a read-only key, under the same rule as adding a credential"},
	{name: "accounts keys remove", kind: commandWorkflow, task: 344, routes: []string{"DELETE /v1/account/venue-keys/{id}"},
		what: "ask, then forget a read-only key"},
	{name: "wallets", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/wallets"},
		what: "what every wallet of every account holds, and what is not known"},
	{name: "wallets history", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/wallets/activity"},
		what: "every move of money and each day's trading, with filters, and what was not read"},
	{name: "wallets purpose", kind: commandWorkflow, task: 344, routes: []string{"PUT /v1/wallets/activity/{id}/purpose"},
		what: "say what a move was for"},
	{name: "wallets networks", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/wallets/networks"},
		what: "the routes of a coin between venues: open or why not, fee and minimum"},
	{name: "wallets addresses", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/wallets/addresses"},
		what: "each account's deposit addresses, by verified network"},
	{name: "transfers plan", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/transfers/plan"},
		what: "how to move a coin between accounts by hand: network, fee, steps, and what every account holds after"},
	{name: "transfers track", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/transfers"},
		what: "follow a move made by hand until it arrives"},
	{name: "transfers list", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/transfers"},
		what: "the moves that are followed"},
	{name: "transfers show", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/transfers/{id}"},
		what: "one move: its steps and the venues' records of it"},
	{name: "transfers match", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/transfers/{id}/match"},
		what: "say which record is a move's, when more than one fits"},
	{name: "transfers confirm", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/transfers/{id}/confirm"},
		what: "say that a move arrived, where no venue lists an arrival"},
	{name: "transfers cancel", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/transfers/{id}/cancel"},
		what: "stop following a move"},
	{name: "wallets move", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/moves/plan", "POST /v1/moves"},
		what: "have Gembo move a coin inside a venue: every call and whose key makes it, the limits and the holdings after, then a confirmation"},
	{name: "wallets limits", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/move-limits"},
		what: "what the user's moves are held to, what was used today, and whether the server sends"},
	{name: "wallets limits set", kind: commandWorkflow, task: 344, routes: []string{"PUT /v1/move-limits/{coin}"},
		what: "set a coin's limits"},
	{name: "wallets limits clear", kind: commandWorkflow, task: 344, routes: []string{"DELETE /v1/move-limits/{coin}"},
		what: "remove a coin's limits, so that none of it is moved"},
	{name: "wallets pause", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/moves/pause"},
		what: "hold the user's own moves"},
	{name: "wallets resume", kind: commandWorkflow, task: 344, routes: []string{"DELETE /v1/moves/pause"},
		what: "let the user's moves be sent again"},
	{name: "transfers continue", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/moves/{id}/continue"},
		what: "confirm again what is left of a move that stopped"},
	{name: "transfers stop", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/moves/{id}/stop"},
		what: "send nothing more of a move"},
	{name: "transfers resolve", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/moves/{id}/resolve"},
		what: "say what became of a call whose outcome is not known"},
	{name: "accounts transfer-keys add", kind: commandWorkflow, task: 344, routes: []string{"POST /v1/account/transfer-keys"},
		what: "store the key that may move money of an account, under the same rule as adding a credential"},
	{name: "accounts transfer-keys remove", kind: commandWorkflow, task: 344, routes: []string{"DELETE /v1/account/transfer-keys/{id}"},
		what: "ask, then forget a transfer key"},
	{name: "rebalance", kind: commandWorkflow, task: 344, routes: []string{"GET /v1/rebalance"},
		what: "how far each venue has drifted from its share of a coin, and the moves that would fix it"},
	{name: "rebalance set", kind: commandWorkflow, task: 344, routes: []string{"PUT /v1/rebalance/settings/{coin}"},
		what: "a coin's share per venue, its buffer and drift thresholds"},
	{name: "rebalance clear", kind: commandWorkflow, task: 344, routes: []string{"DELETE /v1/rebalance/settings/{coin}"},
		what: "forget a coin's targets"},
	{name: "balances", kind: commandWorkflow, task: 276, routes: []string{"GET /v1/balances", "GET /v1/exchanges/{exchange}/balances"},
		what: "what each account holds, and how old each reading is (-stale-after marks an old one)"},

	// ---- Markets and opportunities
	{name: "exchanges", kind: commandWorkflow, task: 277, routes: []string{"GET /v1/exchanges"},
		what: "the exchanges the API serves market data for"},
	{name: "markets", kind: commandWorkflow, task: 277, routes: []string{"GET /v1/exchanges/{exchange}/markets", "GET /v1/exchanges/{exchange}/markets/{symbol}"},
		what: "an exchange's contracts, or one in full"},
	{name: "tickers", kind: commandWorkflow, task: 277, routes: []string{"GET /v1/tickers", "GET /v1/exchanges/{exchange}/tickers", "GET /v1/exchanges/{exchange}/tickers/{symbol}"},
		what: "bid, ask, last price and each quote's age, of every exchange, of one, or of one contract"},
	{name: "funding-rates", kind: commandWorkflow, task: 277, routes: []string{"GET /v1/exchanges/{exchange}/funding-rates", "GET /v1/exchanges/{exchange}/funding-rates/{symbol}"},
		what: "funding rates with their interval, next funding time and each reading's age"},
	{name: "opportunities funding", kind: commandWorkflow, task: 277, routes: []string{"GET /v1/arbitrage/funding"},
		what: "the funding opportunities, ranked, with what each pair paid, quote ages, liquidity, and entry and exit costs"},
	{name: "opportunities spread", kind: commandWorkflow, task: 277, routes: []string{"GET /v1/arbitrage/spread"},
		what: "the spread opportunities, ranked"},
	{name: "REF of an opportunity", kind: compositeWorkflow, task: 276,
		what: "a short name for one opportunity, which gembo resolves itself; the browser has a stable link to an opportunity, a position and a deal"},
	{name: "-watch of market views", kind: compositeWorkflow, task: 277,
		what: "tickers, funding rates and opportunities kept current; the selected pair's feed is #278"},
	{name: "selected-pair feed", kind: compositeWorkflow, task: 278, routes: []string{"/v1/arbitrage/ws"},
		what: "the live feed of one pair, which gembo polls with -watch: the browser's own (from #150)"},

	// ---- Trade evaluation and entry
	{name: "opportunities simulate funding", kind: commandWorkflow, task: 280, routes: []string{"POST /v1/arbitrage/funding/simulate"},
		what: "what a funding position of a size would make over a hold, with no order and nothing created"},
	{name: "opportunities simulate spread", kind: commandWorkflow, task: 280, routes: []string{"POST /v1/arbitrage/spread/simulate"},
		what: "what a spread trade would make if its spread narrowed to a target"},
	{name: "positions preflight", kind: commandWorkflow, task: 280, routes: []string{"POST /v1/positions/preflight-open"},
		what: "check an open against both venues' limits, depth and the guard, sending and creating nothing"},
	{name: "positions open", kind: commandWorkflow, task: 281,
		what: "assemble an open (the opportunity by REF, both accounts, the preflight, the edge and the guard's state), ask, then create the deal and its position: the browser enters through POST /v1/deals, never POST /v1/positions"},
	{name: "deals enter", kind: commandWorkflow, task: 281, routes: []string{"POST /v1/deals"},
		what: "positions open, under the name of the deal it makes"},
	{name: "deals arm", kind: commandWorkflow, task: 281,
		what: "store a deal that position-manager opens by itself, with real orders, when its conditions are met"},
	{name: "deals cancel", kind: commandWorkflow, task: 281, routes: []string{"POST /v1/deals/{id}/cancel"},
		what: "ask, then cancel a deal that has not entered"},
	{name: "rules list", kind: commandWorkflow, task: 270, routes: []string{"GET /v1/work-orders"},
		what: "the entry and exit orders that run by rules"},
	{name: "rules show", kind: commandWorkflow, task: 270, routes: []string{"GET /v1/work-orders/{id}"},
		what: "one of them: what it has filled, each condition against its limit and what holds it"},
	{name: "rules add", kind: commandWorkflow, task: 270, routes: []string{"POST /v1/work-orders"},
		what: "ask, then give an open position rules that close it with real orders"},
	{name: "rules change", kind: commandWorkflow, task: 270, routes: []string{"PUT /v1/work-orders/{id}"},
		what: "ask, then replace a running order's rules or their terms"},
	{name: "rules cancel", kind: commandWorkflow, task: 270, routes: []string{"DELETE /v1/work-orders/{id}"},
		what: "ask, then stop the entry, the exit rules or both, sending no order"},

	// ---- Positions and execution
	{name: "positions list", kind: commandWorkflow, task: 279, routes: []string{"GET /v1/positions"},
		what: "the positions, and how long each closing one has been closing"},
	{name: "positions show", kind: commandWorkflow, task: 279, routes: []string{"GET /v1/positions/{id}", "GET /v1/positions/{id}/orders"},
		what: "one position with its orders, and each leg the venue liquidated or auto-deleveraged"},
	{name: "positions funding", kind: commandWorkflow, task: 279, routes: []string{"GET /v1/positions/{id}/funding"},
		what: "each funding payment recorded for a position"},
	{name: "positions wait", kind: commandWorkflow, task: 279,
		what: "wait until a position is closed, or open or failed; the browser follows the position as it changes"},
	{name: "-watch of positions and the guard", kind: compositeWorkflow, task: 279,
		what: "positions and the order guard kept current"},
	{name: "-watch of balances", kind: compositeWorkflow, task: 276,
		what: "balances kept current, with the age of each reading"},
	{name: "positions close", kind: commandWorkflow, task: 282, routes: []string{"POST /v1/positions/{id}/close"},
		what: "ask position-manager to close a position, which the kill switch never holds back"},
	{name: "positions increase", kind: commandWorkflow, task: 282, routes: []string{"POST /v1/positions/{id}/size"},
		what: "ask, then ask position-manager to grow both legs of an open position"},
	{name: "positions reduce", kind: commandWorkflow, task: 282,
		what: "ask, then ask position-manager to shrink both legs"},
	{name: "positions add-margin", kind: commandWorkflow, task: 282, routes: []string{"POST /v1/positions/{id}/margin"},
		what: "ask, then add isolated margin to one leg"},
	{name: "positions auto-margin", kind: commandWorkflow, task: 282, routes: []string{
		"GET /v1/positions/{id}/margin/auto", "PUT /v1/positions/{id}/margin/auto", "DELETE /v1/positions/{id}/margin/auto"},
		what: "show whether margin is added by itself to a position, and switch it on or off"},
	{name: "positions margin-close", kind: commandWorkflow, task: 282, routes: []string{
		"GET /v1/positions/{id}/margin/close", "PUT /v1/positions/{id}/margin/close",
		"DELETE /v1/positions/{id}/margin/close"},
		what: "show whether a position is closed before a leg is liquidated, and switch it on or off"},
	{name: "positions delete", kind: commandWorkflow, task: 282, routes: []string{"DELETE /v1/positions/{id}"},
		what: "ask, then remove a pending position that never opened"},
	{name: "flatten", kind: commandWorkflow, task: 282,
		what: "close every open or partly open position, report each result, and read the remaining exposure back: the browser previews what it affects first, including pending, opening and stalled positions"},
	{name: "-wait of position actions", kind: compositeWorkflow, task: 282,
		what: "wait for an increase, reduce or add-margin to be carried out and read the position back; a request that was interrupted is read back before it can be repeated"},

	// ---- Risk and operations
	{name: "guard", kind: commandWorkflow, task: 279, routes: []string{"GET /v1/order-guard"},
		what: "whether position-manager is listening, the platform's halt, the operator's own pause, and the guard's mode, automatic paths and caps"},
	{name: "guard totals", kind: commandWorkflow, cliOnly: staffOnly,
		what: "for staff: what is in use of the order guard's caps, counted over all users"},
	{name: "halt", kind: commandWorkflow, cliOnly: staffOnly,
		what: "for staff: set the kill switch, with the message users are told: nothing that opens or increases exposure is sent, and nothing is closed"},
	{name: "halt change", kind: commandWorkflow, cliOnly: staffOnly,
		what: "for staff: change the message, the time trading is expected back or the note of the halt that holds"},
	{name: "halt show", kind: commandWorkflow, cliOnly: staffOnly,
		what: "for staff: the halt that holds, with its note, and what can open once trading resumes"},
	{name: "halt history", kind: commandWorkflow, cliOnly: staffOnly,
		what: "for staff: every earlier halt, and who started and ended it"},
	{name: "resume", kind: commandWorkflow, cliOnly: staffOnly,
		what: "for staff: clear the kill switch, after seeing how many waiting trades can then open"},
	{name: "trading status", kind: commandWorkflow, task: 398, routes: []string{"GET /v1/trading/pause"},
		what: "whether the user paused their own trading, and what can open once they resume"},
	{name: "trading pause", kind: commandWorkflow, task: 398, routes: []string{"POST /v1/trading/pause"},
		what: "stop what opens or adds to the user's positions, which touches nobody else"},
	{name: "trading resume", kind: commandWorkflow, task: 398, routes: []string{"DELETE /v1/trading/pause"},
		what: "end the pause, which can let waiting trades open"},
	{name: "health", kind: commandWorkflow, task: 279, routes: []string{"GET /v1/health"},
		what: "whether the API answers, and how much funding history is stored per venue, shown apart from position-manager's availability"},
	{name: "flush", kind: commandWorkflow, task: 282, routes: []string{"DELETE /v1/flush"},
		what: "ask, then delete the market data the API keeps in Redis: the browser shows the returned deletion count and the data's recovery"},

	// ---- Notifications
	{name: "notifications list", kind: commandWorkflow, task: 355, routes: []string{"GET /v1/notifications"},
		what: "the inbox: what happened to positions, newest first, with what is unread and whether notifier is running"},
	{name: "notifications show", kind: commandWorkflow, task: 355, routes: []string{"GET /v1/notifications/{id}"},
		what: "one notification with its references and its figures"},
	{name: "notifications read", kind: commandWorkflow, task: 355, routes: []string{"POST /v1/notifications/read"},
		what: "mark notifications read, one by one or all"},
	{name: "-watch of notifications", kind: compositeWorkflow, task: 355,
		what: "new notifications as they arrive"},
	{name: "notifications channels list", kind: commandWorkflow, task: 355, routes: []string{"GET /v1/notification-destinations"},
		what: "where notifications are pushed, and how that goes: waiting, given up, and why the last attempt failed"},
	{name: "notifications channels add webhook", kind: commandWorkflow, task: 355, routes: []string{"POST /v1/notification-destinations"},
		what: "add a webhook, whose address is a secret: in the browser it appears in no log, URL, cached form state or error, and the signing secret is shown once"},
	{name: "notifications channels update", kind: commandWorkflow, task: 355, routes: []string{"PUT /v1/notification-destinations/{id}"},
		what: "change a channel's filters, switch it off or on, and replace its address or signing secret"},
	{name: "notifications channels test", kind: commandWorkflow, task: 355, routes: []string{"POST /v1/notification-destinations/{id}/test"},
		what: "send a test and show whether the receiver took it"},
	{name: "notifications channels remove", kind: commandWorkflow, task: 355, routes: []string{"DELETE /v1/notification-destinations/{id}"},
		what: "ask, then remove a channel"},
	{name: "notifications liquidation-warnings", kind: commandWorkflow, task: 355,
		routes: []string{"GET /v1/liquidation-warnings", "PUT /v1/liquidation-warnings"},
		what:   "see and set the distances to liquidation at which a leg is told about"},
	{name: "notifications rule-warnings", kind: commandWorkflow, task: 355,
		routes: []string{"GET /v1/rule-warnings", "PUT /v1/rule-warnings"},
		what:   "see and set how near its limit an entry or exit rule must be to be told as close"},

	// ---- Deals and results
	{name: "deals list", kind: commandWorkflow, task: 283, routes: []string{"GET /v1/deals"},
		what: "the deals, newest first, with the edge shown, the stored net and the share captured"},
	{name: "deals show", kind: commandWorkflow, task: 283, routes: []string{"GET /v1/deals/{id}"},
		what: "one deal by phase, with its orders and its timeline of events"},
	{name: "deals report", kind: commandWorkflow, task: 283, routes: []string{"GET /v1/deals/report"},
		what: "expected against realized over many deals, grouped, with every deal the figures leave out and why"},
	{name: "pnl show", kind: commandWorkflow, task: 283, routes: []string{"GET /v1/positions/{id}/pnl"},
		what: "one position's realized net P&L beside what the opportunity expected, and the fills it came from"},
	{name: "pnl summary", kind: commandWorkflow, task: 283, routes: []string{"GET /v1/pnl/summary"},
		what: "realized net P&L by day, venue and strategy, and by why each position closed"},
	{name: "pnl recompute", kind: commandWorkflow, task: 283, routes: []string{"POST /v1/pnl/recompute"},
		what: "compute every stored P&L again from the stored fills and funding, which asks no venue"},
	{name: "pnl reconcile", kind: commandWorkflow, task: 283, routes: []string{"GET /v1/positions/{id}/reconciliation"},
		what: "one position's P&L against what each venue's own ledger says, with the tolerances"},
	{name: "pnl equity", kind: commandWorkflow, task: 283, routes: []string{"GET /v1/pnl/reconciliation"},
		what: "each account's equity change against the P&L of its positions, with what no position owns"},

	// ---- What only a script or a terminal has a use for
	{name: "-json, and the exit status as the verdict", kind: compositeWorkflow,
		cliOnly: "CLI only: it is the interface of scripts, CI and the private e2e, which read the exit status and the JSON; the browser has screens, and the CLI stays for scripts (epic #270)",
		what:    "machine-readable output and a status that says whether a check passed"},
	{name: "-yes", kind: compositeWorkflow,
		cliOnly: "CLI only: it skips the question a script cannot answer; the browser always asks for an explicit confirmation of a trading or destructive action (epic #270)",
		what:    "answer the question of a command that asks first"},
}

// workflowProblems says what is wrong with the inventory: a row that explains
// nothing or twice, a row that disagrees with the route lists, and a command of
// the CLI's table with no row or a row with no command.
func workflowProblems(rows []browserWorkflow, readme []string, col routeColumn) []string {
	var problems []string
	say := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	seen := map[string]bool{}
	for _, w := range rows {
		switch {
		case strings.TrimSpace(w.name) == "":
			say("a workflow has no name")
			continue
		case seen[w.name]:
			say("%q is in the inventory twice", w.name)
			continue
		}
		seen[w.name] = true
		if strings.TrimSpace(w.what) == "" {
			say("%q says nothing of what the operator does", w.name)
		}
		switch {
		case w.task > 0 && w.cliOnly != "":
			say("%q has both a browser task and a reason to stay CLI only: it is one or the other", w.name)
		case w.task <= 0 && strings.TrimSpace(w.cliOnly) == "":
			say("%q has no browser task and no reason: give it the issue of #270 that builds it, or the reason it stays with gembo", w.name)
		}
		for _, route := range w.routes {
			problems = append(problems, workflowRouteProblems(w, route, col)...)
		}
	}

	var commands []string
	for _, w := range rows {
		if w.kind == commandWorkflow || w.kind == localWorkflow {
			commands = append(commands, w.name)
			if !slices.Contains(readme, w.name) {
				say("%q is in the inventory and not in the Commands table of the CLI's README: take it off, or call it a composite", w.name)
			}
		}
	}
	for _, c := range readme {
		if !slices.Contains(commands, c) {
			say("the gembo command %q is not in the inventory: add a row with the task of #270 that gives the browser its path, or the reason it stays CLI only", c)
		}
	}
	slices.Sort(problems)
	return problems
}

// workflowRouteProblems checks one route of a workflow against the browser's
// lists: a workflow with a task has its routes covered or pending under that
// task, and a CLI only one has them not counted.
func workflowRouteProblems(w browserWorkflow, route string, col routeColumn) []string {
	_, covered := col.covered[route]
	issue, pending := col.pending[route]
	reason, notCounted := col.notCounted[route]
	switch {
	case !covered && !pending && !notCounted:
		return []string{fmt.Sprintf("%q needs %s, which is on no browser list", w.name, route)}
	case w.cliOnly != "" && !notCounted:
		return []string{fmt.Sprintf("%q stays CLI only and %s is on the browser's covered or pending list: move the route to the not-counted list, or give the workflow its task", w.name, route)}
	case w.task > 0 && notCounted:
		return []string{fmt.Sprintf("%q is built by task #%d and %s is on the browser's not-counted list (%q): put the route on the covered or pending list, or make the workflow CLI only", w.name, w.task, route, firstWords(reason, 6))}
	case w.task > 0 && pending && issue != w.task:
		return []string{fmt.Sprintf("%q is built by task #%d and %s is pending under #%d: they are one task", w.name, w.task, route, issue)}
	}
	return nil
}

func firstWords(s string, n int) string {
	words := strings.Fields(s)
	if len(words) > n {
		words = append(words[:n], "…")
	}
	return strings.Join(words, " ")
}

// readmeCommandSpan is a command written in the first cell of the table: in
// code, the way the README writes it.
var readmeCommandSpan = regexp.MustCompile("`([^`]+)`")

// readmeCommandWords is the part of a command that names it: its lower case
// words, up to the first flag, bracket or placeholder.
var readmeCommandWords = regexp.MustCompile(`^[a-z][a-z-]*( [a-z][a-z-]*)*`)

// readmeCommands reads the names of the commands out of the README's Commands
// table. A row can give several, and a name is as long as the lower case words
// that start the command: `positions open [REF]` is "positions open".
func readmeCommands(readme string) []string {
	var names []string
	inTable := false
	for _, line := range strings.Split(readme, "\n") {
		switch {
		case strings.HasPrefix(line, "## Commands"):
			inTable = true
			continue
		case inTable && (strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ")):
			inTable = false
		}
		if !inTable || !strings.HasPrefix(line, "| `") {
			continue
		}
		// The first cell ends at the first " | ": a pipe inside a command is
		// written \| and has no space around it.
		cell, _, ok := strings.Cut(strings.TrimPrefix(line, "| "), " | ")
		if !ok {
			continue
		}
		for _, span := range readmeCommandSpan.FindAllStringSubmatch(cell, -1) {
			if name := readmeCommandWords.FindString(span[1]); name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

func TestEveryGemboWorkflowHasABrowserTaskOrAReason(t *testing.T) {
	path, err := filepath.Abs(filepath.Join(gemboCLIModule, "cmd", "gembo", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if _, modErr := os.Stat(filepath.Join(gemboCLIModule, "go.mod")); os.IsNotExist(modErr) {
			t.Skip("there is no cli module at " + gemboCLIModule)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	commands := readmeCommands(string(raw))
	if len(commands) < 40 {
		t.Fatalf("read %d commands from %s: its Commands table is no longer written as this test reads it (a row is | `command ...` | what it does |)", len(commands), path)
	}
	for _, problem := range workflowProblems(gemboWorkflows, commands, browserColumn()) {
		t.Error(problem)
	}
}

func TestReadmeCommandsNamesEachCommandOfARow(t *testing.T) {
	const table = "# gembo\n\n## Commands\n\n" +
		"| Command | What it does |\n|---|---|\n" +
		"| `auth login [-email E] [-password-stdin]` | Signs in. |\n" +
		"| `positions increase ID QTY [-wait 5m]`, `positions reduce ID QTY [-wait 5m]` | Asks. |\n" +
		"| `positions add-margin ID -leg long\\|short AMOUNT [-wait 5m]` | Asks. |\n" +
		"| `opportunities simulate funding -symbol S -long A` | What it would make. |\n" +
		"| `health` | Whether it answers. |\n" +
		"\n### Who may resume\n\n| `not-a-command [x]` | Another table. |\n"
	got := readmeCommands(table)
	want := []string{"auth login", "positions increase", "positions reduce", "positions add-margin", "opportunities simulate funding", "health"}
	if !slices.Equal(got, want) {
		t.Errorf("commands = %q, want %q", got, want)
	}
}

// The inventory fails on each thing it is there to catch.
func TestWorkflowProblemsNamesTheWorkflow(t *testing.T) {
	const route = "GET /v1/a"
	col := routeColumn{
		client:     "browser",
		covered:    map[string]string{"GET /v1/covered": "/x"},
		pending:    map[string]int{route: 300, "GET /v1/other": 301},
		notCounted: map[string]string{"POST /v1/repair": proposedCLIOnly + "a repair"},
	}
	ok := browserWorkflow{name: "ok", kind: commandWorkflow, what: "w", task: 300, routes: []string{route}}
	for _, tc := range []struct {
		name   string
		rows   []browserWorkflow
		readme []string
		want   []string // one per problem, each a part of it
	}{
		{name: "consistent", rows: []browserWorkflow{ok}, readme: []string{"ok"}},
		{name: "a CLI only command", readme: []string{"fix"}, rows: []browserWorkflow{
			{name: "fix", kind: commandWorkflow, what: "w", cliOnly: proposedCLIOnly + "r", routes: []string{"POST /v1/repair"}},
		}},
		{name: "a command with no row", rows: []browserWorkflow{ok}, readme: []string{"ok", "new"},
			want: []string{`the gembo command "new" is not in the inventory`}},
		{name: "a row with no command", rows: []browserWorkflow{ok}, readme: nil,
			want: []string{`"ok" is in the inventory and not in the Commands table`}},
		{name: "a composite needs no command", readme: nil, rows: []browserWorkflow{
			{name: "-wait", kind: compositeWorkflow, what: "w", task: 300},
		}},
		{name: "neither a task nor a reason", readme: []string{"x"}, rows: []browserWorkflow{
			{name: "x", kind: commandWorkflow, what: "w"},
		}, want: []string{`"x" has no browser task and no reason`}},
		{name: "both a task and a reason", readme: []string{"x"}, rows: []browserWorkflow{
			{name: "x", kind: commandWorkflow, what: "w", task: 300, cliOnly: "r"},
		}, want: []string{`"x" has both a browser task and a reason`}},
		{name: "says nothing", readme: []string{"x"}, rows: []browserWorkflow{
			{name: "x", kind: commandWorkflow, task: 300},
		}, want: []string{`"x" says nothing of what the operator does`}},
		{name: "twice", readme: []string{"ok"}, rows: []browserWorkflow{ok, ok},
			want: []string{`"ok" is in the inventory twice`}},
		{name: "a route on no list", readme: []string{"x"}, rows: []browserWorkflow{
			{name: "x", kind: commandWorkflow, what: "w", task: 300, routes: []string{"GET /v1/gone"}},
		}, want: []string{`"x" needs GET /v1/gone, which is on no browser list`}},
		{name: "a task and a route that is not counted", readme: []string{"x"}, rows: []browserWorkflow{
			{name: "x", kind: commandWorkflow, what: "w", task: 300, routes: []string{"POST /v1/repair"}},
		}, want: []string{`"x" is built by task #300 and POST /v1/repair is on the browser's not-counted list`}},
		{name: "CLI only and a route that is pending", readme: []string{"x"}, rows: []browserWorkflow{
			{name: "x", kind: commandWorkflow, what: "w", cliOnly: "r", routes: []string{route}},
		}, want: []string{`"x" stays CLI only and GET /v1/a is on the browser's covered or pending list`}},
		{name: "a task other than the route's", readme: []string{"x"}, rows: []browserWorkflow{
			{name: "x", kind: commandWorkflow, what: "w", task: 302, routes: []string{route}},
		}, want: []string{`"x" is built by task #302 and GET /v1/a is pending under #300`}},
		{name: "a task and a covered route", readme: []string{"x"}, rows: []browserWorkflow{
			{name: "x", kind: commandWorkflow, what: "w", task: 302, routes: []string{"GET /v1/covered"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := workflowProblems(tc.rows, tc.readme, col)
			if len(got) != len(tc.want) {
				t.Fatalf("problems = %q, want %d", got, len(tc.want))
			}
			for i, want := range tc.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("problem %d = %q, want it to say %q", i, got[i], want)
				}
			}
		})
	}
}
