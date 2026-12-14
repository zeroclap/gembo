package gembocli

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// fixtureDepth is what the books say of the simulated size.
func fixtureDepth() *PairDepth {
	fill := func(impact, avg string) DepthFill {
		return DepthFill{AvgPrice: nullDecimalOf(avg), ImpactPct: nullDecimalOf(impact)}
	}
	return &PairDepth{
		Quantity:       decimalOf("0.016"),
		Long:           LegDepth{ExchangeID: "bybit", In: fill("0.012", "61000.6"), Out: fill("0.013", "60999.4"), AgeMs: 320},
		Short:          LegDepth{ExchangeID: "okx", In: fill("0.02", "61019.5"), Out: fill("0.03", "61021"), AgeMs: 100},
		EntrySpreadPct: nullDecimalOf("0.031"), ExitSpreadPct: nullDecimalOf("-0.05"),
	}
}

func fundingSimulation() SimulationResult {
	at := apiNow.Add(2 * time.Hour)
	rows := []SimulationRow{
		{Kind: "entry", Label: "entry costs", PnlUsd: decimalOf("-1.05"), CumulativeUsd: decimalOf("-1.05")},
		{Kind: RowKindFunding, Label: "funding", PnlUsd: decimalOf("0.3"), CumulativeUsd: decimalOf("-0.75"), At: &at,
			Events: []SimulationEvent{
				{ExchangeID: "bybit", Side: "long", PnlUsd: decimalOf("-0.1")},
				{ExchangeID: "okx", Side: "short", PnlUsd: decimalOf("0.4")},
			}},
		{Kind: "exit", Label: "exit costs", PnlUsd: decimalOf("-1.05"), CumulativeUsd: decimalOf("-1.8")},
	}
	return SimulationResult{
		ActualPositionSize: decimalOf("976"), Quantity: decimalOf("0.016"), Contracts: decimalOf("16"),
		EntryCost: nullDecimalOf("1.05"), ExitCost: nullDecimalOf("1.05"), TotalCost: nullDecimalOf("2.1"),
		EntryDepthCost: nullDecimalOf("0.2"), ExitDepthCost: nullDecimalOf("0.4"),
		Depth: fixtureDepth(), DepthIssues: []DepthIssue{},
		Funding8h: decimalOf("0.2928"), FundingHold: decimalOf("1.098"), HoldHours: decimalOf("30"),
		BreakevenHours: nullDecimalOf("57.3770491803"), NextPnL: decimalOf("0.3"), OpenSpreadPct: decimalOf("0.0311"),
		// The API's net_pnl_pct of a funding simulation is a fraction.
		HoldSimulation: LoopSimulation{DurationHours: decimalOf("30"), Rows: rows, NetPnlUsd: nullDecimalOf("-1.8"), NetPnlPct: nullDecimalOf("-0.0018442623")},
		CleanLoop:      LoopSimulation{DurationHours: decimalOf("8"), NetPnlUsd: nullDecimalOf("-1.5"), NetPnlPct: nullDecimalOf("-0.0015368852")},
	}
}

func spreadSimulation() SpreadSimulationResult {
	return SpreadSimulationResult{
		PositionSize: decimalOf("1000"), EntrySpreadPct: decimalOf("0.31"), TargetSpreadPct: decimalOf("0.05"),
		SpreadCapturePct: decimalOf("0.26"), EntryCost: nullDecimalOf("1.1"), ExitCost: nullDecimalOf("1.1"), TotalCost: nullDecimalOf("2.2"),
		EntryDepthCost: nullDecimalOf("0.1"), ExitDepthCost: nullDecimalOf("0.1"),
		Depth: fixtureDepth(), DepthIssues: []DepthIssue{},
		GrossPnl: decimalOf("2.6"), NetPnl: nullDecimalOf("0.4"), NetPnlPct: nullDecimalOf("0.04"), BreakevenSpreadPct: nullDecimalOf("0.09"),
	}
}

var simulateFundingArgs = []string{"opportunities", "simulate", "funding", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "1000"}

var simulateSpreadArgs = []string{"opportunities", "simulate", "spread", "-symbol", "BTC/USDT:USDT", "-buy", "bybit", "-sell", "okx", "-size", "1000", "-target-spread", "0.05"}

func simulateAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := opportunitiesAPI(t)
	f.onData("POST /v1/arbitrage/funding/simulate", http.StatusOK, fundingSimulation())
	f.onData("POST /v1/arbitrage/spread/simulate", http.StatusOK, spreadSimulation())
	return f
}

