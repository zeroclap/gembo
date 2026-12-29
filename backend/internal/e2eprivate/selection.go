package e2eprivate

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2epublic"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/pkg/depth"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
)

// Rules are the thresholds of the automatic market selection, from the owner's
// decision of 2026-12-05 (issue #73, comment). They may be adjusted if too few
// or unsuitable markets pass; nothing here is a spend or loss limit, which the
// order guard's caps are.
type Rules struct {
	// MinListedDays is how long a contract has been listed on each venue.
	MinListedDays int
	// MinVolumeUSD is the 24 h volume on each venue, at the last price.
	MinVolumeUSD decimal.Decimal
	// MaxSpreadPct is the bid-ask spread on each venue, in percent of the mid.
	MaxSpreadPct decimal.Decimal
	// MaxPriceGapPct is how far the two venues' prices may be apart, in percent.
	MaxPriceGapPct decimal.Decimal
	// MinDepthMultiple times the order's value must rest within DepthBandPct of
	// the best price, on both sides of the book, on each venue.
	MinDepthMultiple decimal.Decimal
	DepthBandPct     decimal.Decimal
	// An order is worth at least MinOrderUSD, so that fees and P&L are large
	// enough to check, and at most MaxOrderUSD, the order guard's cap on the ci
	// profile. MoneyHeadroom is the margin over a venue's minimum order value.
	MinOrderUSD   decimal.Decimal
	MaxOrderUSD   decimal.Decimal
	MoneyHeadroom decimal.Decimal
	// FundingClear is how long after the run reaches a market no funding may
	// settle, except for the funding suite.
	FundingClear time.Duration
	// Deny lists symbols that are never selected.
	Deny []string
}

// DefaultRules are the owner's values. The order cap is the ci profile's
// max_order_notional_usd; the e2e checks that the stack enforces the same.
func DefaultRules() Rules {
	return Rules{
		MinListedDays:    30,
		MinVolumeUSD:     decimal.NewFromInt(1_000_000),
		MaxSpreadPct:     decimal.RequireFromString("0.05"),
		MaxPriceGapPct:   decimal.NewFromInt(1),
		MinDepthMultiple: decimal.NewFromInt(100),
		DepthBandPct:     decimal.RequireFromString("0.1"),
		MinOrderUSD:      decimal.RequireFromString("5.5"),
		MaxOrderUSD:      decimal.NewFromInt(12),
		MoneyHeadroom:    decimal.RequireFromString("1.1"),
		FundingClear:     10 * time.Minute,
	}
}

// VenueView is what is known of one contract on one venue at the time of the
// selection.
type VenueView struct {
	Market  domain.Market
	Ticker  e2epublic.TickerView
	Funding *e2epublic.FundingView // nil when the venue has none for it
	// Book is nil until it has been read. The depth rule is applied only to a
	// candidate that passed the others, so that the venues are asked for as few
	// books as possible.
	Book *base.OrderBook
}

// Snapshot is the data a selection is made from, by venue and symbol.
type Snapshot struct {
	Now    time.Time
	Venues map[string]map[string]*VenueView
}

// View returns the venue's contract, or nil.
func (s Snapshot) View(venue, symbol string) *VenueView { return s.Venues[venue][symbol] }

// Candidate is a market that passed the rules on both venues, with the size to
// trade and what the trade is expected to cost.
type Candidate struct {
	Symbol string
	// A and B are the two venues, in the order they were asked for.
	A, B *VenueView
	// BaseQty is the same quantity of the base asset on both legs, and
	// Contracts what that is on each venue.
	BaseQty   decimal.Decimal
	Contracts map[string]decimal.Decimal
	// Notional is the value of the order on each venue, at its last price.
	Notional map[string]decimal.Decimal
	// EstCost is the cost of opening and closing, in USDT: order value times
	// two taker fees and the spread, summed over both legs.
	EstCost decimal.Decimal
}

// Venues returns the two venue IDs.
func (c Candidate) Venues() [2]string { return [2]string{c.A.Market.ExchangeID, c.B.Market.ExchangeID} }

// Direction returns the venue to buy on and the one to sell on, for a strategy.
// A spread position buys where the price is lower; a funding position buys
// where the funding rate is lower, because the long pays it.
func (c Candidate) Direction(strategy domain.ArbitrageType) (long, short *VenueView) {
	a, b := c.A, c.B
	switch strategy {
	case domain.ArbitrageTypeFunding:
		if a.Funding != nil && b.Funding != nil && a.Funding.Rate.GreaterThan(b.Funding.Rate) {
			return b, a
		}
		return a, b
	default:
		if mid(a.Ticker.Ticker).GreaterThan(mid(b.Ticker.Ticker)) {
			return b, a
		}
		return a, b
	}
}

