package dealtrace_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealtrace"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func null(s string) decimal.NullDecimal { return decimal.NewNullDecimal(dec(s)) }

// opened is when the fixture's position was opened; a settlement is due 8 h
// later on each leg, and every 8 h after that.
var opened = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

const closedAfter = 20 * time.Hour // past the settlements at 08:00 and 16:00

func event(kind domain.DealEventKind, after time.Duration, actor domain.ActorKind, payload any) domain.DealEvent {
	b, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return domain.DealEvent{Kind: kind, At: opened.Add(after), Actor: domain.Actor{Kind: actor}, Payload: b}
}

// fundingDeal is a funding deal that was closed by the operator: long quoted at
// 100 and short at 100.5, 2 of the base asset on each leg, the offer's rates
// worth 3 over the settlements held and its fees 0.4, so 3.6 is expected, and
// 1.8 was made.
func fundingDeal() domain.DealRecord {
	openedAt, closedAt := opened, opened.Add(closedAfter)
	leg := func(venue string) domain.ArbitrageLeg {
		return domain.ArbitrageLeg{ExchangeID: venue, IntervalHours: 8, NextFundingAt: opened.Add(8 * time.Hour)}
	}
	arb := &domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT",
		Funding: &domain.FundingArbitrage{
			Long: leg("okx"), Short: leg("bybit"),
			Fees:        domain.ArbitrageFees{NetAPRAfterFees: dec("12.5")},
			EntryTopUSD: null("5000"),
			History:     &domain.FundingPaid{PaidPct7d: null("0.84"), Window7d: domain.FundingWindow{Complete: true}},
		},
	}
	expected := dec("3")
	return domain.DealRecord{
		Deal: domain.Deal{
			ID: "d1", UserID: "u1", Strategy: domain.ArbitrageTypeFunding, Origin: domain.DealOriginOperator,
			OpportunityKey: "funding|BTC/USDT:USDT|okx|bybit", State: domain.DealStateClosed,
			EndReason: "normal", PositionID: "p1", CreatedAt: opened, EndedAt: &closedAt,
			OfferAtCreate: domain.Offer{
				Schema: domain.OfferSchemaV1, Key: "k", Version: "v1:aaaa", ReadAt: opened, Arbitrage: arb,
			},
		},
		Position: &domain.Position{
			ID: "p1", Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusClosed, ArbitrageType: domain.ArbitrageTypeFunding,
			LongExchangeID: "okx", ShortExchangeID: "bybit", OpenedAt: &openedAt, ClosedAt: &closedAt,
			CloseReason: domain.CloseReasonNormal,
		},
		PnL: &domain.PositionPnL{
			PositionID: "p1", Status: domain.PositionStatusClosed, Currency: "USDT", Complete: true,
			Net: dec("1.8"), Funding: dec("2.5"),
			Long:  domain.LegPnL{ExchangeID: "okx", ExitPrice: dec("101")},
			Short: domain.LegPnL{ExchangeID: "bybit", ExitPrice: dec("101.101")},
			Expected: &domain.ExpectedPnL{
				EntrySpreadPct: dec("0.4988"), FilledEntrySpreadPct: dec("0.2"),
				Long:    domain.LegSlippage{ExpectedPrice: dec("100"), FilledPrice: dec("100"), BaseQty: dec("2"), SlippagePct: dec("0.009")},
				Short:   domain.LegSlippage{ExpectedPrice: dec("100.5"), FilledPrice: dec("100.5"), BaseQty: dec("2"), SlippagePct: dec("-0.021")},
				Funding: &expected, FundingSettlements: 4, FundingRecorded: 4, Fees: dec("0.4"),
			},
			Entries: []domain.PnLEntry{
				{Kind: domain.PnLKindFunding}, {Kind: domain.PnLKindFunding}, {Kind: domain.PnLKindFee},
			},
		},
		Events: []domain.DealEvent{
			event(domain.EventCreated, 0, domain.ActorOperator, domain.CreatedEvent{}),
			event(domain.EventOpened, 0, domain.ActorPositionManager, domain.OpenedEvent{Status: domain.PositionStatusOpen}),
			event(domain.EventCloseRequested, closedAfter, domain.ActorOperator, domain.CloseRequestedEvent{Reason: domain.CloseReasonNormal}),
			event(domain.EventExitSnapshot, closedAfter, domain.ActorOperator, domain.ExitSnapshot{
				Source: domain.ExitRedisAfterSignal, ExitSpreadPct: null("0.05"), TakenAt: opened.Add(closedAfter),
			}),
			event(domain.EventClosed, closedAfter, domain.ActorPositionManager, domain.ClosedEvent{CloseReason: domain.CloseReasonNormal}),
		},
		Orders: []domain.ExchangeOrder{{ClientOrderID: "c1", ExchangeID: "okx", Leg: "long", Action: "open", Step: 1, Status: "closed"}},
	}
}

