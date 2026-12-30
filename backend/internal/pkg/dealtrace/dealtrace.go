// Package dealtrace assembles one deal from what is stored about it: the deal,
// its events, its position and the position's stored P&L (issue #211, design in
// #205). It reads nothing itself and computes no P&L, so the same rows always
// give the same trace. It also defines every per-deal figure of the reports, so
// that "gembo deals show" and "gembo deals report" cannot disagree.
//
// Nothing is estimated. A figure that what is stored does not give is null, and
// the trace says why in Gaps (or, for the edge, in Result.NoEdge):
//
//   - The offer is the API's read at create. A deal from before offers were typed
//     has nothing compared with its offer, whatever its stored P&L says.
//   - The stored P&L counts as complete only when it says so and is of the
//     position's present status: one computed before the position closed lacks
//     what closed it.
//   - Net is the stored net. It is the deal's result only when it is complete.
//   - Expected net, of a closed deal with a complete P&L and a typed offer:
//     funding: the offer's rates held constant at each settlement the position
//     was held over, less the offer's taker fees on what was filled, plus the
//     offer's price difference (short bid less long ask) on the quantity both
//     legs opened with;
//     spread: (the offer's spread less the position's target spread) on that
//     quantity at the middle of the offer's two quotes, less the same fees. With
//     no target there was no promise.
//   - Edge captured is net over expected net, when expected net is above zero.
//   - The paid-7d baseline, of a closed funding deal, is what the pair had paid
//     in the 7 days before the offer, held for as long as the settlements the
//     position was held over stand for (the mean of the two legs' settlements
//     times their intervals), on the mean of what the two legs opened with.
//   - Entry slippage of a leg is its average opening fill against the offer's
//     quote, in basis points; positive is worse.
//   - Exit quality is the exit spread the closing fills gave less the one the
//     exit snapshot showed, in percentage points; positive cost more. It is not
//     known when a leg was reduced before the close, because a leg's average exit
//     price is then not the close's alone.
//   - Hold time is from the first "opened" event to the "closed" one, or from the
//     position's opened_at to its closed_at where there are no such events.
//   - A refused deal (issue #215), one a check stopped before any order, has no
//     result: no net, no funding and no edge, whatever P&L is stored of the
//     position that failed. Its not_sent event says why.
package dealtrace

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
)

var (
	two       = decimal.NewFromInt(2)
	hundred   = decimal.NewFromInt(100) // also the basis points in a percent
	hoursIn7d = decimal.NewFromInt(7 * 24)
)

// maxDetail is how much of an error text a reason quotes.
const maxDetail = 200

// EventKinds are the events a report needs of each deal: those the figures over
// many deals are taken from. Assemble needs all of them for a whole trace.
var EventKinds = []domain.DealEventKind{
	domain.EventOpened, domain.EventCloseRequested, domain.EventExitSnapshot,
	domain.EventClosed, domain.EventFailed, domain.EventCancelled,
	domain.EventSizeChanged, domain.EventRebalanced, domain.EventNotSent, domain.EventExpired,
}

// builder assembles one trace.
type builder struct {
	rec domain.DealRecord
	out domain.DealTrace
}

func (b *builder) gap(phase domain.TracePhase, format string, args ...any) {
	b.out.Gaps = append(b.out.Gaps, domain.TraceGap{Phase: phase, Reason: fmt.Sprintf(format, args...)})
}

// Assemble is the trace of one deal.
func Assemble(rec domain.DealRecord) domain.DealTrace {
	b := &builder{rec: rec, out: domain.DealTrace{
		Deal: rec.Deal, Events: rec.Events,
		Orders: []domain.TraceOrder{}, Gaps: []domain.TraceGap{},
	}}
	if b.out.Events == nil {
		b.out.Events = []domain.DealEvent{}
	}
	if rec.Deal.Origin == domain.DealOriginLegacy {
		b.gap(domain.PhaseEntry, "made for a position from before deals: the request, who did what and the decisions were never recorded")
	}
	if rec.Position == nil {
		b.gap(domain.PhaseEntry, "%s", noPosition(rec))
	}
	b.offer()
	b.entry()
	b.held()
	b.exit()
	b.rules()
	b.result()
	b.funding()
	for _, o := range rec.Orders {
		b.out.Orders = append(b.out.Orders, domain.TraceOrder{
			ClientOrderID: o.ClientOrderID, ExchangeID: o.ExchangeID, Leg: o.Leg,
			Action: o.Action, Step: o.Step, Status: o.Status,
		})
	}
	return b.out
}

