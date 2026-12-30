package dealreport_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealreport"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func null(s string) decimal.NullDecimal { return decimal.NewNullDecimal(dec(s)) }

var day = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// spec is one deal of the fixtures.
type spec struct {
	id          string
	long, short string
	apr, top    string
	net         string
	slipLong    string // percent
	holdHours   int
	currency    string
}

// closedDeal is a funding deal closed by its operator, expected to make 10:
// funding 10, no fees, and both legs quoted at 100.
func closedDeal(s spec) domain.DealRecord {
	openedAt, closedAt := day, day.Add(time.Duration(s.holdHours)*time.Hour)
	if s.currency == "" {
		s.currency = "USDT"
	}
	expected := dec("10")
	arb := &domain.Arbitrage{Type: domain.ArbitrageTypeFunding, Funding: &domain.FundingArbitrage{
		Fees: domain.ArbitrageFees{NetAPRAfterFees: dec(s.apr)}, EntryTopUSD: null(s.top),
	}}
	leg := func(slippage string) domain.LegSlippage {
		return domain.LegSlippage{ExpectedPrice: dec("100"), FilledPrice: dec("100"), BaseQty: dec("1"), SlippagePct: dec(slippage)}
	}
	return domain.DealRecord{
		Deal: domain.Deal{
			ID: s.id, PositionID: "p-" + s.id, Strategy: domain.ArbitrageTypeFunding, State: domain.DealStateClosed,
			EndReason: "normal", CreatedAt: day,
			OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Arbitrage: arb},
		},
		Position: &domain.Position{
			ID: "p-" + s.id, Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusClosed,
			LongExchangeID: s.long, ShortExchangeID: s.short, OpenedAt: &openedAt, ClosedAt: &closedAt,
		},
		PnL: &domain.PositionPnL{
			Status: domain.PositionStatusClosed, Currency: s.currency, Complete: true, Net: dec(s.net), Funding: dec("4"),
			Long: domain.LegPnL{ExchangeID: s.long}, Short: domain.LegPnL{ExchangeID: s.short},
			Expected: &domain.ExpectedPnL{Long: leg(s.slipLong), Short: leg("0"), Funding: &expected},
		},
	}
}

func deals() []domain.DealRecord {
	return []domain.DealRecord{
		closedDeal(spec{id: "a", long: "okx", short: "bybit", apr: "9.99", top: "999", net: "2", slipLong: "0.01", holdHours: 10}),
		closedDeal(spec{id: "b", long: "okx", short: "bybit", apr: "10", top: "1000", net: "6", slipLong: "0.03", holdHours: 20}),
		closedDeal(spec{id: "c", long: "binance", short: "bybit", apr: "25", top: "10000", net: "13", slipLong: "0.05", holdHours: 60}),
		closedDeal(spec{id: "d", long: "okx", short: "binance", apr: "100", top: "500", net: "-1", slipLong: "0.02", holdHours: 40}),
	}
}

// held is a deal that is still held, and cancelled one that sent nothing.
func held(id string) domain.DealRecord {
	r := closedDeal(spec{id: id, long: "okx", short: "bybit", apr: "12", top: "2000", net: "7", slipLong: "0.09"})
	r.Deal.State, r.Deal.EndReason = domain.DealStateHeld, ""
	r.Position.Status, r.PnL.Status, r.Position.ClosedAt = domain.PositionStatusOpen, domain.PositionStatusOpen, nil
	return r
}

func cancelled(id string) domain.DealRecord {
	return domain.DealRecord{Deal: domain.Deal{
		ID: id, Strategy: domain.ArbitrageTypeSpread, State: domain.DealStateCancelled, EndReason: "cancelled",
		OpportunityKey: "spread|ETH/USDT:USDT|gate|okx", OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1},
	}}
}

func build(by domain.DealReportBy, records ...domain.DealRecord) domain.DealReport {
	return dealreport.Build(records, dealreport.Options{By: by})
}

func keys(r domain.DealReport) []string {
	out := []string{}
	for _, g := range r.Groups {
		out = append(out, fmt.Sprintf("%s:%d", g.Key, g.Deals))
	}
	return out
}