// spreadDeal is a spread deal that reached its target: quoted at 100 and 101,
// so at a mid of 100.5, with an entry spread of 1 % and a target of 0.2 %, on 2
// of the base asset: (1 - 0.2) % of 201, less fees of 0.4, is 1.208.
func spreadDeal() domain.DealRecord {
	rec := fundingDeal()
	rec.Deal.Strategy = domain.ArbitrageTypeSpread
	rec.Deal.OfferAtCreate.Arbitrage = &domain.Arbitrage{
		Type: domain.ArbitrageTypeSpread, Symbol: "BTC/USDT:USDT",
		Spread: &domain.SpreadArbitrage{NetSpreadPct: dec("0.8"), EntryTopUSD: null("500")},
	}
	rec.Position.ArbitrageType = domain.ArbitrageTypeSpread
	rec.Position.TargetSpreadPct = dec("0.2")
	rec.PnL.Expected.Short.ExpectedPrice = dec("101")
	rec.PnL.Expected.EntrySpreadPct = dec("1")
	rec.PnL.Expected.Funding = nil
	return rec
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

func hasGap(trace domain.DealTrace, phase domain.TracePhase, part string) bool {
	return slices.ContainsFunc(trace.Gaps, func(g domain.TraceGap) bool {
		return g.Phase == phase && strings.Contains(g.Reason, part)
	})
}

func TestAClosedFundingDeal(t *testing.T) {
	got := dealtrace.Assemble(fundingDeal())

	if !got.Offer.Typed || got.Offer.Version != "v1:aaaa" {
		t.Errorf("offer %+v", got.Offer)
	}
	wantNull(t, "net apr", got.Offer.NetAPRPct, "12.5")
	// 3 of funding, less 0.4 of fees, plus (100.5 - 100) x 2.
	wantNull(t, "expected net", got.Result.ExpectedNet, "3.6")
	wantNull(t, "net", got.Result.Net, "1.8")
	wantNull(t, "edge", got.Result.EdgeCaptured, "0.5")
	if got.Result.NoEdge != nil || !got.Result.Complete || got.Result.Currency != "USDT" {
		t.Errorf("result %+v", got.Result)
	}

	// The leg's slippage in basis points.
	if got.Entry.Long == nil || !got.Entry.Long.SlippageBp.Equal(dec("0.9")) || got.Entry.Long.Venue != "okx" ||
		got.Entry.Short == nil || !got.Entry.Short.SlippageBp.Equal(dec("-2.1")) {
		t.Errorf("entry %+v %+v", got.Entry.Long, got.Entry.Short)
	}
	if got.Held.HoldSecs == nil || *got.Held.HoldSecs != int64(closedAfter/time.Second) {
		t.Errorf("hold %v", got.Held.HoldSecs)
	}

	f := got.Funding
	if f == nil || f.Settlements != 4 || f.Payments != 2 {
		t.Fatalf("funding %+v", f)
	}
	wantNull(t, "expected funding", f.Expected, "3")
	wantNull(t, "paid funding", f.Paid, "2.5")
	// Two settlements of 8 h on each leg stand for 16 h: 0.84 % of 200.5 over
	// 168 h, for 16 of them.
	wantNull(t, "baseline", f.Paid7dBaseline, "0.1604")

	if got.Exit.RequestedBy == nil || got.Exit.RequestedBy.Kind != domain.ActorOperator ||
		got.Exit.SnapshotSource != domain.ExitRedisAfterSignal {
		t.Errorf("exit %+v", got.Exit)
	}
	// (101.101 - 101) over their mean, in percent, against 0.05 in the snapshot.
	filled := dec("0.101").Div(dec("101.0505")).Mul(dec("100"))
	if !got.Exit.FilledSpreadPct.Valid || !got.Exit.FilledSpreadPct.Decimal.Equal(filled) ||
		!got.Exit.QualityPct.Valid || !got.Exit.QualityPct.Decimal.Equal(filled.Sub(dec("0.05"))) {
		t.Errorf("exit spreads %+v", got.Exit)
	}
	if len(got.Orders) != 1 || got.Orders[0].ClientOrderID != "c1" {
		t.Errorf("orders %+v", got.Orders)
	}
	if len(got.Gaps) != 0 {
		t.Errorf("gaps %+v, want none", got.Gaps)
	}
}

func TestAClosedSpreadDeal(t *testing.T) {
	got := dealtrace.Assemble(spreadDeal())

	if got.Funding != nil {
		t.Errorf("funding of a spread deal: %+v", got.Funding)
	}
	wantNull(t, "net spread", got.Offer.NetSpreadPct, "0.8")
	wantNull(t, "expected net", got.Result.ExpectedNet, "1.208")
	if !got.Result.EdgeCaptured.Valid || !got.Result.EdgeCaptured.Decimal.Equal(dec("1.8").Div(dec("1.208"))) {
		t.Errorf("edge %+v", got.Result.EdgeCaptured)
	}
}

// The baseline counts the hours the settlements of both legs stand for.
func TestTheBaselineOfLegsWithOtherIntervals(t *testing.T) {
	rec := fundingDeal()
	long := &rec.Deal.OfferAtCreate.Arbitrage.Funding.Long
	long.IntervalHours, long.NextFundingAt = 4, opened.Add(4*time.Hour)
	closedAt := opened.Add(9 * time.Hour)
	rec.Position.ClosedAt = &closedAt

	// Long settles at 04:00 and 08:00, short at 08:00: 8 h each.
	got := dealtrace.Assemble(rec).Funding
	wantNull(t, "baseline", got.Paid7dBaseline, "0.0802")
}

// Whatever cannot be said is null, and the reason is given: nothing is guessed.
func TestADealWithoutAnEdge(t *testing.T) {
	for name, tt := range map[string]struct {
		base     func() domain.DealRecord
		change   func(*domain.DealRecord)
		reason   string
		detail   string
		net      string // the net that is still known
		expected string
	}{
		"cancelled": {
			change: func(r *domain.DealRecord) {
				r.Deal.State, r.Deal.PositionID, r.Position, r.PnL = domain.DealStateCancelled, "", nil, nil
			},
			reason: domain.NoEdgeNeverOpened, detail: "cancelled before anything was sent",
		},
		"armed": {
			change: func(r *domain.DealRecord) {
				r.Deal.State, r.Deal.PositionID, r.Position, r.PnL = domain.DealStateArmed, "", nil, nil
			},
			reason: domain.NoEdgeNotClosed, detail: "has not entered",
		},
		"expired": {
			change: func(r *domain.DealRecord) {
				r.Deal.State, r.Deal.PositionID, r.Position, r.PnL = domain.DealStateExpired, "", nil, nil
			},
			reason: domain.NoEdgeNeverOpened, detail: "expired",
		},
		"failed with costs": {
			change: func(r *domain.DealRecord) {
				r.Deal.State, r.Position.Status, r.Position.ErrorMessage = domain.DealStateFailed, domain.PositionStatusFailed, "short leg refused"
				r.PnL.Status = domain.PositionStatusFailed
			},
			reason: domain.NoEdgeNeverOpened, detail: "short leg refused", net: "1.8",
		},
		"still held": {
			change: func(r *domain.DealRecord) {
				r.Deal.State, r.Position.Status, r.PnL.Status = domain.DealStateHeld, domain.PositionStatusOpen, domain.PositionStatusOpen
			},
			reason: domain.NoEdgeNotClosed, detail: "open", net: "1.8",
		},
		"no stored P&L": {
			change: func(r *domain.DealRecord) { r.PnL = nil },
			reason: domain.NoEdgePnLIncomplete, detail: "no P&L is stored",
		},
		"a P&L of before the close": {
			change: func(r *domain.DealRecord) { r.PnL.Status = domain.PositionStatusOpen },
			reason: domain.NoEdgePnLIncomplete, detail: "was open", net: "1.8",
		},
		"an incomplete P&L": {
			change: func(r *domain.DealRecord) {
				r.PnL.Complete, r.PnL.Issues = false, []string{"long close order 7: no fill", "another"}
			},
			reason: domain.NoEdgePnLIncomplete, detail: "no fill (and 1 more)", net: "1.8",
		},
		"legacy, untyped, whatever its P&L compared": {
			change: func(r *domain.DealRecord) {
				r.Deal.Origin = domain.DealOriginLegacy
				r.Deal.OfferAtCreate = domain.Offer{Schema: domain.OfferSchemaLegacy, Legacy: json.RawMessage(`{}`)}
			},
			reason: domain.NoEdgeLegacyUntyped, detail: "before offers were typed", net: "1.8",
		},
		"no opportunity listed": {
			change: func(r *domain.DealRecord) {
				r.Deal.OfferAtCreate.Arbitrage, r.Deal.OfferAtCreate.Absent = nil, domain.OfferGone
			},
			reason: domain.NoEdgeNoExpected, detail: "no opportunity was listed", net: "1.8",
		},
		"nothing compared": {
			change: func(r *domain.DealRecord) {
				r.PnL.Expected, r.PnL.ExpectedNote = nil, "both legs have no opening fill to compare"
			},
			reason: domain.NoEdgeNoExpected, detail: "no opening fill", net: "1.8",
		},
		"a P&L from before base quantities": {
			change: func(r *domain.DealRecord) { r.PnL.Expected.Long.BaseQty = decimal.Zero },
			reason: domain.NoEdgeNoExpected, detail: "recompute", net: "1.8",
		},
		"no funding rates": {
			change: func(r *domain.DealRecord) { r.PnL.Expected.Funding = nil },
			reason: domain.NoEdgeNoExpected, detail: "when both legs settle", net: "1.8",
		},
		"a spread with no target": {
			base:   spreadDeal,
			change: func(r *domain.DealRecord) { r.Position.TargetSpreadPct = decimal.Zero },
			reason: domain.NoEdgeNoExpected, detail: "no target spread", net: "1.8",
		},
		"nothing expected to be made": {
			change: func(r *domain.DealRecord) { r.PnL.Expected.Fees = dec("4") },
			reason: domain.NoEdgeExpectedNotPositive, detail: "not above zero", net: "1.8", expected: "0",
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := fundingDeal
			if tt.base != nil {
				base = tt.base
			}
			rec := base()
			tt.change(&rec)

			got := dealtrace.Assemble(rec)

			why := got.Result.NoEdge
			if why == nil || why.Reason != tt.reason || !strings.Contains(why.Detail, tt.detail) {
				t.Fatalf("no edge = %+v, want %s with %q", why, tt.reason, tt.detail)
			}
			wantNull(t, "edge", got.Result.EdgeCaptured, "")
			wantNull(t, "expected", got.Result.ExpectedNet, tt.expected)
			wantNull(t, "net", got.Result.Net, tt.net)
			if !hasGap(got, domain.PhaseResult, tt.detail) {
				t.Errorf("gaps %+v do not say why", got.Gaps)
			}
			summary := dealtrace.Summarize(rec)
			if summary.ID != "d1" || summary.NoEdge == nil || summary.NoEdge.Reason != tt.reason ||
				summary.Symbol != "BTC/USDT:USDT" || summary.LongExchangeID != "okx" || summary.ShortExchangeID != "bybit" {
				t.Errorf("summary %+v: a deal is listed whatever it lacks", summary)
			}
		})
	}
}