// noPosition says why a deal has no position: it never had one, or the pending
// one it had was deleted.
func noPosition(rec domain.DealRecord) string {
	switch {
	case Refused(rec.Deal):
		return "the open was refused, so it never had a position"
	case rec.Deal.State.Waiting():
		return "the deal has not entered"
	case rec.Deal.State == domain.DealStateExpired:
		return "the deal expired before it entered"
	}
	for _, e := range rec.Events {
		if e.Kind != domain.EventCancelled {
			continue
		}
		var c domain.CancelledEvent
		if json.Unmarshal(e.Payload, &c) == nil && c.Reason == domain.CancelledBeforeEntry {
			return "the deal was cancelled before it entered"
		}
	}
	return "the position was deleted"
}

// Summarize is a deal's row in a list: the figures of its trace. It needs no
// events.
func Summarize(rec domain.DealRecord) domain.DealSummary {
	t := Assemble(rec)
	d := rec.Deal
	s := domain.DealSummary{
		ID: d.ID, PositionID: d.PositionID, OpportunityKey: d.OpportunityKey,
		Strategy: d.Strategy, Origin: d.Origin, State: d.State,
		CreatedAt: d.CreatedAt, ExpiresAt: d.ExpiresAt, EndedAt: d.EndedAt, EndReason: d.EndReason,
		NetAPRPct: t.Offer.NetAPRPct, NetSpreadPct: t.Offer.NetSpreadPct,
		Currency: t.Result.Currency, Net: t.Result.Net, Complete: t.Result.Complete,
		ExpectedNet: t.Result.ExpectedNet, EdgeCaptured: t.Result.EdgeCaptured, NoEdge: t.Result.NoEdge,
	}
	s.Symbol, s.LongExchangeID, s.ShortExchangeID = Trade(rec)
	return s
}

// Trade is what the deal trades and on which venues: the position's, or, once it
// was deleted, what the opportunity key names.
func Trade(rec domain.DealRecord) (symbol, long, short string) {
	if p := rec.Position; p != nil {
		return p.Symbol, p.LongExchangeID, p.ShortExchangeID
	}
	parts := strings.Split(rec.Deal.OpportunityKey, "|")
	if len(parts) != 4 {
		return "", "", ""
	}
	return parts[1], parts[2], parts[3]
}

// typedOffer is the offer's opportunity, nil when the deal has no typed one.
func typedOffer(d domain.Deal) *domain.Arbitrage {
	if d.OfferAtCreate.Schema != domain.OfferSchemaV1 {
		return nil
	}
	return d.OfferAtCreate.Arbitrage
}

// absence says why a typed offer holds no opportunity.
func absence(a domain.OfferAbsence) string {
	switch a {
	case domain.OfferGone:
		return "no opportunity was listed for the pair when the open was asked for"
	case domain.OfferLookupFailed:
		return "the opportunity could not be read when the open was asked for"
	}
	return "no opportunity was stored when the open was asked for"
}

// Refused reports whether a check stopped the open of d, so that nothing was
// sent for it: the API refused it, or position-manager did not send it.
func Refused(d domain.Deal) bool {
	return d.State == domain.DealStateFailed && d.EndReason == domain.DealEndRefused
}

// refusal says what stopped a refused deal: its last not_sent event, else the
// error of its position.
func (b *builder) refusal() string {
	stopped, _ := events[domain.NotSentEvent](b, domain.PhaseResult, domain.EventNotSent)
	if n := len(stopped); n > 0 {
		return cut(stopped[n-1].Detail)
	}
	if p := b.rec.Position; p != nil && p.ErrorMessage != "" {
		return cut(p.ErrorMessage)
	}
	return "the open was refused"
}

