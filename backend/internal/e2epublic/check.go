package e2epublic

import (
	"fmt"
	"math"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// The functions in this file are the e2e's own judgement of the data. They do
// not trust the API's valid/stale/usable flags: the flags are re-derived from
// the raw fields and any disagreement is itself a violation, so a bug in the
// API's flagging cannot make bad data look good.

func violation(area, symbol, kind, format string, args ...any) Violation {
	return Violation{Area: area, Symbol: symbol, Kind: kind, Detail: fmt.Sprintf(format, args...), Count: 1}
}

// CheckMarket judges the API's market row for a required symbol: it must
// exist, be the right instrument, be an active perpetual, and carry a contract
// size, an amount step and fees. The domain model cannot tell a missing fee
// from a zero fee, so a zero fee is treated as missing. A taker fee must be
// positive. A maker fee may be negative: that is a rebate, which Gate
// publishes (maker_fee_rate is -0.0001 on every one of its USDT contracts), and
// the arbitrage calculator likewise treats fees as missing only when they are
// zero.
func CheckMarket(spec Spec, symbol string, m *domain.Market) []Violation {
	if m == nil {
		return []Violation{violation(AreaMarkets, symbol, KindMarketMissing, "market %s not served by the API", symbol)}
	}
	var vs []Violation
	add := func(kind, format string, args ...any) {
		vs = append(vs, violation(AreaMarkets, symbol, kind, format, args...))
	}

	if m.Symbol != symbol {
		add(KindIdentity, "symbol is %q, want %q", m.Symbol, symbol)
	}
	if m.ExchangeID != spec.Exchange {
		add(KindIdentity, "exchange_id is %q, want %q", m.ExchangeID, spec.Exchange)
	}
	if base, quote, settle, ok := splitPerpSymbol(symbol); ok {
		// A venue with a settle coin of its own is not held to the symbol's: its
		// symbol says what the contract is priced in (issue #339).
		if asset, own := domain.VenueSettleAsset(spec.Exchange); own {
			settle = asset
		}
		if m.BaseAsset != base || m.QuoteAsset != quote || m.SettleAsset != settle {
			add(KindIdentity, "base/quote/settle are %s/%s/%s, want %s/%s/%s",
				m.BaseAsset, m.QuoteAsset, m.SettleAsset, base, quote, settle)
		}
	}
	if !m.Active {
		add(KindMarketInactive, "market is not active")
	}
	// Active comes from CCXT and is true for a pre-market contract on three of
	// the four venues, so the venue's own state is checked as well (issue #50).
	if m.TradingStatus != domain.TradingStatusTrading {
		add(KindMarketState, "trading status is %q (venue status %q), want %q", m.TradingStatus, m.NativeStatus, domain.TradingStatusTrading)
	}
	if m.MarketType != domain.MarketTypePerpetual {
		add(KindMarketType, "market type is %q, want %q", m.MarketType, domain.MarketTypePerpetual)
	}
	if !m.ContractSize.IsPositive() {
		add(KindContractSize, "contract size is %s, want > 0", m.ContractSize)
	}
	if !m.AmountStep.IsPositive() {
		add(KindAmountStep, "amount step is %s, want > 0", m.AmountStep)
	}
	if !m.TakerFee.IsPositive() || m.MakerFee.IsZero() {
		add(KindFees, "taker/maker fee are %s/%s, want taker > 0 and maker != 0", m.TakerFee, m.MakerFee)
	}
	return vs
}

// structuralTickerViolations are the faults that make a quote unusable
// regardless of age. They mirror domain.Ticker.Validate but are written out
// here on purpose, so the e2e does not depend on the code under test.
func structuralTickerViolations(spec Spec, symbol string, t domain.Ticker, at time.Time) []Violation {
	var vs []Violation
	add := func(kind, format string, args ...any) {
		vs = append(vs, violation(AreaTickers, symbol, kind, format, args...))
	}

	if t.Symbol != symbol {
		add(KindIdentity, "symbol is %q, want %q", t.Symbol, symbol)
	}
	if t.ExchangeID != spec.Exchange {
		add(KindIdentity, "exchange_id is %q, want %q", t.ExchangeID, spec.Exchange)
	}
	if !t.Bid.IsPositive() {
		add(KindBidNotPositive, "bid is %s, want > 0", t.Bid)
	}
	if !t.Ask.IsPositive() {
		add(KindAskNotPositive, "ask is %s, want > 0", t.Ask)
	}
	if t.Bid.IsPositive() && t.Ask.IsPositive() && !t.Bid.LessThan(t.Ask) {
		add(KindCrossed, "bid %s is not below ask %s", t.Bid, t.Ask)
	}
	switch {
	case t.SourceTime.IsZero():
		add(KindNoSourceTime, "no exchange timestamp")
	case t.SourceTime.After(at.Add(spec.MaxFutureSkew)):
		add(KindSourceFuture, "exchange timestamp is %s ahead of local time (tolerance %s)",
			t.SourceTime.Sub(at).Round(time.Millisecond), spec.MaxFutureSkew)
	}
	return vs
}

// CheckTicker judges one API reading of a ticker: positive, uncrossed quote,
// an exchange timestamp, and age under the threshold. It also requires the
// API's own valid/usable flags to agree with that verdict.
func CheckTicker(spec Spec, o TickerObs) []Violation {
	t := o.View.Ticker
	vs := structuralTickerViolations(spec, o.Symbol, t, o.At)
	structurallyValid := len(vs) == 0

	stale := false
	if !t.SourceTime.IsZero() {
		age := o.At.Sub(t.SourceTime)
		if age > spec.MaxTickerAge {
			stale = true
			vs = append(vs, violation(AreaTickers, o.Symbol, KindStale,
				"exchange timestamp is %s old, max %s", age.Round(time.Millisecond), spec.MaxTickerAge))
		}
		if !nearBoundary(age, spec.MaxTickerAge) && o.View.Stale != stale {
			vs = append(vs, violation(AreaTickers, o.Symbol, KindFlagMismatch,
				"API says stale=%v but age is %s against max %s", o.View.Stale, age.Round(time.Millisecond), spec.MaxTickerAge))
		}
	}
	// Not part of the quote's validity: a ticker whose price stream has not
	// reported yet has none. evaluateTickers requires it within the window.
	if c := t.Change24h; c.Valid && c.Decimal.Abs().GreaterThan(decimal.NewFromInt(change24hBound)) {
		vs = append(vs, violation(AreaTickers, o.Symbol, KindChangeBounds,
			"change_24h %s exceeds the ±%d%% sanity bound", c.Decimal, change24hBound))
	}
	// The sizes come with the quote, so every reading has both.
	for _, side := range []struct {
		name  string
		qty   decimal.NullDecimal
		price decimal.Decimal
	}{{"bid", t.BidQty, t.Bid}, {"ask", t.AskQty, t.Ask}} {
		if !side.qty.Valid || !side.qty.Decimal.IsPositive() {
			vs = append(vs, violation(AreaTickers, o.Symbol, KindSizeMissing,
				"%s_qty is %v, want a size > 0", side.name, side.qty))
			continue
		}
		value := side.qty.Decimal.Mul(side.price)
		if value.LessThan(decimal.NewFromInt(minTopOfBookUSD)) || value.GreaterThan(decimal.NewFromInt(maxTopOfBookUSD)) {
			vs = append(vs, violation(AreaTickers, o.Symbol, KindSizeBounds,
				"%s_qty %s at %s is worth %s, outside %d to %d", side.name, side.qty.Decimal, side.price, value,
				minTopOfBookUSD, maxTopOfBookUSD))
		}
	}
	if o.View.Valid != structurallyValid {
		vs = append(vs, violation(AreaTickers, o.Symbol, KindFlagMismatch,
			"API says valid=%v (%q) but the quote is structurally valid=%v", o.View.Valid, o.View.InvalidReason, structurallyValid))
	}
	if usable := structurallyValid && !stale; o.View.Usable != usable && !boundaryDriven(o, spec) {
		vs = append(vs, violation(AreaTickers, o.Symbol, KindFlagMismatch,
			"API says usable=%v but the quote is usable=%v", o.View.Usable, usable))
	}
	return vs
}

// boundaryDriven reports whether a usable/stale disagreement could be down to
// the two clocks reads straddling the staleness threshold.
func boundaryDriven(o TickerObs, spec Spec) bool {
	return !o.View.SourceTime.IsZero() && nearBoundary(o.At.Sub(o.View.SourceTime), spec.MaxTickerAge)
}

func nearBoundary(age, limit time.Duration) bool {
	d := age - limit
	if d < 0 {
		d = -d
	}
	return d <= flagBoundarySlack
}

// CheckFunding judges one API reading of a required symbol's funding rate:
// the interval and the next funding time must be known (not guessed), the
// next funding time must lie ahead of the fetch within one interval, and the
// row must have been fetched recently.
func CheckFunding(spec Spec, o FundingObs) []Violation {
	f := o.View.FundingRate
	var vs []Violation
	add := func(kind, format string, args ...any) {
		vs = append(vs, violation(AreaFunding, o.Symbol, kind, format, args...))
	}

	if f.Symbol != o.Symbol {
		add(KindIdentity, "symbol is %q, want %q", f.Symbol, o.Symbol)
	}
	if f.ExchangeID != spec.Exchange {
		add(KindIdentity, "exchange_id is %q, want %q", f.ExchangeID, spec.Exchange)
	}

	fetched := f.FetchedAt
	if fetched.IsZero() {
		fetched = f.UpdatedAt // legacy rows carried the poll time here
	}

	if f.IntervalHours <= 0 {
		add(KindIntervalUnknown, "funding interval is unknown (interval_hours=%d)", f.IntervalHours)
	}
	// The next funding time is judged against when the row was fetched, not
	// against now: a run that straddles a funding timestamp legitimately sees a
	// row, still inside the staleness allowance below, whose next funding time
	// passed a few seconds ago.
	ref := fetched
	if ref.IsZero() {
		ref = o.At
	}
	switch {
	case f.NextFundingTime.IsZero():
		add(KindNextTimeMissing, "next funding time is unknown")
	case !f.NextFundingTime.After(ref):
		add(KindNextTimePast, "next funding time %s is not after the time the rate was fetched (%s)",
			f.NextFundingTime.Format(time.RFC3339), ref.Format(time.RFC3339))
	case f.IntervalHours > 0:
		interval := time.Duration(f.IntervalHours) * time.Hour
		if until := f.NextFundingTime.Sub(ref); until > interval+fundingIntervalSlack {
			add(KindNextBeyond, "next funding is %s after fetch, beyond the %dh interval",
				until.Round(time.Second), f.IntervalHours)
		}
	}

	rate, _ := f.Rate.Float64()
	if math.Abs(rate) > fundingRateBound {
		add(KindRateOutOfBounds, "rate %s exceeds the ±%v sanity bound", f.Rate, fundingRateBound)
	}

	switch age := o.At.Sub(fetched); {
	case fetched.IsZero():
		add(KindFundingStale, "no fetch time recorded")
	case age > spec.MaxFundingAge:
		add(KindFundingStale, "fetched %s ago, max %s", age.Round(time.Millisecond), spec.MaxFundingAge)
	case age < -spec.MaxFutureSkew:
		add(KindFundingFuture, "fetched %s in the future", (-age).Round(time.Millisecond))
	}
	return vs
}

// classifyTicker adds one API ticker row to the exchange-wide totals.
func (t *Totals) classifyTicker(spec Spec, tk domain.Ticker, at time.Time) {
	t.Tickers++
	if vs := structuralTickerViolations(spec, tk.Symbol, tk, at); len(vs) > 0 {
		t.TickersInvalid++
		if t.TickerFaults == nil {
			t.TickerFaults = map[string]int{}
		}
		for _, v := range vs {
			t.TickerFaults[v.Kind]++
		}
		return
	}
	age := at.Sub(tk.SourceTime)
	t.TickerAges = append(t.TickerAges, age)
	if age > spec.MaxTickerAge {
		t.TickersStale++
		return
	}
	t.TickersValid++
}

// classifyFunding adds one API funding row to the exchange-wide totals and
// returns a violation for a half-known row: an interval without a next
// funding time is neither known nor explicitly unknown. An unknown interval
// (interval_hours == 0) is allowed outside the required symbols, because it
// is explicit: nothing downstream may normalize it. market is the listed
// market for the row's symbol, nil if there is none.
func (t *Totals) classifyFunding(f domain.FundingRate, market *domain.Market) *Violation {
	t.Funding++
	switch {
	case f.IntervalHours <= 0:
		t.FundingUnknown++
		switch {
		case market == nil:
			t.FundingUnknownUnlisted++
		case market.Active && market.MarketType == domain.MarketTypePerpetual:
			t.FundingUnknownActive++
			if len(t.UnknownActiveSymbols) < maxExamples {
				t.UnknownActiveSymbols = append(t.UnknownActiveSymbols, f.Symbol)
			}
		}
	case f.NextFundingTime.IsZero():
		t.FundingHalfKnown++
		v := violation(AreaFunding, f.Symbol, KindHalfKnown,
			"interval is %dh but next funding time is missing", f.IntervalHours)
		return &v
	default:
		t.FundingKnown++
	}
	return nil
}
