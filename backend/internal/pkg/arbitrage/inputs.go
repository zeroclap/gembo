package arbitrage

import (
	"bytes"
	"encoding/json"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// Inputs is everything the calculators compute from: for each venue, its markets,
// tickers and funding rates, as the latest of each is known (issue #249). It is
// kept in memory by arbitrage-worker, which applies each Pub/Sub message to it as
// it arrives, and built from the store by Recompute, which has no other source.
// Both then run the same Compute over it, so that a recompute of one symbol and a
// recompute of every symbol are one code path.
//
// What it holds is raw: a quote that has gone stale is still there, and Compute
// judges it at the time it is asked, since a quote ages with no message to say
// so. Aged is how a caller finds out which have crossed a limit. Nothing here is
// the system of record: whoever holds it can rebuild it from the store.
//
// It is not safe for concurrent use.
type Inputs struct {
	ids    []string // the venues, sorted, so that pairs come in a fixed order
	venues map[string]*venueInputs
	policy domain.QualityPolicy
	swept  time.Time // when Aged last looked
}

// venueInputs is one venue's data and whether each ticker and funding rate was
// usable when Aged last judged it.
type venueInputs struct {
	exchangeData
	tickerUsable  map[string]bool
	fundingUsable map[string]bool
}

// NewInputs returns empty Inputs for the venues. policy is what makes a ticker or
// a funding rate usable, which Aged reports the changes of.
func NewInputs(exchangeIDs []string, policy domain.QualityPolicy) *Inputs {
	in := &Inputs{
		ids:    slices.Clone(exchangeIDs),
		venues: make(map[string]*venueInputs, len(exchangeIDs)),
		policy: policy,
	}
	slices.Sort(in.ids)
	in.ids = slices.Compact(in.ids)
	for _, id := range in.ids {
		in.venues[id] = newVenueInputs()
	}
	return in
}

func newVenueInputs() *venueInputs {
	return &venueInputs{
		exchangeData: exchangeData{
			funding: make(map[string]domain.FundingRate),
			tickers: make(map[string]domain.Ticker),
			markets: make(map[string]domain.Market),
		},
		tickerUsable:  make(map[string]bool),
		fundingUsable: make(map[string]bool),
	}
}

// SetTicker records t as the newest ticker of its venue and symbol, and reports
// whether it changes an input of an opportunity: the bid, the ask or the size at
// either, or whether the quote can be used at all. A ticker that changes only the
// last price, the volume or the times replaces the one held, so that the quote is
// judged by its latest time, and reports false, unless that time makes a quote
// that had aged past its limit usable again (the venue sends the same book once
// more): the pairs it was taken out of come back. A venue the Inputs does not
// hold is ignored.
func (in *Inputs) SetTicker(t domain.Ticker, now time.Time) (changed bool) {
	v := in.venues[t.ExchangeID]
	if v == nil {
		return false
	}
	old, held := v.tickers[t.Symbol]
	usable := t.Usable(now, in.policy)
	flipped := held && v.tickerUsable[t.Symbol] != usable
	v.tickers[t.Symbol] = t
	v.tickerUsable[t.Symbol] = usable
	return !held || quoteChanged(old, t) || flipped
}

// quoteChanged reports whether b is another quote than a: what a spread and a
// funding opportunity are worked out from.
func quoteChanged(a, b domain.Ticker) bool {
	return !a.Bid.Equal(b.Bid) || !a.Ask.Equal(b.Ask) ||
		!nullEqual(a.BidQty, b.BidQty) || !nullEqual(a.AskQty, b.AskQty)
}

func nullEqual(a, b decimal.NullDecimal) bool {
	return a.Valid == b.Valid && (!a.Valid || a.Decimal.Equal(b.Decimal))
}

// SetFundingRate records fr as the newest funding rate of its venue and symbol,
// and reports whether it changes an input of an opportunity: the rate or the
// schedule (the settlement interval and the next payment), or whether the rate can
// be used at all. A rate that only carries a later fetch time, or other prices,
// replaces the one held and reports false, unless that fetch makes a rate that had
// aged past its limit usable again.
func (in *Inputs) SetFundingRate(fr domain.FundingRate, now time.Time) (changed bool) {
	v := in.venues[fr.ExchangeID]
	if v == nil {
		return false
	}
	old, held := v.funding[fr.Symbol]
	usable := usableFundingRate(fr, now, in.policy)
	flipped := held && v.fundingUsable[fr.Symbol] != usable
	v.funding[fr.Symbol] = fr
	v.fundingUsable[fr.Symbol] = usable
	return !held || !old.Rate.Equal(fr.Rate) || old.IntervalHours != fr.IntervalHours ||
		!old.NextFundingTime.Equal(fr.NextFundingTime) || flipped
}

// Replace makes what is given all that is known of one venue, as a reload from
// the store does. A venue the Inputs does not hold is ignored.
func (in *Inputs) Replace(exchangeID string, markets []domain.Market, tickers []domain.Ticker, rates []domain.FundingRate, now time.Time) {
	if in.venues[exchangeID] == nil {
		return
	}
	v := newVenueInputs()
	for _, m := range markets {
		v.markets[m.Symbol] = m
	}
	for _, t := range tickers {
		v.tickers[t.Symbol] = t
		v.tickerUsable[t.Symbol] = t.Usable(now, in.policy)
	}
	for _, fr := range rates {
		v.funding[fr.Symbol] = fr
		v.fundingUsable[fr.Symbol] = usableFundingRate(fr, now, in.policy)
	}
	in.venues[exchangeID] = v
}

// HasMarket reports whether the venue's market of the symbol is held. Nothing
// announces a market, so one that is not held may only not have been read yet.
func (in *Inputs) HasMarket(exchangeID, symbol string) bool {
	v := in.venues[exchangeID]
	if v == nil {
		return false
	}
	_, ok := v.markets[symbol]
	return ok
}

// SetMarkets makes markets all that is known of the venue's markets, leaving its
// tickers and funding rates as they are, and returns the symbols whose market is
// new, gone or different. A venue the Inputs does not hold is ignored.
func (in *Inputs) SetMarkets(exchangeID string, markets []domain.Market) (changed []string) {
	v := in.venues[exchangeID]
	if v == nil {
		return nil
	}
	next := make(map[string]domain.Market, len(markets))
	for _, m := range markets {
		next[m.Symbol] = m
		if old, ok := v.markets[m.Symbol]; !ok || !sameMarket(old, m) {
			changed = append(changed, m.Symbol)
		}
	}
	for symbol := range v.markets {
		if _, ok := next[symbol]; !ok {
			changed = append(changed, symbol)
		}
	}
	v.markets = next
	return changed
}

// sameMarket reports whether two markets say the same, by what is stored of them.
func sameMarket(a, b domain.Market) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}