func (b *builder) offer() {
	d := b.rec.Deal
	o := d.OfferAtCreate
	out := domain.TraceOffer{
		Typed: o.Schema == domain.OfferSchemaV1, Absent: o.Absent, Version: o.Version,
		ReadAt: o.ReadAt, Drift: d.OfferDrift,
	}
	if !out.Typed {
		b.gap(domain.PhaseOffer, "the offer is from before offers were typed: nothing is compared with it")
	}
	if a := typedOffer(d); a != nil {
		if age, known := a.OldestQuoteAge(o.ReadAt); known && !o.ReadAt.IsZero() {
			ms := age.Milliseconds()
			out.AgeMs = &ms
		}
		switch {
		case a.Funding != nil:
			out.NetAPRPct = decimal.NewNullDecimal(a.Funding.Fees.NetAPRAfterFees)
			out.EntryTopUSD = a.Funding.EntryTopUSD
		case a.Spread != nil:
			out.NetSpreadPct = decimal.NewNullDecimal(a.Spread.NetSpreadPct)
			out.EntryTopUSD = a.Spread.EntryTopUSD
		}
	} else if out.Typed {
		b.gap(domain.PhaseOffer, "%s", absence(o.Absent))
	}
	if s := d.OfferShown; s != nil {
		out.ShownVersion = s.Version
		if s.Arbitrage != nil && s.Arbitrage.Funding != nil {
			recommended := s.Arbitrage.Funding.Recommended
			out.ShownRecommended = &recommended
		}
	}
	if len(d.Bounds) > 0 {
		var bounds domain.DealBounds
		if err := json.Unmarshal(d.Bounds, &bounds); err != nil {
			b.gap(domain.PhaseOffer, "the stored bounds cannot be read")
		} else {
			out.Bounds = &bounds
		}
	}
	b.out.Offer = out
}

// events returns the payloads of the events of these kinds, in the order they
// happened, with the events. One that cannot be read is said, and skipped.
func events[T any](b *builder, phase domain.TracePhase, kinds ...domain.DealEventKind) ([]T, []domain.DealEvent) {
	payloads, list := []T{}, []domain.DealEvent{}
	for _, e := range b.rec.Events {
		if !slices.Contains(kinds, e.Kind) {
			continue
		}
		var (
			p   T
			cut struct {
				Truncated bool `json:"truncated"`
			}
		)
		if json.Unmarshal(e.Payload, &cut) != nil || cut.Truncated || json.Unmarshal(e.Payload, &p) != nil {
			b.gap(phase, "a %s event holds no payload that can be read", e.Kind)
			continue
		}
		payloads, list = append(payloads, p), append(list, e)
	}
	return payloads, list
}

// firstAt is when the first event of a kind happened, nil without one.
func (b *builder) firstAt(kind domain.DealEventKind) *time.Time {
	for _, e := range b.rec.Events {
		if e.Kind == kind {
			at := e.At
			return &at
		}
	}
	return nil
}

// openedAt is when the position was first opened, nil when it never was.
func (b *builder) openedAt() *time.Time {
	if at := b.firstAt(domain.EventOpened); at != nil {
		return at
	}
	if p := b.rec.Position; p != nil {
		return p.OpenedAt
	}
	return nil
}

// closedAt is when the position was closed, nil when it was not.
func (b *builder) closedAt() *time.Time {
	p := b.rec.Position
	if p == nil || p.Status != domain.PositionStatusClosed {
		return nil
	}
	if at := b.firstAt(domain.EventClosed); at != nil && b.firstAt(domain.EventOpened) != nil {
		return at
	}
	return p.ClosedAt
}

// comparison is what the stored P&L holds of the fills against a typed offer, or
// why there is none that can be used.
func (b *builder) comparison() (*domain.ExpectedPnL, string) {
	r := b.rec.PnL
	switch {
	case typedOffer(b.rec.Deal) == nil:
		if b.rec.Deal.OfferAtCreate.Schema != domain.OfferSchemaV1 {
			return nil, "the offer is from before offers were typed"
		}
		return nil, absence(b.rec.Deal.OfferAtCreate.Absent)
	case r == nil:
		return nil, "no P&L is stored"
	case r.Expected == nil:
		if r.ExpectedNote != "" {
			return nil, r.ExpectedNote
		}
		return nil, "the stored P&L holds no comparison with the offer"
	case !r.Expected.Long.BaseQty.IsPositive() || !r.Expected.Short.BaseQty.IsPositive():
		return nil, "the stored P&L is from before base quantities were kept (gembo pnl recompute stores it again)"
	case !r.Expected.Long.ExpectedPrice.IsPositive() || !r.Expected.Short.ExpectedPrice.IsPositive():
		return nil, "the offer holds no quote"
	}
	return r.Expected, ""
}

