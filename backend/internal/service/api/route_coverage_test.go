package api

// Everything the API serves can be done with gembo (issue #123). Every route is
// therefore on exactly one of the three lists below, so that a new one cannot
// go without a command unnoticed (issue #141).

import (
	"fmt"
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

	"GET /v1/account/credentials":           "credentials list",
	"POST /v1/account/credentials":          "credentials add",
	"PUT /v1/account/credentials/{id}":      "credentials update ID",
	"DELETE /v1/account/credentials/{id}":   "credentials remove ID",
	"GET /v1/balances":                      "balances",
	"GET /v1/exchanges/{exchange}/balances": "balances -exchange E",

	"POST /v1/positions/preflight-open": "positions preflight",
	"GET /v1/positions":                 "positions list",
	"GET /v1/positions/{id}":            "positions show ID",
	"GET /v1/positions/{id}/orders":     "positions show ID",
	"POST /v1/positions/{id}/close":     "positions close ID, flatten",
	"POST /v1/positions/{id}/size":      "positions increase ID QTY, positions reduce ID QTY",
	"POST /v1/positions/{id}/margin":    "positions add-margin -leg long|short ID AMOUNT",
	"GET /v1/positions/{id}/funding":    "positions funding ID",
	"DELETE /v1/positions/{id}":         "positions delete ID",

	"POST /v1/deals":             "deals enter, positions open",
	"GET /v1/deals":              "deals list",
	"GET /v1/deals/report":       "deals report",
	"GET /v1/deals/{id}":         "deals show ID|POSITION_ID",
	"POST /v1/deals/{id}/cancel": "deals cancel ID",

	"GET /v1/positions/{id}/pnl":            "pnl show ID",
	"GET /v1/positions/{id}/reconciliation": "pnl reconcile ID",
	"GET /v1/pnl/summary":                   "pnl summary",
	"GET /v1/pnl/reconciliation":            "pnl equity",
	"POST /v1/pnl/recompute":                "pnl recompute",

	"GET /v1/order-guard":         "guard",
	"POST /v1/order-guard/halt":   "halt",
	"POST /v1/order-guard/resume": "resume",

	"POST /v1/auth/login":      "auth login",
	"POST /v1/auth/logout":     "auth logout",
	"POST /v1/auth/logout-all": "auth logout -everywhere",
	"GET /v1/account":          "auth status",

	"GET /v1/health":   "health",
	"DELETE /v1/flush": "flush",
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
}

func TestEveryRouteHasAGemboCommandOrAReason(t *testing.T) {
	var served []string
	for _, r := range NewHandler(nil, nil).routes() {
		served = append(served, r.pattern)
	}
	for _, problem := range routeCoverageProblems(served, coveredRoutes, pendingRoutes, notCountedRoutes) {
		t.Error(problem)
	}
}

// routeCoverageProblems says what is wrong with the lists, naming the route: one
// that is served and on no list or on several, one that is listed and not served,
// and an entry that does not say its command, issue or reason.
func routeCoverageProblems(served []string, covered map[string]string, pending map[string]int, notCounted map[string]string) []string {
	var problems []string
	lists := map[string][]string{} // route -> the lists it is on
	add := func(route, list string, explained bool, missing string) {
		lists[route] = append(lists[route], list)
		if !explained {
			problems = append(problems, fmt.Sprintf("%s is on the %s list without %s", route, list, missing))
		}
	}
	for route, command := range covered {
		add(route, "covered", strings.TrimSpace(command) != "", "its command")
	}
	for route, issue := range pending {
		add(route, "pending", issue > 0, "the issue that will add its command")
	}
	for route, reason := range notCounted {
		add(route, "not-counted", strings.TrimSpace(reason) != "", "a reason")
	}

	for _, route := range served {
		switch on := lists[route]; len(on) {
		case 0:
			problems = append(problems, fmt.Sprintf("%s is on no list: add its gembo command and list it in coveredRoutes, "+
				"or put it in pendingRoutes and on the checklist of issue #123, or, if only the web UI needs it, in notCountedRoutes", route))
		case 1:
		default:
			problems = append(problems, fmt.Sprintf("%s is on %d lists, %s: keep it on one", route, len(on), strings.Join(on, " and ")))
		}
	}
	for route, on := range lists {
		if !slices.Contains(served, route) {
			problems = append(problems, fmt.Sprintf("%s is on the %s list and the API does not serve it: take it off", route, strings.Join(on, " and ")))
		}
	}
	slices.Sort(problems)
	return problems
}

// The check itself fails on each thing it is there to catch.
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
			want:    []string{b + " is on no list"},
		},
		{
			name:    "covered and pending",
			served:  []string{a},
			covered: map[string]string{a: "a"},
			pending: map[string]int{a: 1},
			want:    []string{a + " is on 2 lists, covered and pending"},
		},
		{
			name:       "covered and not counted",
			served:     []string{a},
			covered:    map[string]string{a: "a"},
			notCounted: map[string]string{a: "web UI only"},
			want:       []string{a + " is on 2 lists, covered and not-counted"},
		},
		{
			name:       "pending and not counted",
			served:     []string{a},
			pending:    map[string]int{a: 1},
			notCounted: map[string]string{a: "web UI only"},
			want:       []string{a + " is on 2 lists, pending and not-counted"},
		},
		{
			name:    "listed and no longer served",
			served:  []string{a},
			covered: map[string]string{a: "a", b: "b"},
			want:    []string{b + " is on the covered list and the API does not serve it"},
		},
		{
			name:       "entries that explain nothing",
			served:     []string{a, b, "GET /v1/c"},
			covered:    map[string]string{a: ""},
			pending:    map[string]int{b: 0},
			notCounted: map[string]string{"GET /v1/c": " "},
			want: []string{
				a + " is on the covered list without its command",
				"GET /v1/c is on the not-counted list without a reason",
				b + " is on the pending list without the issue",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := routeCoverageProblems(tc.served, tc.covered, tc.pending, tc.notCounted)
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
