// Package pnl computes what a position earned from what is stored about it: the
// venue's fills and funding payments, beside the offer it was opened on (issue
// #69), which its deal holds: the typed one of issue #209, or the untyped one of
// before it, which a report says. It reads nothing itself, so the same stored
// data always gives the same answer.
//
// Per leg, price P&L is realized against the average price of what the leg holds
// when it is reduced, as the venues do for a one-way position. Per position,
// net = price P&L + funding - fees. A leg is in the coin its venue settles it in
// (SettleCurrency). Where a position's two legs settle in different coins, its
// totals add them one for one and are labelled with both (Currency; issue #339).
// Nothing is guessed: a missing fill or a fee with no recorded price makes the
// report incomplete and is named in its issues.
//
// A summary (issue #208) adds up entries by day, venue, strategy and close
// reason, and sets each offer's quotes and spread beside the fills and measures
// how long positions were held. Those last statistics count a position only when
// its P&L is complete and what they compare is stored, and name the others with
// the reason; see summary.go.
//
// What it cannot see:
//   - a venue holds one net position per symbol, so two Gembo positions on the
//     same venue and symbol share its funding payments;
//   - inverse contracts, which Gembo does not trade, get no price P&L;
//   - charges that are no trade, such as a liquidation fee, are in the venue's
//     ledger only (issue #70).
package pnl