// incomplete says why the stored P&L is not the whole result, or "".
func (b *builder) incomplete() string {
	r, p := b.rec.PnL, b.rec.Position
	switch {
	case r == nil:
		return "no P&L is stored for it (gembo pnl recompute stores it)"
	case p != nil && r.Status != p.Status:
		return fmt.Sprintf("the stored P&L is of when the position was %s (gembo pnl recompute stores it again)", r.Status)
	case !r.Complete:
		if len(r.Issues) == 0 {
			return "the stored P&L is incomplete"
		}
		why := cut(r.Issues[0])
		if n := len(r.Issues) - 1; n > 0 {
			why += fmt.Sprintf(" (and %d more)", n)
		}
		return why
	}
	return ""
}

func cut(s string) string {
	if r := []rune(s); len(r) > maxDetail {
		return string(r[:maxDetail]) + "..."
	}
	return s
}

func (b *builder) entry() {
	out := domain.TraceEntry{OpenedAt: b.openedAt()}
	out.Steps, _ = events[domain.StepEvent](b, domain.PhaseEntry, domain.EventStep)
	out.NotSent, _ = events[domain.NotSentEvent](b, domain.PhaseEntry, domain.EventNotSent)
	if p := b.rec.Position; p != nil {
		out.StepsTotal = p.StepsTotal
	}
	if opened, _ := events[domain.OpenedEvent](b, domain.PhaseEntry, domain.EventOpened); len(opened) > 0 {
		out.Status = opened[0].Status
	}
	if r := b.rec.PnL; r != nil {
		out.Predicted = r.Predicted
	}
	e, why := b.comparison()
	if e == nil {
		if out.OpenedAt != nil {
			b.gap(domain.PhaseEntry, "the fills are not compared with the offer: %s", why)
		}
		b.out.Entry = out
		return
	}
	leg := func(venue string, s domain.LegSlippage) *domain.TraceLeg {
		return &domain.TraceLeg{
			Venue: venue, QuotedPrice: s.ExpectedPrice, FilledPrice: s.FilledPrice,
			BaseQty: s.BaseQty, SlippageBp: s.SlippagePct.Mul(hundred),
		}
	}
	out.ExpectedSpreadPct = decimal.NewNullDecimal(e.EntrySpreadPct)
	out.FilledSpreadPct = decimal.NewNullDecimal(e.FilledEntrySpreadPct)
	out.Long, out.Short = leg(b.rec.PnL.Long.ExchangeID, e.Long), leg(b.rec.PnL.Short.ExchangeID, e.Short)
	b.out.Entry = out
}

func (b *builder) held() {
	out := domain.TraceHeld{FeedHolds: []domain.TraceFeedHold{}}
	if from, to := b.openedAt(), b.closedAt(); from != nil && to != nil {
		if to.Before(*from) {
			b.gap(domain.PhaseHeld, "it closed before it opened, so its hold time is not known")
		} else {
			secs := int64(to.Sub(*from) / time.Second)
			out.HoldSecs = &secs
		}
	}
	out.FeedHolds = b.feedHolds()
	out.Margin, _ = events[domain.MarginEvent](b, domain.PhaseHeld, domain.EventMarginDone, domain.EventMarginFailed,
		domain.EventMarginUnknown)
	out.SizeChanges, _ = events[domain.SizeEvent](b, domain.PhaseHeld, domain.EventSizeChanged, domain.EventSizeFailed)
	out.Rebalances, _ = events[domain.RebalancedEvent](b, domain.PhaseHeld, domain.EventRebalanced)
	b.out.Held = out
}

