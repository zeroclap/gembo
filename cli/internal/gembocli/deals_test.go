package gembocli

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func nullOf(s string) decimal.NullDecimal { return decimal.NewNullDecimal(decimalOf(s)) }

func dealAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	at := time.Date(2020, 3, 1, 10, 0, 0, 0, time.UTC)
	ended := at.Add(time.Hour)
	yes, age, hold := true, int64(1200), int64(3600)
	f.onData("GET /v1/deals/deal-1", http.StatusOK, DealTrace{
		Deal: Deal{
			ID: "deal-1", OpportunityKey: "funding|BTC/USDT:USDT|okx|bybit", Origin: "operator", State: "closed",
			CreatedBy: Actor{Kind: "operator", Client: "gembo/test"},
			CreatedAt: at, EndedAt: &ended, EndReason: "normal", PositionID: "pos-1",
		},
		Events: []DealEvent{
			{At: at, Kind: "created", Actor: Actor{Kind: "operator", Client: "gembo/test"}, Payload: json.RawMessage(`{"position_id":"pos-1"}`)},
			{At: ended, Kind: "closed", Actor: Actor{Kind: "position_manager", Path: "operator"}, Payload: json.RawMessage(`{}`), Derived: true},
		},
		Offer: TraceOffer{
			Typed: true, Version: "v1:aaaa", AgeMs: &age, NetAPRPct: nullOf("12.5"), ShownVersion: "v1:bbbb",
			ShownRecommended: &yes, Drift: &OfferDrift{NetAPRDelta: nullOf("-0.8"), ShownAgeMs: &age},
		},
		Entry: TraceEntry{
			OpenedAt: &at, StepsTotal: 2, Steps: []StepEvent{{N: 1, Outcome: "filled"}, {N: 2, Outcome: "stopped", StopReason: "order_guard"}},
			NotSent: []NotSentEvent{{What: "step 2", Rule: "order_guard", Detail: "cap"}},
			Long:    &TraceLeg{Venue: "okx", SlippageBp: decimalOf("0.9")}, Short: &TraceLeg{Venue: "bybit", SlippageBp: decimalOf("-2.1")},
		},
		Held: TraceHeld{
			HoldSecs:  &hold,
			FeedHolds: []TraceFeedHold{{Path: "spread_monitor", Venue: "okx", Holds: 2, HeldSecs: 41}},
			Margin:    []MarginEvent{{Leg: "short", Amount: decimalOf("200")}},
		},
		Funding: &TraceFunding{Expected: nullOf("41.2"), Settlements: 5, Paid: nullOf("33.75"), Payments: 5, Paid7dBaseline: nullOf("36.1")},
		Exit: TraceExit{
			RequestedBy: &Actor{Kind: "spread_monitor"}, RequestedAt: &ended,
			Trigger:        &ExitTrigger{Rule: "target_reached", Observed: decimalOf("0.004"), Threshold: decimalOf("0.005")},
			SnapshotSource: "in_hand", SnapshotSpreadPct: nullOf("0.004"), FilledSpreadPct: nullOf("0.01"), QualityPct: nullOf("0.006"),
		},
		Result: TraceResult{Complete: true, Currency: "USDT", Net: nullOf("18.2"), ExpectedNet: nullOf("29.4"), EdgeCaptured: nullOf("0.619")},
		Orders: []TraceOrder{{ClientOrderID: "coid-1", ExchangeID: "okx", Leg: "long", Action: "open", Status: "closed"}},
		Gaps:   []TraceGap{{Phase: "funding", Reason: "something is missing"}},
	})
	f.onData("GET /v1/positions/pos-1/orders", http.StatusOK, []ExchangeOrder{
		{ClientOrderID: "coid-1", ExchangeID: "okx", Leg: "long", Action: "open", Side: "buy", FilledBaseQty: decimalOf("2"), RequestedBaseQty: decimalOf("2"), Status: "closed", CreatedAt: at},
	})
	f.onData("GET /v1/positions/pos-1/pnl", http.StatusOK, positionPnL{Fills: []Fill{{ExchangeID: "okx", TradeID: "trade-77", Leg: "long", Action: "open"}}})
	return f
}