// posts are the requests that are not reads.
func posts(f *fakeAPI) []recorded {
	var out []recorded
	for _, c := range f.asked() {
		if c.Method != http.MethodGet {
			out = append(out, c)
		}
	}
	return out
}

// onePost is the one request of a run that was not a read.
func onePost(t *testing.T, f *fakeAPI, path string) map[string]any {
	t.Helper()
	got := posts(f)
	if len(got) != 1 || got[0].Method != http.MethodPost || got[0].Path != path {
		t.Fatalf("requests that are not reads = %+v, want one POST %s", got, path)
	}
	return decodeBody(t, got[0])
}

func wantBody(t *testing.T, body, want map[string]any) {
	t.Helper()
	if len(body) != len(want) {
		t.Errorf("request = %v, want %v", body, want)
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("request %s = %v, want %v", k, body[k], v)
		}
	}
}

func TestSimulateFundingSendsTheTradeAndShowsTheResult(t *testing.T) {
	f := simulateAPI(t)
	// Nothing on stdin: a question would not be answered, and the run would fail.
	r := f.run("", "opportunities", "simulate", "funding", "-symbol", "BTC/USDT:USDT", "-long", " Bybit ", "-short", "OKX",
		"-size", "1000", "-size-type", "price", "-slippage", "0.05", "-hold", "30h")
	wantCode(t, r, 0)
	wantBody(t, onePost(t, f, "/v1/arbitrage/funding/simulate"), map[string]any{
		"symbol": "BTC/USDT:USDT", "long_exchange_id": "bybit", "short_exchange_id": "okx",
		"size_type": "price", "position_size": "1000", "slippage_pct": "0.05", "hold_hours": "30",
	})
	mustContain(t, "stdout", r.stdout,
		"Funding simulation on "+f.srv.URL+": BTC/USDT:USDT, long bybit, short okx",
		"A what-if: nothing was sent or created.",
		"size         976: 0.016 base, 16 contracts", "open spread  0.0311%",
		"costs        entry 1.05, exit 1.05, total 2.1", "0.05% slippage each way",
		"of it      the books add 0.2 to go in and 0.4 to come out",
		"books        0.016 base walked in each leg's book",
		"bybit long   in 0.012% at 61000.6, out 0.013% at 60999.4; book 0.3s old",
		"okx short  in 0.02% at 61019.5, out 0.03% at 61021; book 0.1s old",
		"spread       at this size in +0.031%, out -0.05% (a gain is positive)",
		"funding      +0.2928 per 8h", "+1.098 over 30h", "next payment +0.3",
		"break even   after 57.4h of funding",
		"Held for 30h", "TIME", "WHAT", "P&L", "TOTAL", "entry costs",
		"2020-03-01T12:00:00Z", "funding: bybit (long) -0.1, okx (short) +0.4",
		"Expected net over the hold: -1.8 (-0.1844% of the size)",
		"One whole funding cycle of 8h, opened and closed around it: -1.5 (-0.1537% of the size)")
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	if len(createCalls(f)) != 0 {
		t.Error("a simulation created a position")
	}
}

func TestSimulateFundingDefaultsAreTheAPIsHoldAndNoSlippage(t *testing.T) {
	f := simulateAPI(t)
	wantCode(t, f.run("", simulateFundingArgs...), 0)
	wantBody(t, onePost(t, f, "/v1/arbitrage/funding/simulate"), map[string]any{
		"symbol": "BTC/USDT:USDT", "long_exchange_id": "bybit", "short_exchange_id": "okx",
		"size_type": "quantity", "quantity": "1000", "slippage_pct": "0",
	})

	f = simulateAPI(t)
	wantCode(t, f.run("", append(simulateFundingArgs, "-hold", "90m")...), 0)
	if got := onePost(t, f, "/v1/arbitrage/funding/simulate")["hold_hours"]; got != "1.5" {
		t.Errorf("hold_hours of 90m = %v, want 1.5", got)
	}
}

func TestSimulateFundingSaysWhenItNeverBreaksEvenOrBuysNothing(t *testing.T) {
	f := simulateAPI(t)
	res := fundingSimulation()
	res.BreakevenHours, res.ActualPositionSize = nullDecimalOf("-1"), decimalOf("0")
	f.onData("POST /v1/arbitrage/funding/simulate", http.StatusOK, res)
	r := f.run("", simulateFundingArgs...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "break even   never: the funding does not earn", "The size buys no whole contract")
}