// feedHolds pairs each hold of an automatic order with its release.
func (b *builder) feedHolds() []domain.TraceFeedHold {
	type account struct{ path, venue, credential string }
	since := map[account]time.Time{}
	var order []account
	holds := map[account]*domain.TraceFeedHold{}
	for _, e := range b.rec.Events {
		if e.Kind != domain.EventFeedHeld && e.Kind != domain.EventFeedReleased {
			continue
		}
		var f domain.FeedEvent
		if err := json.Unmarshal(e.Payload, &f); err != nil {
			b.gap(domain.PhaseHeld, "a %s event holds no payload that can be read", e.Kind)
			continue
		}
		k := account{f.Path, f.Venue, f.CredentialID}
		h := holds[k]
		if h == nil {
			h = &domain.TraceFeedHold{Path: f.Path, Venue: f.Venue}
			holds[k] = h
			order = append(order, k)
		}
		if e.Kind == domain.EventFeedHeld {
			// A restart records a hold again: the first time it began counts.
			if !h.StillHeld {
				h.Holds++
				h.StillHeld = true
				since[k] = e.At
			}
		} else if h.StillHeld {
			h.HeldSecs += int64(e.At.Sub(since[k]) / time.Second)
			h.StillHeld = false
		}
	}
	out := []domain.TraceFeedHold{}
	for _, k := range order {
		out = append(out, *holds[k])
	}
	return out
}

// reduced reports whether a leg was made smaller before the close, so that the
// average price of its closing fills is not the close's alone.
func (b *builder) reduced() bool {
	for _, e := range b.rec.Events {
		switch e.Kind {
		case domain.EventRebalanced:
			return true
		case domain.EventSizeChanged:
			var s domain.SizeEvent
			if json.Unmarshal(e.Payload, &s) != nil || s.Action == "reduce" {
				return true
			}
		}
	}
	return false
}

// filledExitSpread is the exit spread the closing fills gave, as
// domain.ExitSpreadPct measures it, or why it is not known.
func (b *builder) filledExitSpread() (decimal.NullDecimal, string) {
	none := decimal.NullDecimal{}
	if why := b.incomplete(); why != "" {
		return none, why
	}
	r := b.rec.PnL
	long, short := r.Long.ExitPrice, r.Short.ExitPrice
	switch {
	case b.reduced():
		return none, "a leg was reduced before the close, so its average exit price is not the close's alone"
	case !long.IsPositive() || !short.IsPositive():
		return none, "a leg has no closing fill"
	}
	mid := long.Add(short).Div(two)
	return decimal.NewNullDecimal(short.Sub(long).Div(mid).Mul(hundred)), ""
}

func (b *builder) exit() {
	out := domain.TraceExit{Failures: []string{}}
	p := b.rec.Position
	closed := p != nil && p.Status == domain.PositionStatusClosed
	if closed {
		out.CloseReason = p.CloseReason
	}

	requests, list := events[domain.CloseRequestedEvent](b, domain.PhaseExit, domain.EventCloseRequested)
	var snapshot *domain.ExitSnapshot
	if n := len(requests); n > 0 {
		actor, at := list[n-1].Actor, list[n-1].At
		out.RequestedBy, out.RequestedAt = &actor, &at
		snapshot = requests[n-1].Exit
		// An operator's snapshot is an event of its own, after the request.
		if snapshot == nil {
			snapshots, after := events[domain.ExitSnapshot](b, domain.PhaseExit, domain.EventExitSnapshot)
			for i := range snapshots {
				if !after[i].At.Before(at) {
					snapshot = &snapshots[i]
					break
				}
			}
		}
	}
	failures, _ := events[domain.ErrorEvent](b, domain.PhaseExit, domain.EventCloseNotSent, domain.EventCloseFailed)
	for _, f := range failures {
		out.Failures = append(out.Failures, cut(f.Error))
	}

	switch {
	case snapshot != nil:
		at := snapshot.TakenAt
		out.SnapshotSource, out.SnapshotAt = snapshot.Source, &at
		out.Trigger, out.SnapshotSpreadPct = snapshot.Trigger, snapshot.ExitSpreadPct
		if !snapshot.ExitSpreadPct.Valid {
			why := snapshot.Unavailable
			if why == "" {
				why = "the path that closed it held no quote"
			}
			b.gap(domain.PhaseExit, "the exit snapshot holds no exit spread: %s", why)
		}
	case closed && len(requests) == 0:
		b.gap(domain.PhaseExit, "no close request is on the timeline")
	case closed:
		b.gap(domain.PhaseExit, "no exit snapshot was recorded")
	}

	if closed {
		spread, why := b.filledExitSpread()
		out.FilledSpreadPct = spread
		switch {
		case !spread.Valid:
			b.gap(domain.PhaseExit, "the filled exit spread is not known: %s", why)
		case out.SnapshotSpreadPct.Valid:
			out.QualityPct = decimal.NewNullDecimal(spread.Decimal.Sub(out.SnapshotSpreadPct.Decimal))
		}
	}
	b.out.Exit = out
}