import (
	"cmp"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// dayLayout is a UTC day, as the summary is keyed and filtered.
const dayLayout = "2006-01-02"

var (
	// tolerance absorbs the rounding of quantities converted between contracts
	// and base units. It is far below any venue's amount step.
	tolerance = decimal.New(1, -9)

	hundred = decimal.NewFromInt(100)
	two     = decimal.NewFromInt(2)
)

// Input is everything stored about one position.
type Input struct {
	Position *domain.Position
	// Offer is the one its deal holds, nil for a position with no deal.
	Offer   *domain.Offer
	Orders  []domain.ExchangeOrder
	Fills   []domain.Fill
	Funding []domain.FundingPayment
	Now     time.Time
}

// SettleCurrency is the currency a leg of symbol on a venue settles in: the
// venue's, where it has one of its own (domain.VenueSettleAsset), else the one
// the symbol names: "BTC/USDT:USDT" settles in USDT.
func SettleCurrency(exchangeID, symbol string) string {
	if asset, ok := domain.VenueSettleAsset(exchangeID); ok {
		return asset
	}
	return symbolSettle(symbol)
}

// Currency labels the totals of a position of symbol on these two venues: the
// coin both legs settle in, or both, as "USDC+USDT", where they differ. A total
// so labelled counts 1 of one coin as 1 of the other: no rate is applied.
func Currency(symbol, longExchangeID, shortExchangeID string) string {
	a, b := SettleCurrency(longExchangeID, symbol), SettleCurrency(shortExchangeID, symbol)
	switch {
	case a == b:
		return a
	case a > b:
		a, b = b, a
	}
	return a + "+" + b
}

func symbolSettle(symbol string) string {
	if _, settle, ok := strings.Cut(symbol, ":"); ok {
		settle, _, _ = strings.Cut(settle, "-") // dated futures
		return settle
	}
	_, quote, _ := strings.Cut(symbol, "/")
	return quote
}

func isInverse(symbol string) bool {
	baseAsset, _, _ := strings.Cut(symbol, "/")
	return strings.Contains(symbol, ":") && symbolSettle(symbol) == baseAsset
}

// Settled reports whether nothing is being sent for a position in this status,
// so that what its legs hold can be compared with its fills.
func Settled(s domain.PositionStatus) bool {
	switch s {
	case domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen,
		domain.PositionStatusClosed, domain.PositionStatusFailed:
		return true
	}
	return false
}

// held is what a leg still holds at its venue, in contracts. A closed or failed
// position keeps the quantities it once had.
func held(p *domain.Position, leg string) decimal.Decimal {
	if p.Status == domain.PositionStatusClosed || p.Status == domain.PositionStatusFailed {
		return decimal.Zero
	}
	if leg == "long" {
		return p.LongFilledQty
	}
	return p.ShortFilledQty
}

// Sent reports whether a venue accepted any of these orders, so that there is a
// P&L to compute.
func Sent(orders []domain.ExchangeOrder) bool {
	for _, o := range orders {
		if o.ExchangeOrderID != "" && o.Status != "dry_run" {
			return true
		}
	}
	return false
}

// Missing is how many contracts of an order have no stored fill. An order whose
// result is unknown counts as all it asked for.
func Missing(o domain.ExchangeOrder, fills []domain.Fill) decimal.Decimal {
	if o.ExchangeOrderID == "" {
		return decimal.Zero // nothing the venue accepted
	}
	var want decimal.Decimal
	switch o.Status {
	case "dry_run":
		return decimal.Zero
	case "canceled", "cancelled", "expired", "rejected", "failed":
		want = o.FilledQty
	case "closed":
		if want = o.FilledQty; !want.IsPositive() {
			want = o.RequestedQty
		}
	default:
		want = o.RequestedQty
	}
	for _, f := range fills {
		if f.OrderID == o.ID {
			want = want.Sub(f.Qty)
		}
	}
	if want.LessThanOrEqual(tolerance) {
		return decimal.Zero
	}
	return want
}

// Unaccounted is how many contracts left a leg's venue with no stored fill: what
// the fills opened, less what they closed and what the leg still holds. A
// negative value means the leg holds more than the fills opened.
func Unaccounted(p *domain.Position, fills []domain.Fill, leg string) decimal.Decimal {
	left := held(p, leg).Neg()
	for _, f := range fills {
		if f.Leg != leg {
			continue
		}
		if f.Action == "open" {
			left = left.Add(f.Qty)
		} else {
			left = left.Sub(f.Qty)
		}
	}
	if left.Abs().LessThanOrEqual(tolerance) {
		return decimal.Zero
	}
	return left
}

// legState walks one leg's fills in time order.
type legState struct {
	out       domain.LegPnL
	direction decimal.Decimal // 1 for the long leg, -1 for the short one

	held, basis            decimal.Decimal // base quantity held and what it cost
	openedCost, closedCost decimal.Decimal
	overClosed             decimal.Decimal
	noFee                  int
}

func newLeg(name, exchangeID, symbol string) *legState {
	direction := decimal.NewFromInt(1)
	if name == "short" {
		direction = direction.Neg()
	}
	out := domain.LegPnL{Leg: name, ExchangeID: exchangeID, Currency: SettleCurrency(exchangeID, symbol)}
	return &legState{out: out, direction: direction}
}

func (l *legState) add(r *domain.PositionPnL, f domain.Fill, contractSize decimal.Decimal, inverse bool) {
	if f.ContractSize.IsPositive() {
		contractSize = f.ContractSize
	}
	if !contractSize.IsPositive() {
		contractSize = decimal.NewFromInt(1)
	}
	qty := f.Qty.Mul(contractSize)
	value := f.Price.Mul(qty)

	if f.Action == "open" {
		l.held = l.held.Add(qty)
		l.basis = l.basis.Add(value)
		l.out.OpenedBaseQty = l.out.OpenedBaseQty.Add(qty)
		l.openedCost = l.openedCost.Add(value)
	} else {
		matched := decimal.Min(qty, l.held)
		if matched.IsPositive() {
			cost := l.basis // all of it, so that a full close is exact
			if !matched.Equal(l.held) {
				cost = l.basis.Mul(matched).Div(l.held)
			}
			l.held = l.held.Sub(matched)
			l.basis = l.basis.Sub(cost)
			if !inverse {
				gain := f.Price.Mul(matched).Sub(cost).Mul(l.direction)
				l.out.PricePnL = l.out.PricePnL.Add(gain)
				l.entry(r, f.FilledAt, domain.PnLKindPrice, gain)
			}
		}
		l.overClosed = l.overClosed.Add(qty.Sub(matched))
		l.out.ClosedBaseQty = l.out.ClosedBaseQty.Add(qty)
		l.closedCost = l.closedCost.Add(value)
	}

	fee := f.FeeCost
	switch {
	case fee.IsZero():
		if f.FeeCurrency == "" {
			l.noFee++
		}
		return
	case f.FeeCurrency == l.out.Currency:
	case f.FeePrice.IsPositive():
		fee = fee.Mul(f.FeePrice)
	default:
		currency := f.FeeCurrency
		if currency == "" {
			currency = "unknown"
		}
		if l.out.UnconvertedFees == nil {
			l.out.UnconvertedFees = map[string]decimal.Decimal{}
		}
		l.out.UnconvertedFees[currency] = l.out.UnconvertedFees[currency].Add(fee)
		return
	}
	l.out.Fees = l.out.Fees.Add(fee)
	l.entry(r, f.FilledAt, domain.PnLKindFee, fee.Neg())
}

func (l *legState) entry(r *domain.PositionPnL, at time.Time, kind domain.PnLKind, amount decimal.Decimal) {
	r.Entries = append(r.Entries, domain.PnLEntry{
		At: at.UTC(), ExchangeID: l.out.ExchangeID, Leg: l.out.Leg, Kind: kind, Amount: amount,
	})
}

func (l *legState) finish() domain.LegPnL {
	if l.out.OpenedBaseQty.IsPositive() {
		l.out.EntryPrice = l.openedCost.Div(l.out.OpenedBaseQty)
	}
	if l.out.ClosedBaseQty.IsPositive() {
		l.out.ExitPrice = l.closedCost.Div(l.out.ClosedBaseQty)
	}
	l.out.Net = l.out.PricePnL.Add(l.out.Funding).Sub(l.out.Fees)
	return l.out
}

func (l *legState) issues() []string {
	var out []string
	name := l.out.Leg + " leg: "
	if l.overClosed.GreaterThan(tolerance) {
		out = append(out, fmt.Sprintf("%sthe fills close %s more than they opened", name, l.overClosed))
	}
	currencies := make([]string, 0, len(l.out.UnconvertedFees))
	for c := range l.out.UnconvertedFees {
		currencies = append(currencies, c)
	}
	sort.Strings(currencies)
	for _, c := range currencies {
		out = append(out, fmt.Sprintf("%sfees of %s %s have no recorded price and are not in net", name, l.out.UnconvertedFees[c], c))
	}
	if l.noFee > 0 {
		out = append(out, fmt.Sprintf("%s%d fills state no fee", name, l.noFee))
	}
	return out
}

// sorted orders fills as they happened; at the same instant an open comes first.
func sorted(fills []domain.Fill) []domain.Fill {
	out := append([]domain.Fill(nil), fills...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case !a.FilledAt.Equal(b.FilledAt):
			return a.FilledAt.Before(b.FilledAt)
		case a.Action != b.Action:
			return a.Action == "open"
		}
		return a.TradeID < b.TradeID
	})
	return out
}

