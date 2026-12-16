package pnl

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// quote is what a snapshot showed for one leg: the price it would be filled at
// and the venue's taker fee in percent.
type quote struct{ price, takerPct decimal.Decimal }

// untypedNote is the note of a comparison with a snapshot from before offers
// were typed (issue #209).
const untypedNote = "compared with an untyped snapshot, from before offers were typed"

// snapshotOpportunity reads the opportunity stored at open. A snapshot is the
// typed offer of issue #209 (domain.OfferRecord), or the opportunity itself, as
// positions made before it hold it, which untyped reports. note says why there
// is none to read.
func snapshotOpportunity(snapshot json.RawMessage) (a domain.Arbitrage, untyped bool, note string) {
	var o domain.Offer
	if len(snapshot) == 0 || json.Unmarshal(snapshot, &o) != nil {
		return a, false, noSnapshotNote(snapshot)
	}
	switch o.Schema {
	case domain.OfferSchemaV1:
		if o.Arbitrage != nil {
			a = *o.Arbitrage
		}
	case domain.OfferSchemaLegacy:
		blob := snapshot
		if len(o.Legacy) > 0 {
			blob = o.Legacy
		}
		untyped = true
		if json.Unmarshal(blob, &a) != nil {
			return domain.Arbitrage{}, false, noSnapshotNote(snapshot)
		}
	default:
		return a, false, fmt.Sprintf("the snapshot is of offer schema %d, which this version does not read", o.Schema)
	}
	if a.Funding == nil && a.Spread == nil {
		return a, false, noSnapshotNote(snapshot)
	}
	return a, untyped, ""
}

// snapshotQuotes reads the opportunity stored at open, as long as it is of the
// position's own direction. note says why there is nothing to compare with;
// untyped is that of snapshotOpportunity.
func snapshotQuotes(p *domain.Position) (long, short quote, spreadPct decimal.Decimal, funding *domain.FundingArbitrage, untyped bool, note string) {
	a, untyped, note := snapshotOpportunity(p.Snapshot)
	if note != "" {
		return long, short, spreadPct, nil, false, note
	}
	const reversed = "the snapshot is of the opposite direction"
	if f := a.Funding; f != nil {
		if f.Long.ExchangeID != p.LongExchangeID || f.Short.ExchangeID != p.ShortExchangeID {
			return long, short, spreadPct, nil, false, reversed
		}
		long = quote{price: f.Long.Ask, takerPct: f.Long.TakerFeePct}
		short = quote{price: f.Short.Bid, takerPct: f.Short.TakerFeePct}
		spreadPct, funding = f.OpenSpread, f
	} else {
		s := a.Spread
		if s.BuyExchangeID != p.LongExchangeID || s.SellExchangeID != p.ShortExchangeID {
			return long, short, spreadPct, nil, false, reversed
		}
		long = quote{price: s.BuyAsk, takerPct: s.Fees.BuyTakerFeePct}
		short = quote{price: s.SellBid, takerPct: s.Fees.SellTakerFeePct}
		spreadPct = s.SpreadPct
	}
	if !long.price.IsPositive() || !short.price.IsPositive() {
		return long, short, spreadPct, nil, false, "the snapshot holds no quote"
	}
	return long, short, spreadPct, funding, untyped, ""
}

// noSnapshotNote says why a snapshot holds no opportunity, as far as it knows.
func noSnapshotNote(snapshot json.RawMessage) string {
	switch domain.OfferAbsenceOf(snapshot) {
	case domain.OfferGone:
		return "no opportunity was listed for the pair when the position was created"
	case domain.OfferLookupFailed:
		return "the opportunity could not be read when the position was created"
	}
	return "no opportunity snapshot was taken at open"
}

// opening is what the orders that opened the position filled, before any later
// size increase.
type opening struct{ qty, value decimal.Decimal }

func (o opening) price() decimal.Decimal {
	if !o.qty.IsPositive() {
		return decimal.Zero
	}
	return o.value.Div(o.qty)
}

func openings(in Input, fills []domain.Fill) map[string]opening {
	sentAt := make(map[string]time.Time, len(in.Orders))
	for _, o := range in.Orders {
		sentAt[o.ID] = o.CreatedAt
	}
	size := map[string]decimal.Decimal{"long": in.Position.LongContractSize, "short": in.Position.ShortContractSize}
	out := map[string]opening{}
	for _, f := range fills {
		openedAt := in.Position.OpenedAt
		if f.Action != "open" || (openedAt != nil && !sentAt[f.OrderID].Before(*openedAt)) {
			continue
		}
		contractSize := f.ContractSize
		if !contractSize.IsPositive() {
			contractSize = size[f.Leg]
		}
		if !contractSize.IsPositive() {
			contractSize = decimal.NewFromInt(1)
		}
		o := out[f.Leg]
		qty := f.Qty.Mul(contractSize)
		o.qty = o.qty.Add(qty)
		o.value = o.value.Add(f.Price.Mul(qty))
		out[f.Leg] = o
	}
	return out
}