// matched is the quantity both legs opened with.
func matched(e *domain.ExpectedPnL) decimal.Decimal {
	return decimal.Min(e.Long.BaseQty, e.Short.BaseQty)
}

// expectedNet is what the offer promised for what was filled, or why it
// promised nothing that can be said.
func (b *builder) expectedNet() (decimal.Decimal, string) {
	e, why := b.comparison()
	if e == nil {
		return decimal.Zero, why
	}
	if b.rec.Deal.Strategy == domain.ArbitrageTypeSpread {
		target := b.rec.Position.TargetSpreadPct
		if target.IsZero() {
			return decimal.Zero, "no target spread was set, so there was no promise"
		}
		mid := e.Long.ExpectedPrice.Add(e.Short.ExpectedPrice).Div(two)
		capture := e.EntrySpreadPct.Sub(target).Div(hundred).Mul(matched(e)).Mul(mid)
		return capture.Sub(e.Fees), ""
	}
	if e.Funding == nil {
		return decimal.Zero, "the offer does not say when both legs settle, or at what rate"
	}
	entry := e.Short.ExpectedPrice.Sub(e.Long.ExpectedPrice).Mul(matched(e))
	return e.Funding.Sub(e.Fees).Add(entry), ""
}

func (b *builder) result() {
	out := domain.TraceResult{ClosedAt: b.closedAt(), Issues: []string{}}
	refused := Refused(b.rec.Deal)
	incomplete := b.incomplete()
	if r := b.rec.PnL; r != nil && !refused {
		out.Currency, out.Net = r.Currency, decimal.NewNullDecimal(r.Net)
		out.Complete = incomplete == ""
		out.Issues = append(out.Issues, r.Issues...)
	}

	none := func(reason, detail string) {
		out.NoEdge = &domain.DealNoEdge{Reason: reason, Detail: detail}
		b.gap(domain.PhaseResult, "no edge captured: %s", detail)
	}
	p := b.rec.Position
	switch state := b.rec.Deal.State; {
	case refused:
		none(domain.NoEdgeRefused, b.refusal())
	case state == domain.DealStateCancelled:
		none(domain.NoEdgeNeverOpened, "the deal was cancelled before anything was sent")
	case state == domain.DealStateExpired:
		none(domain.NoEdgeNeverOpened, "the deal expired before it entered")
	case state.Waiting():
		none(domain.NoEdgeNotClosed, "the deal has not entered: there is no result yet")
	case state == domain.DealStateFailed:
		detail := "the position failed while it was being opened"
		if p != nil && p.ErrorMessage != "" {
			detail += ": " + cut(p.ErrorMessage)
		}
		none(domain.NoEdgeNeverOpened, detail)
	case state != domain.DealStateClosed || p == nil:
		status := string(state)
		if p != nil {
			status = string(p.Status)
		}
		none(domain.NoEdgeNotClosed, "the position is "+status+": there is no result yet")
	case incomplete != "":
		none(domain.NoEdgePnLIncomplete, incomplete)
	case b.rec.Deal.OfferAtCreate.Schema != domain.OfferSchemaV1:
		none(domain.NoEdgeLegacyUntyped, "the offer is from before offers were typed")
	default:
		expected, why := b.expectedNet()
		if why != "" {
			none(domain.NoEdgeNoExpected, why)
			break
		}
		out.ExpectedNet = decimal.NewNullDecimal(expected)
		if !expected.IsPositive() {
			none(domain.NoEdgeExpectedNotPositive, "the expected net "+expected.String()+" is not above zero, so there was no edge to capture")
			break
		}
		out.EdgeCaptured = decimal.NewNullDecimal(out.Net.Decimal.Div(expected))
	}
	b.out.Result = out
}