func TestDealsShowPrintsThePhasesAndTheEvents(t *testing.T) {
	f := dealAPI(t)
	r := f.run("", "deals", "show", "deal-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Deal deal-1 (closed, operator)", "position    pos-1", "funding|BTC/USDT:USDT|okx|bybit",
		"by operator (gembo/test)", "ended       2020-03-01T11:00:00Z (normal)",
		"version v1:aaaa, net APR after fees 12.5%, quotes 1.2 s old", "shown v1:bbbb, 1.2 s old, read less shown -0.8% APR, recommended",
		"2 steps planned", "step 1 filled · step 2 stopped (order_guard)", "not sent: step 2 (order_guard: cap)",
		"slippage long +0.90 bp (okx) · short -2.10 bp (bybit)",
		"1h 0m", "spread_monitor held 2× for the okx feed, 41s in all", "margin +200 on the short leg",
		"expected 41.2 (offer rate, 5 settlement(s)) · paid 33.75 (5 payment(s)) · paid-7d baseline 36.1",
		"close asked by spread_monitor 2020-03-01T11:00:00Z: target_reached (0.004 against 0.005)",
		"exit spread quoted 0.004% (snapshot in_hand), filled 0.01%, filled less quoted 0.006%",
		"net 18.2 USDT · expected 29.4 · edge captured 61.9% · complete",
		"Missing:", "something is missing", "coid-1", `{"position_id":"pos-1"}`, "closed (derived)", "position_manager (operator)")
	got := f.asked()
	if len(got) != 1 || got[0].Method != http.MethodGet || got[0].Path != "/v1/deals/deal-1" {
		t.Fatalf("requests = %+v, want one read of the deal", got)
	}
}