func TestSimulateSpreadSendsTheTradeAndShowsTheResult(t *testing.T) {
	f := simulateAPI(t)
	r := f.run("", simulateSpreadArgs...)
	wantCode(t, r, 0)
	wantBody(t, onePost(t, f, "/v1/arbitrage/spread/simulate"), map[string]any{
		"symbol": "BTC/USDT:USDT", "buy_exchange_id": "bybit", "sell_exchange_id": "okx",
		"position_size": "1000", "target_spread_pct": "0.05", "slippage_pct": "0",
	})
	mustContain(t, "stdout", r.stdout,
		"Spread simulation on "+f.srv.URL+": BTC/USDT:USDT, buy (long) bybit, sell (short) okx",
		"A what-if: nothing was sent or created.",
		"size         1000 on each side", "spread       entry 0.31%, target 0.05%, captured 0.26%",
		"costs        entry 1.1, exit 1.1, total 2.2", "gross P&L    +2.6",
		"break even   closing at a spread of 0.09%",
		// The API's net_pnl_pct of a spread simulation is a percent.
		"Expected net at the target: +0.4 (0.04% of the size)")
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	if len(createCalls(f)) != 0 {
		t.Error("a simulation created a position")
	}
}

// A simulation the books cannot cost gives no cost, names the leg and fails, so
// that a script does not take it for a result.
func TestSimulateWithoutTheBooksIsIncompleteAndFails(t *testing.T) {
	f := simulateAPI(t)
	funding := fundingSimulation()
	exhausted := fixtureDepth()
	exhausted.Long.Out = DepthFill{Exhausted: true, ImpactOverPct: nullDecimalOf("2.5")}
	exhausted.ExitSpreadPct = decimal.NullDecimal{}
	funding.Depth = exhausted
	funding.DepthIssues = []DepthIssue{{ExchangeID: "bybit", Side: "long", Message: "coming out, the levels hold less"}}
	funding.ExitCost, funding.TotalCost, funding.BreakevenHours = decimal.NullDecimal{}, decimal.NullDecimal{}, decimal.NullDecimal{}
	funding.ExitDepthCost = decimal.NullDecimal{}
	funding.HoldSimulation = LoopSimulation{DurationHours: decimalOf("30"), Rows: []SimulationRow{}}
	funding.CleanLoop = LoopSimulation{DurationHours: decimalOf("8"), Rows: []SimulationRow{}}
	f.onData("POST /v1/arbitrage/funding/simulate", http.StatusOK, funding)

	r := f.run("", simulateFundingArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"out over 2.5% (the levels run out)", "out unknown (a gain is positive)",
		"bybit long: coming out, the levels hold less",
		"costs        entry 1.05, exit unknown, total unknown",
		"the books add 0.2 to go in and unknown to come out",
		"break even   unknown: the costs are not complete",
		"Expected net over the hold: unknown: the costs are not complete",
		// What the funding pays needs no book.
		"funding      +0.2928 per 8h")
	mustNotContain(t, "stdout", r.stdout, "TIME", "One whole funding cycle")
	mustContain(t, "stderr", r.stderr, "the simulation is incomplete (1 issue(s))")

	// -json prints the reply as it came and fails the same way.
	r = f.run("", append([]string{"-json"}, simulateFundingArgs...)...)
	wantCode(t, r, 1)
	var got map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got["total_cost"] != nil {
		t.Errorf("json = %s (%v), want the reply with no total cost", r.stdout, err)
	}
	mustContain(t, "stderr", r.stderr, "the simulation is incomplete")

	// With no usable book at all.
	spread := spreadSimulation()
	spread.Depth = nil
	spread.DepthIssues = []DepthIssue{{ExchangeID: "okx", Side: "short", Message: "the book cannot be used: quote is stale"}}
	spread.EntryCost, spread.ExitCost, spread.TotalCost = decimal.NullDecimal{}, decimal.NullDecimal{}, decimal.NullDecimal{}
	spread.EntryDepthCost, spread.ExitDepthCost = decimal.NullDecimal{}, decimal.NullDecimal{}
	spread.NetPnl, spread.NetPnlPct, spread.BreakevenSpreadPct = decimal.NullDecimal{}, decimal.NullDecimal{}, decimal.NullDecimal{}
	f.onData("POST /v1/arbitrage/spread/simulate", http.StatusOK, spread)
	r = f.run("", simulateSpreadArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"books        cannot say what the size fills at", "okx short: the book cannot be used: quote is stale",
		"costs        entry unknown, exit unknown, total unknown",
		"gross P&L    +2.6",
		"break even   unknown: the costs are not complete",
		"Expected net at the target: unknown: the costs are not complete")
}