func wantNull(t *testing.T, name string, got decimal.NullDecimal, want string) {
	t.Helper()
	switch {
	case want == "" && got.Valid:
		t.Errorf("%s = %s, want null", name, got.Decimal)
	case want != "" && (!got.Valid || !got.Decimal.Equal(dec(want))):
		t.Errorf("%s = %v %s, want %s", name, got.Valid, got.Decimal, want)
	}
}

func TestTheFiguresOfAGroup(t *testing.T) {
	got := build(domain.DealsByStrategy, append(deals(), held("h"), cancelled("x"))...)

	total := got.Total
	if total.Deals != 6 || total.Closed != 4 || total.Complete != 4 || len(total.Money) != 1 {
		t.Fatalf("total %+v", total)
	}
	m := total.Money[0]
	// The held deal is in no amount: it has no result yet.
	if m.Currency != "USDT" || m.RealizedDeals != 4 || !m.RealizedNet.Equal(dec("20")) || m.ComparedDeals != 4 ||
		!m.ExpectedNet.Equal(dec("40")) || !m.ComparedNet.Equal(dec("20")) {
		t.Errorf("money %+v", m)
	}
	// Edges 0.2, 0.6, 1.3 and -0.1: the median is the mean of the middle two.
	wantNull(t, "edge median", total.EdgeMedian, "0.4")
	wantNull(t, "edge weighted", m.EdgeWeighted, "0.5")
	if m.FundingDeals != 4 || !m.FundingExpected.Equal(dec("40")) || !m.FundingPaid.Equal(dec("16")) || m.BaselineDeals != 0 {
		t.Errorf("funding %+v", m)
	}
	// 10, 20, 40 and 60 hours.
	if total.HoldDeals != 4 || total.HoldP50 == nil || *total.HoldP50 != 30*3600 {
		t.Errorf("hold %d %v", total.HoldDeals, total.HoldP50)
	}
	if want := []domain.DealReportCount{{Reason: "cancelled", Deals: 1}, {Reason: "normal", Deals: 4}}; !slices.Equal(total.CloseReasons, want) {
		t.Errorf("close reasons %+v", total.CloseReasons)
	}
	if got := keys(got); !slices.Equal(got, []string{"funding:5", "spread:1"}) {
		t.Errorf("groups %v", got)
	}
	left := map[string]string{}
	for _, l := range got.LeftOut {
		left[l.DealID] = l.Reason
		if l.Detail == "" {
			t.Errorf("%s is left out with no detail", l.DealID)
		}
	}
	if len(left) != 2 || left["h"] != domain.NoEdgeNotClosed || left["x"] != domain.NoEdgeNeverOpened {
		t.Errorf("left out %v", left)
	}
}

func TestSlippagePercentilesPerVenue(t *testing.T) {
	// The held deal's entry counts: it is known once the position is open.
	got := build(domain.DealsByVenue, append(deals(), held("h"))...)

	// The long legs on okx are 1, 3, 2 and 9 bp; no short leg is there.
	var okx *domain.DealReportSlippage
	for _, s := range got.Total.Slippage {
		if s.Venue == "okx" {
			okx = &s
		}
	}
	if okx == nil || okx.Legs != 4 || !okx.P50Bp.Equal(dec("2.5")) || !okx.P90Bp.Equal(dec("9")) {
		t.Errorf("okx %+v", okx)
	}
	// A venue's group holds its own legs only, and each of its deals whole.
	if got := keys(got); !slices.Equal(got, []string{"binance:2", "bybit:4", "okx:4"}) {
		t.Errorf("groups %v", got)
	}
	for _, g := range got.Groups {
		if len(g.Slippage) != 1 || g.Slippage[0].Venue != g.Key {
			t.Errorf("slippage of %s: %+v", g.Key, g.Slippage)
		}
	}
	if m := got.Groups[0].Money[0]; !m.RealizedNet.Equal(dec("12")) {
		t.Errorf("binance %+v", m)
	}
}