// Why a market was left out, for the summary of a selection that found nothing.
const (
	WhyNotOnBoth    = "not listed on both venues"
	WhyDenied       = "on the deny list"
	WhyNotPairable  = "not a pairable instrument"
	WhyNotCrypto    = "not a crypto contract"
	WhyListedAge    = "listed less than the minimum age, or the age is not known"
	WhyQuote        = "no fresh usable quote"
	WhyVolume       = "24 h volume below the minimum"
	WhySpread       = "bid-ask spread above the maximum"
	WhyPriceGap     = "the venues' prices are too far apart"
	WhyFundingTime  = "funding time unknown, or a settlement too close"
	WhyFundingMatch = "the two venues do not settle funding together within the window"
	WhySize         = "no order size fits the venues' minimums and the order cap"
	WhyDepth        = "too little resting near the best price"
	WhyNoBook       = "no usable order book"
)

// Window says what funding timing a selection wants.
type Window struct {
	// Quiet wants no settlement within Rules.FundingClear on either venue.
	Quiet bool
	// Funding wants both venues to settle between Min and Max from now, within
	// Together of each other. Quiet and Funding are exclusive.
	Funding        bool
	Min, Max       time.Duration
	Together       time.Duration
	SettlementOnly bool
}

// QuietWindow is for every suite but the funding one.
func QuietWindow() Window { return Window{Quiet: true} }

// Selection is the outcome of one pass: what passed, ranked cheapest first, and
// how many markets each rule left out.
type Selection struct {
	Candidates []Candidate
	Why        map[string]int
}

// Select applies every rule that needs no order book to the markets listed on
// both venues, and sizes each survivor. The depth rule is applied by
// ApplyDepth, once the books have been read.
func Select(rules Rules, snap Snapshot, a, b string, want Window, onlySymbol string) Selection {
	sel := Selection{Why: map[string]int{}}
	reject := func(why string) { sel.Why[why]++ }

	identity := arbitrage.DefaultIdentityRules()
	var symbols []string
	for symbol := range snap.Venues[a] {
		if onlySymbol != "" && symbol != onlySymbol {
			continue
		}
		symbols = append(symbols, symbol)
	}
	sort.Strings(symbols)

	for _, symbol := range symbols {
		va, vb := snap.View(a, symbol), snap.View(b, symbol)
		if va == nil || vb == nil {
			reject(WhyNotOnBoth)
			continue
		}
		if slices.Contains(rules.Deny, symbol) {
			reject(WhyDenied)
			continue
		}
		if reason, _ := identity.Verify(va.Market, vb.Market); reason != arbitrage.PairVerified {
			reject(WhyNotPairable)
			continue
		}
		if va.Market.AssetClass != domain.AssetClassCrypto || vb.Market.AssetClass != domain.AssetClassCrypto {
			reject(WhyNotCrypto)
			continue
		}
		if why := venueWhy(rules, snap.Now, va, vb); why != "" {
			reject(why)
			continue
		}
		if why := priceGapWhy(rules, va, vb); why != "" {
			reject(why)
			continue
		}
		if why := fundingWhy(rules, snap.Now, want, va, vb); why != "" {
			reject(why)
			continue
		}
		c, ok := size(rules, symbol, va, vb)
		if !ok {
			reject(WhySize)
			continue
		}
		sel.Candidates = append(sel.Candidates, c)
	}
	sortByCost(sel.Candidates)
	return sel
}

// SelectOne applies the rules to one venue's markets, for checks that trade a
// single venue (issue #73, "Single-venue tests apply the same rules to one
// venue"). It leaves out what needs a second venue, and, like Select, the depth
// rule; the funding time is the caller's to check. What passes is ranked
// cheapest first, with the venue as both A and B.
func SelectOne(rules Rules, snap Snapshot, venue string) []Candidate {
	var out []Candidate
	for symbol, v := range snap.Venues[venue] {
		m := v.Market
		if slices.Contains(rules.Deny, symbol) ||
			m.MarketType != domain.MarketTypePerpetual || m.SettleAsset != SettleCoin(venue) ||
			m.TradingStatus != domain.TradingStatusTrading || m.AssetClass != domain.AssetClassCrypto ||
			venueWhy(rules, snap.Now, v) != "" {
			continue
		}
		if c, ok := size(rules, symbol, v, v); ok {
			c.EstCost = c.EstCost.Div(decimal.NewFromInt(2)) // size counted both legs
			out = append(out, c)
		}
	}
	sortByCost(out)
	return out
}