func TestALegacyDealSaysWhatWasNeverRecorded(t *testing.T) {
	rec := fundingDeal()
	rec.Deal.Origin = domain.DealOriginLegacy
	rec.Deal.OfferAtCreate = domain.Offer{Schema: domain.OfferSchemaLegacy, Absent: domain.OfferLegacyEmpty}
	// Only the derived events.
	rec.Events = []domain.DealEvent{
		event(domain.EventCreated, -time.Minute, domain.ActorUnknown, domain.CreatedEvent{}),
		event(domain.EventClosed, closedAfter+time.Hour, domain.ActorUnknown, domain.ClosedEvent{}),
	}

	got := dealtrace.Assemble(rec)

	if got.Entry.Long != nil || got.Funding.Expected.Valid || got.Exit.RequestedBy != nil {
		t.Errorf("something was made up: %+v", got)
	}
	// With no opened event, the hold time is the position's own.
	if got.Held.HoldSecs == nil || *got.Held.HoldSecs != int64(closedAfter/time.Second) {
		t.Errorf("hold %v", got.Held.HoldSecs)
	}
	for phase, part := range map[domain.TracePhase]string{
		domain.PhaseEntry: "from before deals", domain.PhaseOffer: "before offers were typed",
		domain.PhaseExit: "no close request",
	} {
		if !hasGap(got, phase, part) {
			t.Errorf("no %s gap saying %q in %+v", phase, part, got.Gaps)
		}
	}
}