// rules says what the deal's work orders did, and why each figure they do not
// give is not known. There is usually one. A deal given exit rules after its
// order had ended has two: the entry is told from the first that had one, the
// exit from the latest, and how it ended from the last.
func (b *builder) rules() {
	orders := b.rec.WorkOrders
	if len(orders) == 0 {
		return
	}
	first, last := orders[0], orders[len(orders)-1]
	var entry, exit *domain.WorkOrder
	chunks := 0
	for i := range orders {
		o := &orders[i]
		chunks += o.Chunks
		if entry == nil && (o.Entry != nil || o.Progress.EntryChunks > 0) {
			entry = o
		}
		if o.Exit != nil || o.Progress.ExitChunks > 0 {
			exit = o
		}
	}
	// The order the deal was entered by, or else the first of them.
	begun := entry
	if begun == nil {
		begun = &first
	}
	out := &domain.TraceRules{
		WorkOrderID: last.ID, Phase: last.Phase, State: last.State,
		EndReason: last.EndReason, EntryEndReason: begun.EntryEndReason, Chunks: chunks,
		FundingAPRAtArm: first.Baseline.FundingAPR, FundingAPRAtFirstFill: begun.Baseline.FundingAPRAtFill,
		FundingAPRAtEnd: last.Baseline.FundingAPRAtEnd,
	}
	b.out.Rules = out
	ended := last.State == domain.WorkEnded
	since := func(at *time.Time) *int64 {
		if at == nil {
			return nil
		}
		secs := max(int64(at.Sub(first.CreatedAt)/time.Second), 0)
		return &secs
	}
	out.WaitedSecs, out.LastedSecs = since(begun.Progress.FirstFillAt), since(last.EndedAt)
	if !ended {
		b.gap(domain.PhaseRules, "time taken: the order has not ended")
	}

	if r := b.rec.PnL; r != nil && !Refused(b.rec.Deal) {
		out.FundingReceived = decimal.NewNullDecimal(r.Funding)
	} else {
		b.gap(domain.PhaseRules, "funding received: no P&L is stored")
	}
	if !out.FundingAPRAtArm.Valid {
		b.gap(domain.PhaseRules, "funding when armed: it could not be read then")
	}
	if !out.FundingAPRAtFirstFill.Valid {
		why := "it could not be read then"
		if begun.Progress.FirstFillAt == nil {
			why = "no chunk of this order has entered"
		}
		b.gap(domain.PhaseRules, "funding at the first fill: %s", why)
	}
	if !out.FundingAPRAtEnd.Valid {
		why := "it was not read when the order ended"
		if !ended {
			why = "the order has not ended"
		}
		b.gap(domain.PhaseRules, "funding at the end: %s", why)
	}

	if entry != nil {
		var stated []domain.Rule
		if entry.Entry != nil {
			stated = entry.Entry.Rules
		}
		p := entry.Progress
		out.Entry = b.side("entry", stated, p.EntryRule, p.EntryChunks, p.EntryBaseQty,
			p.EntrySpread(), entry.Baseline.EntrySpread)
	}
	if exit != nil {
		var stated []domain.Rule
		if exit.Exit != nil {
			stated = exit.Exit.Rules
		}
		p := exit.Progress
		out.Exit = b.side("exit", stated, p.ExitRule, p.ExitChunks, p.ExitBaseQty,
			p.ExitSpread(), exit.Baseline.ExitSpread)
		out.Exit.Trigger = p.ExitTrigger
	}
}