// expected sets the snapshot beside what was filled.
func expected(in Input, fills []domain.Fill, legs map[string]*legState) (*domain.ExpectedPnL, string) {
	p := in.Position
	long, short, spreadPct, funding, untyped, note := snapshotQuotes(p)
	if note != "" {
		return nil, note
	}
	opened := openings(in, fills)
	longFill, shortFill := opened["long"].price(), opened["short"].price()
	if !longFill.IsPositive() || !shortFill.IsPositive() {
		return nil, "both legs have no opening fill to compare"
	}

	slippage := func(expected, filled, qty, direction decimal.Decimal) domain.LegSlippage {
		worse := filled.Sub(expected).Mul(direction)
		return domain.LegSlippage{
			ExpectedPrice: expected,
			FilledPrice:   filled,
			BaseQty:       qty,
			SlippagePct:   worse.Div(expected).Mul(hundred),
			SlippageCost:  worse.Mul(qty),
		}
	}
	out := &domain.ExpectedPnL{
		EntrySpreadPct:       spreadPct,
		FilledEntrySpreadPct: shortFill.Sub(longFill).Div(shortFill.Add(longFill).Div(two)).Mul(hundred),
		Long:                 slippage(long.price, longFill, opened["long"].qty, legs["long"].direction),
		Short:                slippage(short.price, shortFill, opened["short"].qty, legs["short"].direction),
	}
	traded := func(name string) decimal.Decimal { return legs[name].openedCost.Add(legs[name].closedCost) }
	out.Fees = traded("long").Mul(long.takerPct).Add(traded("short").Mul(short.takerPct)).Div(hundred)

	if funding != nil && p.OpenedAt != nil {
		end := in.Now
		if p.ClosedAt != nil {
			end = *p.ClosedAt
		}
		longPaid, longN, longOK := scheduled(funding.Long, *p.OpenedAt, end, opened["long"].value)
		shortPaid, shortN, shortOK := scheduled(funding.Short, *p.OpenedAt, end, opened["short"].value)
		if longOK && shortOK {
			// A positive rate is paid by the long side to the short side.
			sum := shortPaid.Sub(longPaid)
			out.Funding = &sum
			out.FundingSettlements = longN + shortN
		}
		out.FundingRecorded = len(in.Funding)
	}
	if untyped {
		return out, untypedNote
	}
	return out, ""
}

// ScheduledSettlements is how many settlements a leg has after start and up to
// end, on the schedule its snapshot gives. It reports false when the snapshot
// does not say when the leg settles.
func ScheduledSettlements(leg domain.ArbitrageLeg, start, end time.Time) (int, bool) {
	if leg.IntervalHours <= 0 || leg.NextFundingAt.IsZero() {
		return 0, false
	}
	every := time.Duration(leg.IntervalHours) * time.Hour
	n := 0
	for at := leg.NextFundingAt; !at.After(end); at = at.Add(every) {
		if at.After(start) {
			n++
		}
	}
	return n, true
}

// scheduled is what a leg's snapshot rate comes to over the settlements after
// start and up to end, on the notional it opened with. It reports false when the
// snapshot does not say when the leg settles.
func scheduled(leg domain.ArbitrageLeg, start, end time.Time, notional decimal.Decimal) (decimal.Decimal, int, bool) {
	n, ok := ScheduledSettlements(leg, start, end)
	if !ok {
		return decimal.Zero, 0, false
	}
	return leg.FundingRate.Mul(notional).Mul(decimal.NewFromInt(int64(n))), n, true
}

// prediction sets what the books said right before the open orders beside what
// those orders filled (issue #177), each weighted by what the order filled. An
// order without a prediction, which is every order of a position with no max
// impact, or without a stored fill is left out. Nil when that leaves none.
func prediction(orders []domain.ExchangeOrder, fills []domain.Fill) *domain.FillPrediction {
	type sum struct{ qty, quoted, predicted, filled decimal.Decimal }
	sums := map[string]*sum{}
	for _, o := range orders {
		if o.ID == "" || o.Action != "open" || !o.QuotedPrice.Valid || !o.PredictedPrice.Valid {
			continue
		}
		var qty, value decimal.Decimal
		for _, f := range fills {
			if f.OrderID != o.ID {
				continue
			}
			contractSize := f.ContractSize
			if !contractSize.IsPositive() {
				contractSize = o.ContractSize
			}
			if !contractSize.IsPositive() {
				contractSize = decimal.NewFromInt(1)
			}
			q := f.Qty.Mul(contractSize)
			qty = qty.Add(q)
			value = value.Add(f.Price.Mul(q))
		}
		if !qty.IsPositive() {
			continue
		}
		s := sums[o.Leg]
		if s == nil {
			s = &sum{}
			sums[o.Leg] = s
		}
		s.qty = s.qty.Add(qty)
		s.quoted = s.quoted.Add(o.QuotedPrice.Decimal.Mul(qty))
		s.predicted = s.predicted.Add(o.PredictedPrice.Decimal.Mul(qty))
		s.filled = s.filled.Add(value)
	}
	leg := func(name string) *domain.LegPrediction {
		s := sums[name]
		if s == nil {
			return nil
		}
		return &domain.LegPrediction{
			BaseQty:        s.qty,
			QuotedPrice:    s.quoted.Div(s.qty),
			PredictedPrice: s.predicted.Div(s.qty),
			FilledPrice:    s.filled.Div(s.qty),
		}
	}
	out := &domain.FillPrediction{Long: leg("long"), Short: leg("short")}
	if out.Long == nil && out.Short == nil {
		return nil
	}
	return out
}