func TestTheBands(t *testing.T) {
	records := append(deals(), cancelled("x"))
	for by, want := range map[domain.DealReportBy][]string{
		domain.DealsByAPRBand:     {"<10:1", "10-25:1", "25-50:1", ">=100:1", "unknown:1"},
		domain.DealsByTopUSDBand:  {"<1k:2", "1k-10k:1", ">=10k:1", "unknown:1"},
		domain.DealsByCloseReason: {"cancelled:1", "normal:4"},
		domain.DealsByStrategy:    {"funding:4", "spread:1"},
		domain.DealsByActor:       {"unknown:5"},
	} {
		if got := keys(build(by, records...)); !slices.Equal(got, want) {
			t.Errorf("by %s: %v, want %v", by, got, want)
		}
	}
}

func TestByActorAndNotEnded(t *testing.T) {
	event := func(kind domain.DealEventKind, actor domain.ActorKind) domain.DealEvent {
		return domain.DealEvent{Kind: kind, Actor: domain.Actor{Kind: actor}, Payload: json.RawMessage(`{}`)}
	}
	records := deals()[:2]
	records[0].Events = []domain.DealEvent{
		event(domain.EventCloseRequested, domain.ActorSpreadMonitor), event(domain.EventClosed, domain.ActorPositionManager),
	}
	records[1].Events = []domain.DealEvent{event(domain.EventClosed, domain.ActorReactor)}

	got := build(domain.DealsByActor, append(records, held("h"))...)

	if k := keys(got); !slices.Equal(k, []string{"not_ended:1", "reactor:1", "spread_monitor:1"}) {
		t.Errorf("groups %v", k)
	}
	if k := keys(build(domain.DealsByCloseReason, held("h"))); !slices.Equal(k, []string{"not_ended:1"}) {
		t.Errorf("groups %v", k)
	}
}

// A deal that was armed and ran out is ended by the strategy that waited, and
// one still waiting has not ended (issue #216).
func TestArmedDealsInTheReport(t *testing.T) {
	waiting := domain.DealRecord{Deal: domain.Deal{
		ID: "w", Strategy: domain.ArbitrageTypeFunding, State: domain.DealStateArmed,
		OpportunityKey: "funding|ETH/USDT:USDT|gate|okx", OfferAtCreate: domain.Offer{Schema: domain.OfferSchemaV1, Absent: domain.OfferGone},
	}}
	expired := waiting
	expired.Deal.ID, expired.Deal.State, expired.Deal.EndReason = "e", domain.DealStateExpired, "expired"
	expired.Events = []domain.DealEvent{
		{Kind: domain.EventNotSent, Actor: domain.Actor{Kind: domain.ActorStrategy}, Payload: json.RawMessage(`{}`)},
		{Kind: domain.EventExpired, Actor: domain.Actor{Kind: domain.ActorStrategy}, Payload: json.RawMessage(`{}`)},
	}

	for by, want := range map[domain.DealReportBy][]string{
		domain.DealsByActor:       {"not_ended:1", "strategy:1"},
		domain.DealsByCloseReason: {"expired:1", "not_ended:1"},
	} {
		if got := keys(build(by, waiting, expired)); !slices.Equal(got, want) {
			t.Errorf("by %s: %v, want %v", by, got, want)
		}
	}
}

func TestCurrenciesAreKeptApart(t *testing.T) {
	records := []domain.DealRecord{
		deals()[0],
		closedDeal(spec{id: "u", long: "okx", short: "bybit", apr: "1", top: "1", net: "5", slipLong: "0", currency: "USDC"}),
	}
	got := build(domain.DealsByStrategy, records...).Total.Money
	if len(got) != 2 || got[0].Currency != "USDC" || !got[0].RealizedNet.Equal(dec("5")) || !got[1].RealizedNet.Equal(dec("2")) {
		t.Errorf("money %+v", got)
	}
}

func TestExitQualityAndDrift(t *testing.T) {
	records := deals()[:3]
	for i, delta := range []string{"-1", "-3", "-2"} {
		records[i].Deal.OfferDrift = &domain.OfferDrift{NetAPRDelta: null(delta)}
		records[i].PnL.Long.ExitPrice, records[i].PnL.Short.ExitPrice = dec("100"), dec("100")
		records[i].Events = []domain.DealEvent{{
			Kind:    domain.EventCloseRequested,
			Payload: json.RawMessage(fmt.Sprintf(`{"exit":{"source":"in_hand","exit_spread_pct":%q}}`, delta)),
		}}
	}

	got := build(domain.DealsByStrategy, records...).Total

	// The fills closed at no spread, so each quality is what the snapshot showed,
	// turned.
	if got.ExitQualityDeals != 3 || got.NetAPRDriftDeals != 3 || got.NetSpreadDriftDeals != 0 {
		t.Fatalf("total %+v", got)
	}
	wantNull(t, "exit quality", got.ExitQualityMedianPct, "2")
	wantNull(t, "apr drift", got.NetAPRDriftMedian, "-2")
	wantNull(t, "spread drift", got.NetSpreadDriftMedian, "")
}