// side is one side of a work order's rules.
func (b *builder) side(name string, rules []domain.Rule, rule, chunks int, baseQty decimal.Decimal,
	filled, atArm decimal.NullDecimal) *domain.TraceRuleSide {
	out := &domain.TraceRuleSide{
		Rules: make([]string, len(rules)), Rule: rule, Chunks: chunks, BaseQty: baseQty,
		SpreadPct: filled, SpreadAtArmPct: atArm,
	}
	for i, r := range rules {
		out.Rules[i] = r.String()
		if r.AllAtOnce {
			out.Rules[i] += " (all at once)"
		}
	}
	if !filled.Valid {
		b.gap(domain.PhaseRules, "%s spread: no chunk of the %s has filled", name, name)
	}
	if !atArm.Valid {
		b.gap(domain.PhaseRules, "%s spread when armed: the books were not read then", name)
	}
	return out
}

func (b *builder) funding() {
	if b.rec.Deal.Strategy == domain.ArbitrageTypeSpread || Refused(b.rec.Deal) {
		return
	}
	out := &domain.TraceFunding{Paid7dMissing: []domain.FundingMissing{}}
	b.out.Funding = out
	e, why := b.comparison()
	if r := b.rec.PnL; r != nil {
		out.Paid = decimal.NewNullDecimal(r.Funding)
		for _, entry := range r.Entries {
			if entry.Kind == domain.PnLKindFunding {
				out.Payments++
			}
		}
	}
	switch {
	case e == nil:
		if b.openedAt() != nil {
			b.gap(domain.PhaseFunding, "no expected funding: %s", why)
		}
		out.Paid7dNote = why
		return
	case e.Funding == nil:
		b.gap(domain.PhaseFunding, "no expected funding: the offer does not say when both legs settle, or at what rate")
	default:
		out.Expected, out.Settlements = decimal.NewNullDecimal(*e.Funding), e.FundingSettlements
	}
	b.baseline(out, e)
	if !out.Paid7dBaseline.Valid && out.Paid7dNote != "" && b.closedAt() != nil {
		b.gap(domain.PhaseFunding, "no paid-7d baseline: %s", out.Paid7dNote)
	}
}

// baseline holds what the pair had paid in the 7 days before the offer over the
// settlements the position was held over.
func (b *builder) baseline(out *domain.TraceFunding, e *domain.ExpectedPnL) {
	offer := typedOffer(b.rec.Deal).Funding
	if offer == nil {
		out.Paid7dNote = "the offer is not a funding one"
		return
	}
	from, to := b.openedAt(), b.closedAt()
	if from == nil || to == nil {
		out.Paid7dNote = "the position is not closed"
		return
	}
	h := offer.History
	switch {
	case h == nil:
		out.Paid7dNote = "the offer kept no funding history"
		return
	case !h.PaidPct7d.Valid:
		out.Paid7dMissing = append(out.Paid7dMissing, h.Window7d.Missing...)
		var parts []string
		for _, m := range h.Window7d.Missing {
			parts = append(parts, fmt.Sprintf("%s (%s): %s", m.ExchangeID, m.Side, m.Reason))
		}
		out.Paid7dNote = "the stored history did not cover 7 days: " + strings.Join(parts, ", ")
		return
	}
	// The position's own times, as the expected funding is counted over.
	start, end := *from, *to
	if p := b.rec.Position; p.OpenedAt != nil && p.ClosedAt != nil {
		start, end = *p.OpenedAt, *p.ClosedAt
	}
	long, longOK := pnl.ScheduledSettlements(offer.Long, start, end)
	short, shortOK := pnl.ScheduledSettlements(offer.Short, start, end)
	if !longOK || !shortOK {
		out.Paid7dNote = "the offer does not say when both legs settle"
		return
	}
	hours := decimal.NewFromInt(int64(long*offer.Long.IntervalHours + short*offer.Short.IntervalHours)).Div(two)
	notional := e.Long.FilledPrice.Mul(e.Long.BaseQty).Add(e.Short.FilledPrice.Mul(e.Short.BaseQty)).Div(two)
	out.Paid7dBaseline = decimal.NewNullDecimal(h.PaidPct7d.Decimal.Div(hundred).Mul(notional).Mul(hours).Div(hoursIn7d))
}

// Ended reports whether nothing more happens to a deal in this state.
func Ended(s domain.DealState) bool {
	switch s {
	case domain.DealStateClosed, domain.DealStateFailed, domain.DealStateCancelled, domain.DealStateExpired:
		return true
	}
	return false
}
