package gembocli

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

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
		EntryCost: decimalOf("1.05"), ExitCost: decimalOf("1.05"), TotalCost: decimalOf("2.1"),
		Funding8h: decimalOf("0.2928"), FundingHold: decimalOf("1.098"), HoldHours: decimalOf("30"),
		BreakevenHours: decimalOf("57.3770491803"), NextPnL: decimalOf("0.3"), OpenSpreadPct: decimalOf("0.0311"),
		// The API's net_pnl_pct of a funding simulation is a fraction.
		HoldSimulation: LoopSimulation{DurationHours: decimalOf("30"), Rows: rows, NetPnlUsd: decimalOf("-1.8"), NetPnlPct: decimalOf("-0.0018442623")},
		CleanLoop:      LoopSimulation{DurationHours: decimalOf("8"), NetPnlUsd: decimalOf("-1.5"), NetPnlPct: decimalOf("-0.0015368852")},
	}
}

func spreadSimulation() SpreadSimulationResult {
	return SpreadSimulationResult{
		PositionSize: decimalOf("1000"), EntrySpreadPct: decimalOf("0.31"), TargetSpreadPct: decimalOf("0.05"),
		SpreadCapturePct: decimalOf("0.26"), EntryCost: decimalOf("1.1"), ExitCost: decimalOf("1.1"), TotalCost: decimalOf("2.2"),
		GrossPnl: decimalOf("2.6"), NetPnl: decimalOf("0.4"), NetPnlPct: decimalOf("0.04"), BreakevenSpreadPct: decimalOf("0.09"),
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
	res.BreakevenHours, res.ActualPositionSize = decimalOf("-1"), decimalOf("0")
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

// The API finds an opportunity by its two exchanges in either order, so it would
// answer a trade the wrong way round with the numbers of the opposite one.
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