func sortByCost(cs []Candidate) {
	sort.SliceStable(cs, func(i, j int) bool {
		if c := cs[i].EstCost.Cmp(cs[j].EstCost); c != 0 {
			return c < 0
		}
		return cs[i].Symbol < cs[j].Symbol
	})
}

// undatedVenues do not say when they listed a contract. Their adapters can say
// whether one was traded on a given day (tradedOn).
var undatedVenues = []string{"hyperliquid", "whitebit"}

type tradedOn interface {
	TradedOn(ctx context.Context, symbol string, day time.Time) (bool, error)
}

// ReadBook reads a candidate's order book. On a venue that does not date its
// contracts it first checks that this one was already traded MinListedDays ago,
// and is an error otherwise: the rule is the same, asked where a request is spent
// on a few candidates and not on every contract.
func ReadBook(ctx context.Context, rules Rules, r base.DepthReader, symbol string, levels int, now time.Time) (base.OrderBook, error) {
	if v, ok := r.(tradedOn); ok {
		traded, err := v.TradedOn(ctx, symbol, now.AddDate(0, 0, -rules.MinListedDays))
		if err != nil {
			return base.OrderBook{}, err
		}
		if !traded {
			return base.OrderBook{}, fmt.Errorf("%s: %s", symbol, WhyListedAge)
		}
	}
	return r.FetchOrderBook(ctx, symbol, levels)
}

// venueWhy checks the rules of each venue on its own.
func venueWhy(rules Rules, now time.Time, views ...*VenueView) string {
	for _, v := range views {
		listed := v.Market.ListedAt
		// ReadBook checks the age where the venue states none.
		undated := listed.IsZero() && slices.Contains(undatedVenues, v.Market.ExchangeID)
		if !undated && (listed.IsZero() || now.Sub(listed) < time.Duration(rules.MinListedDays)*24*time.Hour) {
			return WhyListedAge
		}
		if !v.Ticker.Usable {
			return WhyQuote
		}
		t := v.Ticker.Ticker
		if !t.Bid.IsPositive() || !t.Ask.IsPositive() || !t.Bid.LessThan(t.Ask) {
			return WhyQuote
		}
		if t.Volume24h.Mul(ordersize.PriceOf(&t)).LessThan(rules.MinVolumeUSD) {
			return WhyVolume
		}
		if spreadPct(t).GreaterThan(rules.MaxSpreadPct) {
			return WhySpread
		}
	}
	return ""
}

func priceGapWhy(rules Rules, a, b *VenueView) string {
	ma, mb := mid(a.Ticker.Ticker), mid(b.Ticker.Ticker)
	avg := ma.Add(mb).Div(decimal.NewFromInt(2))
	if !avg.IsPositive() || ma.Sub(mb).Abs().Div(avg).Mul(decimal.NewFromInt(100)).GreaterThan(rules.MaxPriceGapPct) {
		return WhyPriceGap
	}
	return ""
}

// fundingWhy applies the funding timing the run wants. A venue that does not say
// when it settles next cannot be shown to be clear of a settlement, so it is left
// out, never assumed to be.
func fundingWhy(rules Rules, now time.Time, want Window, a, b *VenueView) string {
	next := func(v *VenueView) (time.Time, bool) {
		if v.Funding == nil || !v.Funding.HasKnownInterval() || v.Funding.NextFundingTime.IsZero() {
			return time.Time{}, false
		}
		return v.Funding.NextFundingTime, true
	}
	na, okA := next(a)
	nb, okB := next(b)
	if !okA || !okB {
		return WhyFundingTime
	}
	switch {
	case want.Funding:
		for _, n := range []time.Time{na, nb} {
			if d := n.Sub(now); d < want.Min || d > want.Max {
				return WhyFundingMatch
			}
		}
		if diff := na.Sub(nb).Abs(); diff > want.Together {
			return WhyFundingMatch
		}
	case want.Quiet:
		for _, n := range []time.Time{na, nb} {
			if d := n.Sub(now); d < rules.FundingClear {
				return WhyFundingTime
			}
		}
	}
	return ""
}