func TestWhatAnAutomaticCloseSaw(t *testing.T) {
	rec := fundingDeal()
	trigger := &domain.ExitTrigger{Rule: domain.TriggerTargetReached, Observed: dec("0.004"), Threshold: dec("0.005")}
	rec.Events = []domain.DealEvent{
		event(domain.EventCloseRequested, time.Hour, domain.ActorOperator, domain.CloseRequestedEvent{}),
		event(domain.EventCloseNotSent, time.Hour, domain.ActorOperator, domain.ErrorEvent{Error: "nobody listening"}),
		event(domain.EventCloseRequested, closedAfter, domain.ActorSpreadMonitor, domain.CloseRequestedEvent{
			Reason: domain.CloseReasonTargetReached,
			Exit:   &domain.ExitSnapshot{Source: domain.ExitInHand, ExitSpreadPct: null("0.004"), Trigger: trigger},
		}),
	}

	got := dealtrace.Assemble(rec).Exit

	if got.RequestedBy.Kind != domain.ActorSpreadMonitor || got.SnapshotSource != domain.ExitInHand ||
		got.Trigger == nil || got.Trigger.Rule != domain.TriggerTargetReached || !got.QualityPct.Valid ||
		!slices.Equal(got.Failures, []string{"nobody listening"}) {
		t.Errorf("exit %+v", got)
	}
}