// Compute returns the position's realized P&L.
func Compute(in Input) domain.PositionPnL {
	p := in.Position
	r := domain.PositionPnL{
		PositionID: p.ID,
		Symbol:     p.Symbol,
		Strategy:   p.ArbitrageType,
		Status:     p.Status,
		Currency:   Currency(p.Symbol, p.LongExchangeID, p.ShortExchangeID),
		Entries:    []domain.PnLEntry{},
		ComputedAt: in.Now.UTC(),
	}
	if r.Strategy == "" {
		r.Strategy = domain.ArbitrageTypeFunding
	}
	inverse := isInverse(p.Symbol)
	fills := sorted(in.Fills)

	legs := map[string]*legState{
		"long":  newLeg("long", p.LongExchangeID, p.Symbol),
		"short": newLeg("short", p.ShortExchangeID, p.Symbol),
	}
	contractSize := map[string]decimal.Decimal{"long": p.LongContractSize, "short": p.ShortContractSize}
	for _, f := range fills {
		if l := legs[f.Leg]; l != nil {
			l.add(&r, f, contractSize[f.Leg], inverse)
		}
	}
	for _, fp := range in.Funding {
		if l := legs[fp.Leg]; l != nil {
			l.out.Funding = l.out.Funding.Add(fp.Payment)
			l.entry(&r, fp.FundedAt, domain.PnLKindFunding, fp.Payment)
		}
	}

	if !Settled(p.Status) {
		r.Issues = append(r.Issues, fmt.Sprintf("the position is %s", p.Status))
	}
	if inverse {
		r.Issues = append(r.Issues, "inverse contract: price P&L is not computed")
	}
	for _, o := range in.Orders {
		if missing := Missing(o, in.Fills); missing.IsPositive() {
			r.Issues = append(r.Issues, fmt.Sprintf("%s %s order %s on %s: no fill is recorded for %s contracts",
				o.Leg, o.Action, o.ExchangeOrderID, o.ExchangeID, missing))
		}
	}
	for _, name := range []string{"long", "short"} {
		r.Issues = append(r.Issues, legs[name].issues()...)
		if !Settled(p.Status) {
			continue
		}
		switch left := Unaccounted(p, in.Fills, name); {
		case left.IsPositive():
			r.Issues = append(r.Issues, fmt.Sprintf("%s leg: %s contracts left the venue with no recorded fill", name, left))
		case left.IsNegative():
			r.Issues = append(r.Issues, fmt.Sprintf("%s leg: %s contracts are held that no recorded fill opened", name, left.Neg()))
		}
	}
	r.Complete = len(r.Issues) == 0

	r.Long, r.Short = legs["long"].finish(), legs["short"].finish()
	r.PricePnL = r.Long.PricePnL.Add(r.Short.PricePnL)
	r.Funding = r.Long.Funding.Add(r.Short.Funding)
	r.Fees = r.Long.Fees.Add(r.Short.Fees)
	r.Net = r.PricePnL.Add(r.Funding).Sub(r.Fees)
	sort.SliceStable(r.Entries, func(i, j int) bool { return r.Entries[i].At.Before(r.Entries[j].At) })

	r.Expected, r.ExpectedNote = expected(in, fills, legs)
	r.Predicted = prediction(in.Orders, fills)
	return r
}