// Venue is one venue's contract of one symbol.
type Venue struct{ Exchange, Symbol string }

// Aged returns the contracts whose inputs have changed with time alone since the
// last call: a ticker or a funding rate that is no longer usable (or is again),
// and a funding rate whose next payment has passed. No message announces these, so
// the caller looks now and then, and recomputes the symbols it names. The first
// call only takes note of the state.
func (in *Inputs) Aged(now time.Time) []Venue {
	var out []Venue
	seen := make(map[Venue]struct{})
	add := func(id, symbol string) {
		k := Venue{id, symbol}
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	for _, id := range in.ids {
		v := in.venues[id]
		for symbol, t := range v.tickers {
			if u := t.Usable(now, in.policy); u != v.tickerUsable[symbol] {
				v.tickerUsable[symbol] = u
				add(id, symbol)
			}
		}
		for symbol, fr := range v.funding {
			if u := usableFundingRate(fr, now, in.policy); u != v.fundingUsable[symbol] {
				v.fundingUsable[symbol] = u
				add(id, symbol)
			}
			if next := fr.NextFundingTime; !in.swept.IsZero() && !next.IsZero() && next.After(in.swept) && !next.After(now) {
				add(id, symbol)
			}
		}
	}
	in.swept = now
	return out
}

// Symbols returns every symbol some venue holds a ticker or a funding rate of,
// sorted.
func (in *Inputs) Symbols() []string {
	set := make(map[string]struct{})
	for _, v := range in.venues {
		for symbol := range v.tickers {
			set[symbol] = struct{}{}
		}
		for symbol := range v.funding {
			set[symbol] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for symbol := range set {
		out = append(out, symbol)
	}
	slices.Sort(out)
	return out
}

// Ticker returns the ticker held for a venue's symbol.
func (in *Inputs) Ticker(exchangeID, symbol string) (domain.Ticker, bool) {
	v := in.venues[exchangeID]
	if v == nil {
		return domain.Ticker{}, false
	}
	t, ok := v.tickers[symbol]
	return t, ok
}

// Venues says which venues an update touched. A nil Venues is every venue.
type Venues map[string]struct{}

// Has reports whether the venue is one of them.
func (v Venues) Has(exchangeID string) bool {
	if v == nil {
		return true
	}
	_, ok := v[exchangeID]
	return ok
}

// touches reports whether a pair of venues has one that was touched, which is
// when its opportunity can have changed.
func (v Venues) touches(exA, exB string) bool { return v.Has(exA) || v.Has(exB) }