// size finds the smallest quantity of the base asset that both venues take and
// that is worth enough to be checked (issue #73, "Order size"): a whole number
// of steps on each leg, above each venue's minimums with headroom over a minimum
// given in money, and worth at least MinOrderUSD on each leg. It is never worth
// more than MaxOrderUSD. It is checked with ordersize, which rounds nothing.
func size(rules Rules, symbol string, a, b *VenueView) (Candidate, bool) {
	legs := []*VenueView{a, b}
	step := ordersize.CommonStep(a.Market, b.Market)
	if !step.IsPositive() {
		return Candidate{}, false
	}

	floor := decimal.Zero // the smallest quantity any rule allows, in base units
	for _, v := range legs {
		m := v.Market
		price := ordersize.PriceOf(&v.Ticker.Ticker)
		if !price.IsPositive() {
			return Candidate{}, false
		}
		cs := ordersize.ContractSize(m)
		floor = decimal.Max(floor,
			ordersize.MinContracts(m).Mul(cs),
			rules.MinOrderUSD.Div(price),
		)
		for _, money := range []decimal.Decimal{m.MinCost, m.MinNotional} {
			if money.IsPositive() {
				floor = decimal.Max(floor, money.Mul(rules.MoneyHeadroom).Div(price))
			}
		}
	}
	// The smallest whole number of steps at or above the floor.
	steps := floor.Div(step).Ceil()
	if !steps.IsPositive() {
		steps = decimal.NewFromInt(1)
	}
	qty := steps.Mul(step)

	ordersizeLegs := make([]ordersize.Leg, len(legs))
	for i, v := range legs {
		ordersizeLegs[i] = ordersize.NewLeg(v.Market, &v.Ticker.Ticker)
	}
	if len(ordersize.Check(qty, ordersizeLegs...)) > 0 {
		return Candidate{}, false
	}

	c := Candidate{
		Symbol: symbol, A: a, B: b, BaseQty: qty,
		Contracts: map[string]decimal.Decimal{}, Notional: map[string]decimal.Decimal{},
	}
	for _, v := range legs {
		m, t := v.Market, v.Ticker.Ticker
		value := qty.Mul(ordersize.PriceOf(&t))
		if value.LessThan(rules.MinOrderUSD) || value.GreaterThan(rules.MaxOrderUSD) {
			return Candidate{}, false
		}
		c.Contracts[m.ExchangeID] = qty.Div(ordersize.ContractSize(m))
		c.Notional[m.ExchangeID] = value
		two := decimal.NewFromInt(2)
		c.EstCost = c.EstCost.Add(value.Mul(two.Mul(m.TakerFee).Add(spreadPct(t).Div(decimal.NewFromInt(100)))))
	}
	return c, true
}

// ApplyDepth keeps the candidates that have at least MinDepthMultiple times the
// order's value resting within DepthBandPct of the best price, on both sides of
// the book, on each venue. A candidate with no usable book is left out. books
// holds the books that were read, by venue and symbol; the order of the
// candidates is kept.
func ApplyDepth(rules Rules, cands []Candidate, books func(venue, symbol string) (base.OrderBook, bool)) (kept []Candidate, why map[string]int) {
	why = map[string]int{}
	for _, c := range cands {
		ok := true
		for _, v := range []*VenueView{c.A, c.B} {
			venue := v.Market.ExchangeID
			book, have := books(venue, c.Symbol)
			if !have || book.Validate() != nil {
				why[WhyNoBook]++
				ok = false
				break
			}
			need := c.Notional[venue].Mul(rules.MinDepthMultiple)
			cs := ordersize.ContractSize(v.Market)
			if depth.Within(depth.Bids, book.Bids, cs, rules.DepthBandPct).LessThan(need) ||
				depth.Within(depth.Asks, book.Asks, cs, rules.DepthBandPct).LessThan(need) {
				why[WhyDepth]++
				ok = false
				break
			}
		}
		if ok {
			kept = append(kept, c)
		}
	}
	return kept, why
}

// Pair is two venues that are traded against each other.
type Pair [2]string

func (p Pair) String() string { return fmt.Sprintf("%s/%s", p[0], p[1]) }

// mid is the middle of the bid and the ask.
func mid(t domain.Ticker) decimal.Decimal {
	return t.Bid.Add(t.Ask).Div(decimal.NewFromInt(2))
}

// spreadPct is the bid-ask spread in percent of the mid.
func spreadPct(t domain.Ticker) decimal.Decimal {
	m := mid(t)
	if !m.IsPositive() {
		return decimal.NewFromInt(100)
	}
	return t.Ask.Sub(t.Bid).Div(m).Mul(decimal.NewFromInt(100))
}