func TestAReportOfNothing(t *testing.T) {
	got := build(domain.DealsByStrategy)
	if got.Total.Deals != 0 || got.Total.HoldP50 != nil || got.Total.EdgeMedian.Valid || len(got.Groups) != 0 {
		t.Errorf("report %+v", got)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var lists struct {
		Groups  []any `json:"groups"`
		LeftOut []any `json:"left_out"`
	}
	if err := json.Unmarshal(b, &lists); err != nil || lists.Groups == nil || lists.LeftOut == nil {
		t.Errorf("the lists are not arrays: %s", b)
	}
}

// refused is a deal a check stopped: no position, an offer that had moved since
// it was shown.
func refused(id string) domain.DealRecord {
	r := closedDeal(spec{id: id, long: "okx", short: "bybit", apr: "12", top: "2000", net: "0", slipLong: "0"})
	r.Deal.State, r.Deal.EndReason, r.Deal.PositionID = domain.DealStateFailed, domain.DealEndRefused, ""
	r.Deal.OpportunityKey = "funding|BTC/USDT:USDT|okx|bybit"
	r.Deal.OfferDrift = &domain.OfferDrift{NetAPRDelta: null("-30")}
	r.Position, r.PnL = nil, nil
	r.Events = []domain.DealEvent{{Kind: domain.EventNotSent, Actor: domain.Actor{Kind: domain.ActorOperator},
		Payload: json.RawMessage(`{"what":"open","rule":"offer","detail":"below the minimum"}`)}}
	return r
}

// A refused deal is counted, grouped and named, and is in no other figure.
func TestRefusedDealsAreInNoFigure(t *testing.T) {
	without := build(domain.DealsByCloseReason, deals()...)
	with := build(domain.DealsByCloseReason, append(deals(), refused("r1"), refused("r2"))...)

	if got := keys(with); !slices.Equal(got, []string{"normal:4", "refused:2"}) {
		t.Errorf("groups %v", got)
	}
	want := without.Total
	want.Deals += 2
	want.CloseReasons = append(slices.Clone(want.CloseReasons), domain.DealReportCount{Reason: "refused", Deals: 2})
	gotJSON, _ := json.Marshal(with.Total)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("total %s, want %s", gotJSON, wantJSON)
	}
	if len(with.LeftOut) != 2 || with.LeftOut[0].Reason != domain.NoEdgeRefused || with.LeftOut[0].Detail != "below the minimum" {
		t.Errorf("left out %+v", with.LeftOut)
	}
	for by, group := range map[domain.DealReportBy]string{
		domain.DealsByActor:      "operator:1",
		domain.DealsByAPRBand:    "10-25:2", // with the deal at 10 %
		domain.DealsByStrategy:   "funding:5",
		domain.DealsByTopUSDBand: "1k-10k:2", // with the deal at 1000
	} {
		if got := keys(build(by, append(deals(), refused("r1"))...)); !slices.Contains(got, group) {
			t.Errorf("by %s: %v, want %s", by, got, group)
		}
	}
}

// Each deal that ran by rules is listed with what they did, and why a figure is
// not known (issue #362).
func TestDealsThatRanByRulesAreListed(t *testing.T) {
	rec := held("by-rules")
	rec.WorkOrders = []domain.WorkOrder{{
		ID: "work-1", Phase: domain.WorkEntry, State: domain.WorkWaiting,
		Entry: &domain.EntryTerms{},
	}}

	got := build(domain.DealsByStrategy, rec, held("plain"))

	if len(got.Rules) != 1 || got.Rules[0].DealID != "by-rules" || got.Rules[0].WorkOrderID != "work-1" ||
		len(got.Rules[0].Gaps) == 0 {
		t.Fatalf("rules %+v", got.Rules)
	}
}