func TestSimulateWithNoOpportunityNamesThePairAndAsksForNothing(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{
			[]string{"opportunities", "simulate", "funding", "-symbol", "DOGE/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "1"},
			"there is no funding opportunity for DOGE/USDT:USDT, long bybit, short okx: nothing to simulate",
		},
		{
			[]string{"opportunities", "simulate", "spread", "-symbol", "DOGE/USDT:USDT", "-buy", "bybit", "-sell", "okx", "-size", "1", "-target-spread", "0"},
			"there is no spread opportunity for DOGE/USDT:USDT, buy (long) bybit, sell (short) okx: nothing to simulate",
		},
	} {
		f := simulateAPI(t)
		r := f.run("", tc.args...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, tc.want, "-symbol DOGE/USDT:USDT")
		if len(posts(f)) != 0 {
			t.Errorf("requests = %+v, want no simulation", posts(f))
		}
	}
}

// A trade the wrong way round is not the opportunity there is, and the message
// says which way round that one is.
func TestSimulateRefusesTheTradeTheOtherWayRound(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{
			[]string{"opportunities", "simulate", "funding", "-symbol", "BTC/USDT:USDT", "-long", "okx", "-short", "bybit", "-size", "1"},
			"there is one the other way round: long bybit, short okx",
		},
		{
			[]string{"opportunities", "simulate", "spread", "-symbol", "BTC/USDT:USDT", "-buy", "okx", "-sell", "bybit", "-size", "1", "-target-spread", "0"},
			"there is one the other way round: buy (long) bybit, sell (short) okx",
		},
	} {
		f := simulateAPI(t)
		r := f.run("", tc.args...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, tc.want, "nothing to simulate")
		if r.stdout != "" || len(posts(f)) != 0 {
			t.Errorf("stdout = %q, requests = %+v, want neither", r.stdout, posts(f))
		}
	}
}

func TestSimulateAnOpportunityThatWentSaysSoAndNamesThePair(t *testing.T) {
	for kind, args := range map[string][]string{"funding": simulateFundingArgs, "spread": simulateSpreadArgs} {
		f := simulateAPI(t)
		f.on("POST /v1/arbitrage/"+kind+"/simulate", func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusNotFound, "not_found", "arbitrage opportunity not found")
		})
		r := f.run("", args...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "there is no "+kind+" opportunity for BTC/USDT:USDT", "bybit", "okx", "arbitrage opportunity not found")
	}
}

func TestSimulateJSONPrintsTheAPIsResult(t *testing.T) {
	f := simulateAPI(t)
	f.onData("POST /v1/arbitrage/funding/simulate", http.StatusOK, map[string]any{"total_cost": "2.1", "funding_range_24h": map[string]string{"min": "1"}})
	r := f.run("", append([]string{"-json"}, simulateFundingArgs...)...)
	wantCode(t, r, 0)
	var got map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got["total_cost"] != "2.1" || got["funding_range_24h"] == nil {
		t.Errorf("json = %s (%v), want the reply as it came", r.stdout, err)
	}
}

func TestSimulateUsageErrorsSendNothing(t *testing.T) {
	f := simulateAPI(t)
	for _, args := range [][]string{
		{"opportunities", "simulate"},
		{"opportunities", "simulate", "carry"},
		{"opportunities", "simulate", "funding"},
		{"opportunities", "simulate", "funding", "-symbol", "X", "-long", "bybit", "-short", "bybit", "-size", "1"},
		{"opportunities", "simulate", "funding", "-symbol", "X", "-long", "bybit", "-short", "okx"},
		{"opportunities", "simulate", "funding", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "0"},
		{"opportunities", "simulate", "funding", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "lots"},
		append(append([]string{}, simulateFundingArgs...), "-size-type", "money"),
		append(append([]string{}, simulateFundingArgs...), "-slippage", "-0.1"),
		append(append([]string{}, simulateFundingArgs...), "-slippage", ""),
		append(append([]string{}, simulateFundingArgs...), "-hold", "0"),
		append(append([]string{}, simulateFundingArgs...), "-hold", "-1h"),
		append(append([]string{}, simulateFundingArgs...), "extra"),
		{"opportunities", "simulate", "spread", "-symbol", "X", "-buy", "bybit", "-sell", "okx", "-size", "1"},
		{"opportunities", "simulate", "spread", "-symbol", "X", "-buy", "bybit", "-size", "1", "-target-spread", "0"},
		append(append([]string{}, simulateSpreadArgs...), "-target-spread", "narrow"),
	} {
		r := f.run("", args...)
		if r.code != 2 {
			t.Errorf("gembo %v: exit status = %d, want 2\nstderr:\n%s", args, r.code, r.stderr)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a usage error reached the API: %+v", f.calls)
	}
}