// A leg reduced before the close leaves an average exit price that is not the
// close's.
func TestExitQualityOfAReducedPosition(t *testing.T) {
	for name, e := range map[string]domain.DealEvent{
		"reduced":    event(domain.EventSizeChanged, time.Hour, domain.ActorPositionManager, domain.SizeEvent{Action: "reduce", BaseQty: dec("1")}),
		"rebalanced": event(domain.EventRebalanced, time.Hour, domain.ActorReactor, domain.RebalancedEvent{Leg: "long"}),
	} {
		t.Run(name, func(t *testing.T) {
			rec := fundingDeal()
			rec.Events = append(rec.Events, e)

			got := dealtrace.Assemble(rec)

			wantNull(t, "filled spread", got.Exit.FilledSpreadPct, "")
			wantNull(t, "quality", got.Exit.QualityPct, "")
			if !hasGap(got, domain.PhaseExit, "reduced before the close") {
				t.Errorf("gaps %+v", got.Gaps)
			}
		})
	}
}

func TestTheBaselineWithoutHistory(t *testing.T) {
	rec := fundingDeal()
	missing := []domain.FundingMissing{{ExchangeID: "okx", Side: domain.PositionSideLong, Reason: domain.FundingNotYetBackfilled}}
	rec.Deal.OfferAtCreate.Arbitrage.Funding.History = &domain.FundingPaid{Window7d: domain.FundingWindow{Missing: missing}}

	got := dealtrace.Assemble(rec)

	wantNull(t, "baseline", got.Funding.Paid7dBaseline, "")
	if !slices.Equal(got.Funding.Paid7dMissing, missing) || !hasGap(got, domain.PhaseFunding, "not_yet_backfilled") {
		t.Errorf("funding %+v, gaps %+v", got.Funding, got.Gaps)
	}

	rec.Deal.OfferAtCreate.Arbitrage.Funding.History = nil
	if got := dealtrace.Assemble(rec).Funding; got.Paid7dBaseline.Valid || got.Paid7dNote == "" {
		t.Errorf("funding %+v", got)
	}
}