func TestDealsShowWithOrdersReadsThePositionsRoutes(t *testing.T) {
	for _, args := range [][]string{{"deals", "show", "-orders", "deal-1"}, {"deals", "show", "deal-1", "-orders"}} {
		f := dealAPI(t)
		r := f.run("", args...)
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, "Order details:", "2/2", "Fills:", "trade-77")
		if got := f.asked(); len(got) != 3 {
			t.Errorf("requests = %+v, want the deal, its orders and its fills", got)
		}
	}
	f := dealAPI(t)
	r := f.run("", "-json", "deals", "show", "-orders", "deal-1")
	wantCode(t, r, 0)
	var got struct {
		Deal         Deal            `json:"deal"`
		OrderDetails []ExchangeOrder `json:"order_details"`
		Fills        []Fill          `json:"fills"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if got.Deal.ID != "deal-1" || len(got.OrderDetails) != 1 || len(got.Fills) != 1 {
		t.Errorf("got %+v", got)
	}
}

// A deal without a position has no orders to read.
func TestDealsShowWithOrdersOfADealWithoutAPosition(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/deals/deal-3", http.StatusOK, DealTrace{Deal: Deal{ID: "deal-3", State: "cancelled"}})
	r := f.run("", "deals", "show", "-orders", "deal-3")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "position    none", "never opened", "no P&L stored", "the deal has no position, so nothing was sent")
	if got := f.asked(); len(got) != 1 {
		t.Errorf("requests = %+v", got)
	}
}

func TestDealsShowWithJSONPrintsWhatTheAPIServed(t *testing.T) {
	f := dealAPI(t)
	r := f.run("", "-json", "deals", "show", "deal-1")
	wantCode(t, r, 0)
	var got DealTrace
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if got.Deal.ID != "deal-1" || len(got.Events) != 2 {
		t.Errorf("got %+v", got)
	}
}

func TestDealsNeedsASubcommandAndOneID(t *testing.T) {
	f := dealAPI(t)
	for _, args := range [][]string{{"deals"}, {"deals", "take"}, {"deals", "show"}, {"deals", "show", "a", "b"}} {
		wantCode(t, f.run("", args...), 2)
	}
	if got := f.asked(); len(got) != 0 {
		t.Errorf("requests = %+v, want none", got)
	}
}

// The API keeps the User-Agent on the events of a deal.
func TestEveryRequestNamesTheProgram(t *testing.T) {
	f := dealAPI(t)
	var agent string
	f.on("GET /v1/deals/deal-2", func(w http.ResponseWriter, r *http.Request) {
		agent = r.Header.Get("User-Agent")
		reply(w, http.StatusOK, DealTrace{Deal: Deal{ID: "deal-2"}})
	})
	wantCode(t, f.run("", "deals", "show", "deal-2"), 0)
	if len(agent) <= len("gembo/") || agent[:len("gembo/")] != "gembo/" {
		t.Errorf("User-Agent %q, want gembo/<version>", agent)
	}
}

func TestDealsListShowsEveryDealAndWhyOneHasNoEdge(t *testing.T) {
	f := newFakeAPI(t)
	at := time.Date(2020, 3, 1, 10, 0, 0, 0, time.UTC)
	f.onData("GET /v1/deals", http.StatusOK, []DealSummary{
		{
			ID: "deal-1", CreatedAt: at, State: "closed", EndReason: "normal", Strategy: ArbitrageTypeFunding,
			Symbol: "BTC/USDT:USDT", LongExchangeID: "okx", ShortExchangeID: "bybit", NetAPRPct: nullOf("12.5"),
			Currency: "USDT", Net: nullOf("1.8"), Complete: true, ExpectedNet: nullOf("3.6"), EdgeCaptured: nullOf("0.5"),
		},
		{
			ID: "deal-2", CreatedAt: at, State: "held", Strategy: ArbitrageTypeSpread, Symbol: "ETH/USDT:USDT",
			NetSpreadPct: nullOf("0.8"), Currency: "USDT", Net: nullOf("-0.1"),
			NoEdge: &DealNoEdge{Reason: "not_closed", Detail: "the position is open"},
		},
	})
	r := f.run("", "deals", "list", "-state", "closed,held", "-strategy", "funding", "-from", "2020-03-01", "-to", "2020-03-31")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "deal-1", "closed (normal)", "okx/bybit", "APR 12.5%", "1.8 USDT", "3.6", "50%",
		"deal-2", "held", "spread 0.8%", "-0.1 USDT (incomplete)", "not_closed")
	got := f.asked()
	if len(got) != 1 {
		t.Fatalf("requests = %+v", got)
	}
	want := "/v1/deals?from=2020-03-01&state=closed%2Cheld&strategy=funding&to=2020-03-31"
	if got[0].Path != want {
		t.Errorf("asked %q, want %q", got[0].Path, want)
	}
}

func reportAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	hold := int64(7200)
	group := DealReportGroup{
		Key: "funding", Deals: 3, Closed: 2, Complete: 2, EdgeDeals: 2, EdgeMedian: nullOf("0.62"),
		HoldDeals: 2, HoldP50: &hold, CloseReasons: []DealReportCount{{Reason: "normal", Deals: 2}},
		Money: []DealReportMoney{{
			Currency: "USDT", RealizedDeals: 2, RealizedNet: decimalOf("18.2"), ComparedDeals: 2, ExpectedNet: decimalOf("29.4"),
			ComparedNet: decimalOf("18.2"), EdgeWeighted: nullOf("0.619"), FundingDeals: 2, FundingExpected: decimalOf("41.2"),
			FundingPaid: decimalOf("33.75"), BaselineDeals: 1, BaselineExpected: decimalOf("36.1"), BaselinePaid: decimalOf("17"),
		}},
		Slippage:         []DealReportSlippage{{Venue: "okx", Legs: 2, P50Bp: decimalOf("0.9"), P90Bp: decimalOf("2.1")}},
		ExitQualityDeals: 1, ExitQualityMedianPct: nullOf("0.006"), NetAPRDriftDeals: 1, NetAPRDriftMedian: nullOf("-0.8"),
	}
	total := group
	total.Key = "total"
	f.onData("GET /v1/deals/report", http.StatusOK, DealReport{
		From: "2020-03-01", By: "strategy", Total: total, Groups: []DealReportGroup{group},
		LeftOut: []DealLeftOut{{DealID: "deal-9", Reason: "not_closed", Detail: "the position is open"}},
	})
	return f
}

func TestDealsReportPrintsTheGroupsAndWhoIsLeftOut(t *testing.T) {
	f := reportAPI(t)
	r := f.run("", "deals", "report", "-from", "2020-03-01")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Deals by strategy, from 2020-03-01", "funding", "TOTAL", "62% (2)", "2h 0m", "normal 2",
		"18.2 (2)", "29.4", "61.9%", "41.2 (2)", "33.75", "36.1 (1)",
		"okx", "+0.90 bp", "+2.10 bp", "0.006% (1)", "-0.8% (1)", "- (0)",
		"deal-9  not_closed: the position is open")
	got := f.asked()
	if len(got) != 1 || got[0].Path != "/v1/deals/report?by=strategy&from=2020-03-01" {
		t.Errorf("requests = %+v", got)
	}
}

func TestDealsReportWithJSONPrintsWhatTheAPIServed(t *testing.T) {
	f := reportAPI(t)
	r := f.run("", "-json", "deals", "report", "-by", "venue")
	wantCode(t, r, 0)
	var got DealReport
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if got.Total.Deals != 3 || f.asked()[0].Path != "/v1/deals/report?by=venue" {
		t.Errorf("got %+v", got)
	}
}

func TestDealsFlagsAreCheckedBeforeAnythingIsSent(t *testing.T) {
	f := reportAPI(t)
	for _, args := range [][]string{
		{"deals", "report", "-by", "pair"},
		{"deals", "report", "-strategy", "carry"},
		{"deals", "report", "-from", "March"},
		{"deals", "report", "-from", "2020-03-02", "-to", "2020-03-01"},
		{"deals", "report", "extra"},
		{"deals", "list", "-to", "2020-13-01"},
		{"deals", "list", "extra"},
	} {
		wantCode(t, f.run("", args...), 2)
	}
	if got := f.asked(); len(got) != 0 {
		t.Errorf("requests = %+v, want none", got)
	}
}

// A deal that ran by rules says which rule fired, what was got against what
// there was when armed, and how it ended, in show and in the report.
func TestDealsShowAndReportSayWhatTheRulesDid(t *testing.T) {
	waited, lasted := int64(120), int64(7200)
	rules := TraceRules{
		WorkOrderID: "work-1", Phase: workPhaseExit, State: workEnded, EndReason: "complete", EntryEndReason: "expired",
		Chunks: 3, WaitedSecs: &waited, LastedSecs: &lasted,
		FundingReceived: nullOf("1.25"), FundingAPRAtArm: nullOf("12"), FundingAPRAtEnd: nullOf("-1"),
		Entry: &TraceRuleSide{Rules: []string{"spread > 0.1", "funding_apr > 5"}, Rule: 2, Chunks: 2, BaseQty: decimalOf("0.5"), SpreadPct: nullOf("0.2"), SpreadAtArmPct: nullOf("0.3")},
		Exit:  &TraceRuleSide{Rules: []string{"spread < 0"}, Trigger: "stop_loss", Chunks: 1, BaseQty: decimalOf("0.5")},
	}
	f := dealAPI(t)
	f.onData("GET /v1/deals/deal-r", http.StatusOK, DealTrace{
		Deal: Deal{ID: "deal-r", State: "closed"}, Rules: &rules,
	})
	f.onData("GET /v1/deals/report", http.StatusOK, DealReport{
		By: "strategy", Total: DealReportGroup{Key: "total", Deals: 1},
		Rules: []DealReportRules{{DealID: "deal-r", TraceRules: rules, Gaps: []string{"funding at the first fill: it could not be read then"}}},
	})
	want := []string{
		"work order work-1: ended complete · 3 chunk(s) in all · first fill after 2m · lasted 2h 0m",
		"entry: rule 2 fired (funding_apr > 5) · 2 chunk(s), 0.5 base · spread got 0.2%, when armed 0.3% · ended expired",
		"exit: ended by the stop-loss · 1 chunk(s), 0.5 base · spread got —, when armed —",
		"funding APR: when armed 12%, at the first fill —, at the end -1% · funding received 1.25",
	}

	r := f.run("", "deals", "show", "deal-r")
	wantCode(t, r, 0)
	mustContain(t, "show", r.stdout, want...)

	r = f.run("", "deals", "report")
	wantCode(t, r, 0)
	mustContain(t, "report", r.stdout, append(want, "Deals that ran by rules:", "missing: funding at the first fill")...)
}