// Summarize adds up the entries of these reports by UTC day, venue, strategy and
// close reason, and sets what each offer showed at entry beside what was filled,
// and how long positions were held (issue #208). The close reason and the times
// come from the positions; a report whose position is not among them has none.
// from and to are days (2006-01-02), both inclusive; empty means unbounded.
func Summarize(reports []domain.PositionPnL, positions []domain.Position, from, to string) domain.PnLSummary {
	byID := make(map[string]*domain.Position, len(positions))
	for i := range positions {
		byID[positions[i].ID] = &positions[i]
	}
	total, byDay := totals{}, totals{}
	byVenue, byStrategy, byCloseReason := totals{}, totals{}, totals{}
	out := domain.PnLSummary{From: from, To: to}
	for _, r := range reports {
		closeReason := ""
		if p := byID[r.PositionID]; p != nil {
			closeReason = string(p.CloseReason)
		}
		counted := false
		// By venue, an entry is in its leg's coin; elsewhere it is part of its
		// position's total.
		coins := map[string]string{"long": r.Long.Currency, "short": r.Short.Currency}
		for _, e := range r.Entries {
			day := utcDay(e.At)
			if !inDays(day, from, to) {
				continue
			}
			counted = true
			total.add("", r.Currency, e)
			byDay.add(day, r.Currency, e)
			byVenue.add(e.ExchangeID, cmp.Or(coins[e.Leg], r.Currency), e)
			byStrategy.add(string(r.Strategy), r.Currency, e)
			byCloseReason.add(closeReason, r.Currency, e)
		}
		// With no entry there is nothing to date it by, so it is always named.
		if !r.Complete && (counted || len(r.Entries) == 0) {
			out.Incomplete = append(out.Incomplete, r.PositionID)
		}
	}
	sort.Strings(out.Incomplete)
	out.Total, out.ByDay = total.list(), byDay.list()
	out.ByVenue, out.ByStrategy, out.ByCloseReason = byVenue.list(), byStrategy.list(), byCloseReason.list()
	out.EntrySlippage, out.EntrySpread, out.EntryLeftOut = entryFigures(reports, byID, from, to)
	out.HoldTime, out.HoldByCloseReason, out.HoldLeftOut = holdFigures(reports, byID, from, to)
	return out
}

// totals sums entries by key and currency.
type totals map[[2]string]*domain.PnLTotal

func (t totals) add(key, currency string, e domain.PnLEntry) {
	k := [2]string{key, currency}
	sum := t[k]
	if sum == nil {
		sum = &domain.PnLTotal{Key: key, Currency: currency}
		t[k] = sum
	}
	switch e.Kind {
	case domain.PnLKindPrice:
		sum.PricePnL = sum.PricePnL.Add(e.Amount)
	case domain.PnLKindFunding:
		sum.Funding = sum.Funding.Add(e.Amount)
	case domain.PnLKindFee:
		sum.Fees = sum.Fees.Sub(e.Amount)
	}
	sum.Net = sum.Net.Add(e.Amount)
}

func (t totals) list() []domain.PnLTotal {
	out := make([]domain.PnLTotal, 0, len(t))
	for _, sum := range t {
		out = append(out, *sum)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Currency < out[j].Currency
	})
	return out
}