func TestFeedHoldsArePaired(t *testing.T) {
	held := domain.FeedEvent{Path: "spread_monitor", Venue: "okx", CredentialID: "c"}
	other := domain.FeedEvent{Path: "auto_close", Venue: "bybit", CredentialID: "c"}
	rec := fundingDeal()
	rec.Events = []domain.DealEvent{
		event(domain.EventFeedHeld, time.Hour, domain.ActorSpreadMonitor, held),
		// A restart records the hold again: it began where it first did.
		event(domain.EventFeedHeld, time.Hour+10*time.Second, domain.ActorSpreadMonitor, held),
		event(domain.EventFeedReleased, time.Hour+41*time.Second, domain.ActorSpreadMonitor, held),
		event(domain.EventFeedHeld, 2*time.Hour, domain.ActorSpreadMonitor, held),
		event(domain.EventFeedReleased, 2*time.Hour+time.Second, domain.ActorSpreadMonitor, held),
		event(domain.EventFeedHeld, 3*time.Hour, domain.ActorReactor, other),
	}

	got := dealtrace.Assemble(rec).Held.FeedHolds

	want := []domain.TraceFeedHold{
		{Path: "spread_monitor", Venue: "okx", Holds: 2, HeldSecs: 42},
		{Path: "auto_close", Venue: "bybit", Holds: 1, StillHeld: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("holds %+v, want %+v", got, want)
	}
}

func TestWhatHappenedWhileOpeningAndHolding(t *testing.T) {
	rec := fundingDeal()
	rec.Events = append(rec.Events,
		event(domain.EventStep, 0, domain.ActorPositionManager, domain.StepEvent{N: 1, Outcome: domain.StepFilled}),
		event(domain.EventNotSent, 0, domain.ActorPositionManager, domain.NotSentEvent{What: "step 2", Rule: domain.RuleOrderGuard, Detail: "cap"}),
		event(domain.EventMarginDone, time.Hour, domain.ActorPositionManager, domain.MarginEvent{Leg: "short", Amount: dec("200")}),
		event(domain.EventSizeFailed, time.Hour, domain.ActorPositionManager, domain.SizeEvent{Action: "increase", Error: "refused"}),
		// A payload cut to fit its cap is said, not read as empty.
		domain.DealEvent{Kind: domain.EventStep, Payload: json.RawMessage(`{"truncated":true}`)},
	)

	got := dealtrace.Assemble(rec)

	if len(got.Entry.Steps) != 1 || len(got.Entry.NotSent) != 1 || len(got.Held.Margin) != 1 || len(got.Held.SizeChanges) != 1 {
		t.Errorf("entry %+v, held %+v", got.Entry, got.Held)
	}
	if !hasGap(got, domain.PhaseEntry, "step event holds no payload") {
		t.Errorf("gaps %+v", got.Gaps)
	}
}

// A deleted position leaves what the opportunity key names.
func TestTradeOfADeletedPosition(t *testing.T) {
	rec := fundingDeal()
	rec.Position = nil
	symbol, long, short := dealtrace.Trade(rec)
	if symbol != "BTC/USDT:USDT" || long != "okx" || short != "bybit" {
		t.Errorf("%s %s %s", symbol, long, short)
	}
}

// refusedByTheAPI is a deal of a POST /v1/deals that was refused: no position.
func refusedByTheAPI() domain.DealRecord {
	rec := fundingDeal()
	at := opened
	rec.Deal.State, rec.Deal.EndReason, rec.Deal.PositionID, rec.Deal.EndedAt = domain.DealStateFailed, domain.DealEndRefused, "", &at
	rec.Position, rec.PnL, rec.Orders = nil, nil, nil
	rec.Events = []domain.DealEvent{event(domain.EventNotSent, 0, domain.ActorOperator,
		domain.NotSentEvent{What: "open", Rule: domain.RuleOffer, Code: domain.CodeEdgeBelowMinimum, Detail: "below the minimum"})}
	return rec
}

// refusedByPositionManager is a position that failed with nothing sent, and the
// complete zero P&L that is stored of it.
func refusedByPositionManager() domain.DealRecord {
	rec := fundingDeal()
	rec.Deal.State, rec.Deal.EndReason = domain.DealStateFailed, domain.DealEndRefused
	rec.Position.Status, rec.Position.OpenedAt, rec.Position.ClosedAt = domain.PositionStatusFailed, nil, nil
	rec.Position.ErrorMessage = "open not sent: kill switch"
	rec.PnL = &domain.PositionPnL{PositionID: "p1", Status: domain.PositionStatusFailed, Currency: "USDT", Complete: true}
	rec.Orders = nil
	rec.Events = []domain.DealEvent{
		event(domain.EventNotSent, 0, domain.ActorPositionManager,
			domain.NotSentEvent{What: "open", Rule: domain.RuleOrderGuard, Detail: "kill switch"}),
		event(domain.EventFailed, 0, domain.ActorPositionManager, domain.ErrorEvent{Error: "open not sent: kill switch"}),
	}
	return rec
}

// A refused deal has no result, whatever P&L is stored, and says what stopped it.
func TestARefusedDealHasNoResult(t *testing.T) {
	for name, tc := range map[string]struct {
		rec    domain.DealRecord
		detail string
	}{
		"by the API":                          {refusedByTheAPI(), "below the minimum"},
		"by position-manager":                 {refusedByPositionManager(), "kill switch"},
		"by position-manager, with no events": {withoutEvents(refusedByPositionManager()), "open not sent: kill switch"},
		"by the API, with no events":          {withoutEvents(refusedByTheAPI()), "the open was refused"},
	} {
		t.Run(name, func(t *testing.T) {
			got := dealtrace.Assemble(tc.rec)

			r := got.Result
			if r.Net.Valid || r.Complete || r.ExpectedNet.Valid || r.EdgeCaptured.Valid || r.Currency != "" || r.ClosedAt != nil {
				t.Errorf("result %+v", r)
			}
			if r.NoEdge == nil || r.NoEdge.Reason != domain.NoEdgeRefused || r.NoEdge.Detail != tc.detail {
				t.Errorf("no edge %+v, want %q", r.NoEdge, tc.detail)
			}
			if got.Funding != nil {
				t.Errorf("funding %+v", got.Funding)
			}
			if got.Entry.Long != nil || got.Held.HoldSecs != nil {
				t.Errorf("entry %+v, held %+v", got.Entry, got.Held)
			}
			// The offer read at the time is shown.
			if got.Offer.Version != "v1:aaaa" || !got.Offer.NetAPRPct.Valid {
				t.Errorf("offer %+v", got.Offer)
			}
			if tc.rec.Position == nil && !hasGap(got, domain.PhaseEntry, "the open was refused, so it never had a position") {
				t.Errorf("gaps %+v", got.Gaps)
			}
			if hasGap(got, domain.PhaseEntry, "deleted") {
				t.Errorf("gaps %+v", got.Gaps)
			}
		})
	}
}

func withoutEvents(rec domain.DealRecord) domain.DealRecord {
	rec.Events = nil
	return rec
}

// A failed deal that was not refused is as it was: a failure after an order was
// sent has a result.
func TestAFailedDealThatWasNotRefusedKeepsItsNet(t *testing.T) {
	rec := refusedByPositionManager()
	rec.Deal.EndReason = ""
	rec.PnL.Net = dec("-0.3")

	got := dealtrace.Assemble(rec)

	if !got.Result.Net.Valid || !got.Result.Complete || got.Result.NoEdge == nil ||
		got.Result.NoEdge.Reason != domain.NoEdgeNeverOpened || got.Funding == nil {
		t.Errorf("result %+v, funding %+v", got.Result, got.Funding)
	}
}

// ruled is the funding deal as one that was entered in two chunks and exited in
// one, by rules.
func ruled() domain.DealRecord {
	rec := fundingDeal()
	first, ended := opened.Add(time.Minute), opened.Add(closedAfter)
	rule := func(figure domain.Figure, op domain.RuleOp, limit string, allAtOnce bool) []domain.Rule {
		return []domain.Rule{{AllAtOnce: allAtOnce, Conditions: []domain.Condition{{Figure: figure, Op: op, Limit: dec(limit)}}}}
	}
	rec.WorkOrders = []domain.WorkOrder{{
		ID: "work-1", Phase: domain.WorkExit, State: domain.WorkEnded, EndReason: domain.WorkComplete,
		EntryEndReason: domain.WorkComplete, Chunks: 3, CreatedAt: opened, EndedAt: &ended,
		Entry: &domain.EntryTerms{Rules: rule(domain.FigureSpread, domain.OpAbove, "0.1", false)},
		Exit:  &domain.ExitTerms{Rules: rule(domain.FigureSpread, domain.OpBelow, "0", true)},
		Progress: domain.WorkProgress{
			EntryBaseQty: dec("2"), EntryLongValue: dec("200"), EntryShortValue: dec("201"), EntryChunks: 2, EntryRule: 1,
			ExitBaseQty: dec("2"), ExitLongValue: dec("202"), ExitShortValue: dec("202"), ExitChunks: 1, ExitRule: 1,
			ExitTrigger: "rule", FirstFillAt: &first,
		},
		Baseline: domain.WorkBaseline{
			EntrySpread: null("0.3"), FundingAPR: null("12"), FundingAPRAtFill: null("11"), FundingAPRAtEnd: null("3"),
		},
	}}
	return rec
}

// A deal that ran by rules says what they did (issue #362), and why a figure it
// does not give is not known.
func TestADealThatRanByRules(t *testing.T) {
	got := dealtrace.Assemble(ruled())
	r := got.Rules
	if r == nil || r.Entry == nil || r.Exit == nil {
		t.Fatalf("rules %+v", r)
	}
	if r.WorkOrderID != "work-1" || r.EndReason != domain.WorkComplete || r.Chunks != 3 ||
		r.WaitedSecs == nil || *r.WaitedSecs != 60 || r.LastedSecs == nil || *r.LastedSecs != int64(closedAfter/time.Second) {
		t.Errorf("rules %+v", r)
	}
	wantNull(t, "funding received", r.FundingReceived, "2.5")
	wantNull(t, "funding at arm", r.FundingAPRAtArm, "12")
	wantNull(t, "funding at first fill", r.FundingAPRAtFirstFill, "11")
	wantNull(t, "funding at end", r.FundingAPRAtEnd, "3")
	if r.Entry.Rule != 1 || r.Entry.Chunks != 2 || !r.Entry.BaseQty.Equal(dec("2")) ||
		!slices.Equal(r.Entry.Rules, []string{"spread > 0.1"}) {
		t.Errorf("entry %+v", r.Entry)
	}
	wantNull(t, "entry spread when armed", r.Entry.SpreadAtArmPct, "0.3")
	if !r.Entry.SpreadPct.Valid || !r.Entry.SpreadPct.Decimal.IsPositive() {
		t.Errorf("entry spread %v", r.Entry.SpreadPct)
	}
	if r.Exit.Trigger != "rule" || !slices.Equal(r.Exit.Rules, []string{"spread < 0 (all at once)"}) {
		t.Errorf("exit %+v", r.Exit)
	}
	wantNull(t, "exit spread", r.Exit.SpreadPct, "0")
	wantNull(t, "exit spread when armed", r.Exit.SpreadAtArmPct, "")
	if !hasGap(got, domain.PhaseRules, "exit spread when armed") {
		t.Errorf("gaps %+v", got.Gaps)
	}

	if dealtrace.Assemble(fundingDeal()).Rules != nil {
		t.Error("a deal without a work order has rules")
	}
}

func TestAnOrderThatHasNotFilledSaysSo(t *testing.T) {
	rec := ruled()
	o := &rec.WorkOrders[0]
	o.Phase, o.State, o.EndReason, o.EntryEndReason, o.EndedAt, o.Chunks = domain.WorkEntry, domain.WorkWaiting, "", "", nil, 0
	o.Progress, o.Baseline, o.Exit = domain.WorkProgress{}, domain.WorkBaseline{}, nil
	rec.PnL = nil

	got := dealtrace.Assemble(rec)

	r := got.Rules
	if r == nil || r.Exit != nil || r.Entry == nil || r.WaitedSecs != nil || r.LastedSecs != nil {
		t.Fatalf("rules %+v", r)
	}
	for _, part := range []string{
		"time taken: the order has not ended", "funding received: no P&L", "funding when armed",
		"funding at the first fill: no chunk", "funding at the end: the order has not ended",
		"entry spread: no chunk", "entry spread when armed",
	} {
		if !hasGap(got, domain.PhaseRules, part) {
			t.Errorf("no gap %q in %+v", part, got.Gaps)
		}
	}
}

// Exit rules given after the entry's order had ended: the entry is told from
// the first order and the exit from the second.
func TestADealWhoseExitRulesWereGivenLater(t *testing.T) {
	rec := ruled()
	entry := rec.WorkOrders[0]
	entry.Phase, entry.EndReason, entry.Exit, entry.Chunks = domain.WorkEntry, domain.WorkComplete, nil, 2
	entry.Progress.ExitChunks, entry.Progress.ExitBaseQty = 0, decimal.Zero
	ended := opened.Add(time.Hour)
	entry.EndedAt = &ended
	exit := rec.WorkOrders[0]
	exit.ID, exit.Entry, exit.Chunks, exit.CreatedAt = "work-2", nil, 1, opened.Add(2*time.Hour)
	exit.Progress.EntryChunks, exit.Progress.FirstFillAt, exit.Progress.EntryBaseQty = 0, nil, decimal.Zero
	exit.EntryEndReason = ""
	exit.Baseline = domain.WorkBaseline{ExitSpread: null("0.1"), FundingAPR: null("4"), FundingAPRAtEnd: null("2")}
	rec.WorkOrders = []domain.WorkOrder{entry, exit}

	r := dealtrace.Assemble(rec).Rules

	if r == nil || r.Entry == nil || r.Exit == nil {
		t.Fatalf("rules %+v", r)
	}
	if r.WorkOrderID != "work-2" || r.EntryEndReason != domain.WorkComplete || r.Chunks != 3 || r.Entry.Chunks != 2 ||
		r.Exit.Chunks != 1 || r.WaitedSecs == nil || *r.WaitedSecs != 60 {
		t.Errorf("rules %+v", r)
	}
	wantNull(t, "funding at arm", r.FundingAPRAtArm, "12")
	wantNull(t, "funding at first fill", r.FundingAPRAtFirstFill, "11")
	wantNull(t, "funding at end", r.FundingAPRAtEnd, "2")
	wantNull(t, "exit spread when armed", r.Exit.SpreadAtArmPct, "0.1")
}
