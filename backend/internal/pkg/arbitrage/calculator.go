// Package arbitrage implements the funding rate arbitrage calculator.
// It compares funding rates across exchanges to find cross-exchange
// long+short arbitrage opportunities.
package arbitrage

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/shopspring/decimal"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/fundinghistory"
)

var (
	dec8   = decimal.NewFromInt(8)
	dec3   = decimal.NewFromInt(3)
	dec100 = decimal.NewFromInt(100)
	dec365 = decimal.NewFromInt(365)
	dec2   = decimal.NewFromInt(2)
)

// Store is what a recompute reads the inputs from and writes the opportunities
// to. The calculators name only that, so that a program that only simulates
// (internal/pkg/marketapi) links none of the stores (issue #393).
type Store interface {
	ListFundingRates(ctx context.Context, exchangeID string) ([]domain.FundingRate, error)
	ListTickers(ctx context.Context, exchangeID string) ([]domain.Ticker, error)
	ListMarkets(ctx context.Context, exchangeID string) ([]domain.Market, error)
	SetArbitrage(ctx context.Context, a domain.Arbitrage) error
}

// Calculator recomputes arbitrage opportunities from funding rates and tickers.
type Calculator struct {
	store    Store
	logger   *slog.Logger
	policy   domain.QualityPolicy
	identity IdentityRules
	reporter identityReporter
	history  PaidHistory // nil: opportunities say nothing of what was paid
}

// NewCalculator creates a new arbitrage calculator.
func NewCalculator(st Store, logger *slog.Logger, opts ...Option) *Calculator {
	s := applyOptions(opts)
	return &Calculator{
		store:    st,
		logger:   logger,
		policy:   s.policy,
		identity: s.identity,
		history:  s.history,
	}
}

// exchangeData holds the funding rates, tickers, and markets for one exchange, keyed by symbol.
type exchangeData struct {
	funding map[string]domain.FundingRate
	tickers map[string]domain.Ticker
	markets map[string]domain.Market
}

// Policy returns the quote-quality thresholds the calculator judges inputs by.
func (c *Calculator) Policy() domain.QualityPolicy { return c.policy }

// NewPass starts counting what a run of Compute leaves out; Finish reports it.
func (c *Calculator) NewPass() *Pass { return &Pass{gate: newPairGate(c.identity)} }

// Finish logs what the pass left out, at most once a minute.
func (c *Calculator) Finish(p *Pass, now time.Time) {
	if p != nil {
		c.reporter.report(p.gate, c.logger, "funding", now)
	}
}

// Audit logs the inputs that Compute cannot use, as a recompute always did: a
// venue that sends no source time, or no settlement interval, would otherwise
// just have no opportunities. Compute itself says nothing of them, as it runs for
// every quote change.
func (c *Calculator) Audit(in *Inputs, now time.Time) {
	for _, id := range in.ids {
		v := in.venues[id]
		rates := make([]domain.FundingRate, 0, len(v.funding))
		for _, fr := range v.funding {
			rates = append(rates, fr)
		}
		knownIntervalFunding(c.logger, id, freshFunding(c.logger, id, rates, now, c.policy))
		tickers := make([]domain.Ticker, 0, len(v.tickers))
		for _, t := range v.tickers {
			tickers = append(tickers, t)
		}
		usableTickers(c.logger, id, tickers, now, c.policy)
	}
}

// Recompute loads all funding rates and tickers from the store, finds cross-exchange
// pairs, computes arbitrage metrics, and writes results back to the store. It is
// Compute run over every symbol.
func (c *Calculator) Recompute(ctx context.Context, exchangeIDs []string) error {
	now := time.Now().UTC()

	in := NewInputs(exchangeIDs, c.policy)
	for _, eid := range exchangeIDs {
		rates, err := c.store.ListFundingRates(ctx, eid)
		if err != nil {
			c.logger.Warn("list funding rates", "exchange", eid, "error", err)
			continue
		}
		tickers, err := c.store.ListTickers(ctx, eid)
		if err != nil {
			c.logger.Warn("list tickers", "exchange", eid, "error", err)
			continue
		}
		markets, err := c.store.ListMarkets(ctx, eid)
		if err != nil {
			c.logger.Warn("list markets", "exchange", eid, "error", err)
		}
		in.Replace(eid, markets, tickers, rates, now)
	}
	c.Audit(in, now)

	// A shared symbol is not a shared instrument: pair only verified contracts.
	pass := c.NewPass()
	for _, symbol := range in.Symbols() {
		for _, arb := range c.Compute(in, symbol, nil, now, pass) {
			if err := c.store.SetArbitrage(ctx, arb); err != nil {
				c.logger.Warn("store arbitrage", "symbol", symbol, "error", err)
			}
		}
	}
	c.Finish(pass, now)

	return nil
}

// Compute works out the funding opportunities of one symbol at now: one for each
// pair of venues that has a usable funding rate and ticker for it and whose
// contracts are verified to be the same instrument. Only the pairs with a venue in
// touched are worked out (nil: all), which is what an update of that venue can
// have changed. Each comes identified, ready to be stored. It reads in and
// nothing else, and changes nothing but pass.
func (c *Calculator) Compute(in *Inputs, symbol string, touched Venues, now time.Time, pass *Pass) []domain.Arbitrage {
	var buf [16]string
	eids := buf[:0]
	for _, id := range in.ids {
		if fr, ok := in.venues[id].funding[symbol]; ok && usableFundingRate(fr, now, in.policy) {
			eids = append(eids, id)
		}
	}
	if len(eids) < 2 {
		return nil
	}

	var out []domain.Arbitrage
	for i := 0; i < len(eids); i++ {
		for j := i + 1; j < len(eids); j++ {
			exA, exB := eids[i], eids[j]
			if !touched.touches(exA, exB) {
				continue
			}
			dataA, dataB := &in.venues[exA].exchangeData, &in.venues[exB].exchangeData
			if !allowPair(c.identity, pass, symbol, exA, exB, dataA, dataB) {
				continue
			}
			arb := c.computePair(symbol, exA, exB, dataA, dataB, now)
			if arb == nil {
				continue
			}
			if err := arb.Identify(); err != nil {
				c.logger.Warn("identify arbitrage", "symbol", symbol, "error", err)
				continue
			}
			out = append(out, *arb)
		}
	}
	return out
}

// computePair computes the arbitrage opportunity between two exchanges for a symbol.
// Returns nil if data is insufficient.
func (c *Calculator) computePair(
	symbol, exA, exB string,
	dataA, dataB *exchangeData,
	now time.Time,
) *domain.Arbitrage {
	frA, okA := dataA.funding[symbol]
	frB, okB := dataB.funding[symbol]
	if !okA || !okB || !usableFundingRate(frA, now, c.policy) || !usableFundingRate(frB, now, c.policy) {
		return nil
	}

	tA, okTA := dataA.tickers[symbol]
	tB, okTB := dataB.tickers[symbol]
	if !okTA || !okTB || !tA.Usable(now, c.policy) || !tB.Usable(now, c.policy) {
		return nil
	}

	// Normalize both rates to 8h equivalent. An unknown interval cannot be
	// normalized, so no opportunity is produced from it.
	rate8hA, okA8 := normalizeRate8h(frA.Rate, frA.IntervalHours)
	rate8hB, okB8 := normalizeRate8h(frB.Rate, frB.IntervalHours)
	if !okA8 || !okB8 {
		return nil
	}

	// Strategy: long on the exchange with the lower 8h rate, short on the higher.
	// Net = short_rate_8h - long_rate_8h (positive = profitable).
	var longEx, shortEx string
	var longFR, shortFR domain.FundingRate
	var longTicker, shortTicker domain.Ticker
	var longRate8h, shortRate8h decimal.Decimal
	var longData, shortData *exchangeData

	if rate8hA.LessThanOrEqual(rate8hB) {
		longEx, shortEx = exA, exB
		longFR, shortFR = frA, frB
		longTicker, shortTicker = tA, tB
		longRate8h, shortRate8h = rate8hA, rate8hB
		longData, shortData = dataA, dataB
	} else {
		longEx, shortEx = exB, exA
		longFR, shortFR = frB, frA
		longTicker, shortTicker = tB, tA
		longRate8h, shortRate8h = rate8hB, rate8hA
		longData, shortData = dataB, dataA
	}

	netRate8h := shortRate8h.Sub(longRate8h)

	// APR = net_rate_8h * 3 payments/day * 365 days * 100 for percentage.
	apr := netRate8h.Mul(dec3).Mul(dec365).Mul(dec100)

	// Open spread = (short_bid - long_ask) / midpoint * 100, the formula a
	// rule's spread has too (issue #362).
	openSpread := domain.SpreadInOf(longTicker.Ask, shortTicker.Bid).Decimal

	// What closing now would cost, at the same two quotes (issue #236): the exit
	// spread, and the loss of opening and closing at once to the books' widths.
	exitSpread := domain.ExitSpreadOf(longTicker.Bid, shortTicker.Ask)

	// Fees: use real per-market fees from the store.
	// Fees are stored as ratios; convert to percentage for ArbitrageFees output.
	longFees, okLF := getMarketFees(longData, symbol)
	shortFees, okSF := getMarketFees(shortData, symbol)
	if !okLF || !okSF {
		return nil
	}

	openFeesPct := longFees.Taker.Add(shortFees.Taker).Mul(dec100)
	closeFeesPct := openFeesPct
	roundTripFeesPct := openFeesPct.Add(closeFeesPct)

	// NetAPRAfterFees: subtract annualized cost of one round-trip per year.
	// Simplification: assume you hold position for 1 year, pay fees once.
	netAPRAfterFees := apr.Sub(roundTripFeesPct)

	// Build legs.
	longMarket := longData.markets[symbol]
	shortMarket := shortData.markets[symbol]
	longLeg := buildLeg(longEx, longFR, longTicker, longRate8h, longFees, longMarket)
	shortLeg := buildLeg(shortEx, shortFR, shortTicker, shortRate8h, shortFees, shortMarket)

	entryTop, exitTop := topOfBook(longTicker, shortTicker)

	// Next payment info: which leg pays next?
	nextPayment := computeNextPayment(longLeg, shortLeg, now)

	// Full loop info.
	fullLoop := computeFullLoop(longLeg, shortLeg)

	// What the pair has paid in this direction, which the current APR does not
	// say.
	var history *domain.FundingPaid
	if c.history != nil {
		paid := c.history.Paid(symbol, longLeg, shortLeg, now)
		paid.CurrentVsPaid7d = fundinghistory.CurrentVsPaid(apr, paid.PaidAPR7d)
		history = &paid
	}

	// Ensure exchangeA < exchangeB alphabetically in the stored key.
	// The Long/Short assignment is independent of key ordering.
	return &domain.Arbitrage{
		Type:      domain.ArbitrageTypeFunding,
		Symbol:    symbol,
		ExchangeA: exA,
		ExchangeB: exB,
		Funding: &domain.FundingArbitrage{
			Long:       longLeg,
			Short:      shortLeg,
			NetRate8h:  netRate8h,
			APR:        apr,
			OpenSpread: openSpread,

			ExitSpread:       exitSpread,
			BookRoundTripPct: domain.BookRoundTrip(openSpread, exitSpread),

			EntryTopUSD: entryTop,
			ExitTopUSD:  exitTop,
			Fees: domain.ArbitrageFees{
				OpenFeesPct:      openFeesPct,
				CloseFeesPct:     closeFeesPct,
				RoundTripFeesPct: roundTripFeesPct,
				NetAPRAfterFees:  netAPRAfterFees,
			},
			NextPayment: nextPayment,
			FullLoop:    fullLoop,
			History:     history,
		},
		UpdatedAt: now,
	}
}

// normalizeRate8h normalizes a funding rate to an 8-hour equivalent.
// If the interval is 4h, the rate covers half the period, so multiply by 2.
// If 8h, use as-is. General formula: rate * (8 / interval).
//
// It returns false when the interval is unknown (<= 0). There is no safe
// default: assuming 8h makes a 1h or 4h rate look 8x or 2x too small (or too
// large), so the caller must drop the pair instead.
func normalizeRate8h(rate decimal.Decimal, intervalHours int) (decimal.Decimal, bool) {
	if intervalHours <= 0 {
		return decimal.Zero, false
	}
	return rate.Mul(dec8).Div(decimal.NewFromInt(int64(intervalHours))), true
}

func buildLeg(
	exchangeID string,
	fr domain.FundingRate,
	ticker domain.Ticker,
	rate8h decimal.Decimal,
	fees marketFees,
	market domain.Market,
) domain.ArbitrageLeg {
	return domain.ArbitrageLeg{
		ExchangeID:      exchangeID,
		FundingRate:     fr.Rate,
		IntervalHours:   fr.IntervalHours,
		Rate8h:          rate8h,
		NextFundingAt:   fr.NextFundingTime,
		NextFundingRate: fr.NextFundingRate,
		Price:           ticker.Price,
		Bid:             ticker.Bid,
		Ask:             ticker.Ask,
		MarkPrice:       fr.MarkPrice,
		IndexPrice:      fr.IndexPrice,
		Volume24h:       ticker.Volume24h,
		MakerFeePct:     fees.Maker.Mul(dec100),
		TakerFeePct:     fees.Taker.Mul(dec100),
		ContractSize:    market.ContractSize,

		Quote:            domain.QuoteTimesOf(ticker),
		FundingFetchedAt: fr.FetchedAt,
	}
}

// marketFees holds maker/taker fee ratios for a specific market (e.g. 0.00055 = 0.055%).
type marketFees struct {
	Maker decimal.Decimal
	Taker decimal.Decimal
}

// getMarketFees returns the taker/maker fees for a specific symbol on an exchange.
// Returns false if the market is not found or fees are zero (exchange did not report them).
func getMarketFees(ed *exchangeData, symbol string) (marketFees, bool) {
	m, ok := ed.markets[symbol]
	if !ok {
		return marketFees{}, false
	}
	if m.MakerFee.IsZero() && m.TakerFee.IsZero() {
		return marketFees{}, false
	}
	return marketFees{Maker: m.MakerFee, Taker: m.TakerFee}, true
}

// simultaneous defines the tolerance window within which two funding times
// are treated as firing at the same time (both legs settle together).
const simultaneous = time.Minute

// computeNextPayment determines the next funding payment event across both legs
// and returns the combined P&L impact for the arbitrageur.
//
// When both legs fire at the same time (within [simultaneous]), both
// contributions are summed into a single NextPaymentInfo so the caller sees
// the true combined net — identical to the first step of the LCM loop.
func computeNextPayment(long, short domain.ArbitrageLeg, now time.Time) domain.NextPaymentInfo {
	longNext := long.NextFundingAt
	shortNext := short.NextFundingAt

	longValid := !longNext.IsZero()
	shortValid := !shortNext.IsZero()

	// Both legs fire simultaneously — sum the P&L contributions.
	if longValid && shortValid {
		diff := longNext.Sub(shortNext)
		if diff < 0 {
			diff = -diff
		}
		if diff <= simultaneous {
			longPct := long.FundingRate.Neg() // long holder: receive when rate < 0
			shortPct := short.FundingRate     // short holder: receive when rate > 0
			combined := longPct.Add(shortPct)
			at := longNext
			if shortNext.Before(at) {
				at = shortNext
			}
			return domain.NextPaymentInfo{
				ExchangeID:    "both",
				Side:          domain.PositionSideLong, // not meaningful for combined
				Rate:          combined,
				PaymentPct:    combined,
				At:            at,
				TimeUntilSecs: max(0, int64(at.Sub(now).Seconds())),
			}
		}
	}

	// Only long is valid, or long fires strictly before short.
	if longValid && (!shortValid || longNext.Before(shortNext)) {
		// Long holder: if rate > 0, you pay; if rate < 0, you receive.
		paymentPct := long.FundingRate.Neg()
		return domain.NextPaymentInfo{
			ExchangeID:    long.ExchangeID,
			Side:          domain.PositionSideLong,
			Rate:          long.FundingRate,
			PaymentPct:    paymentPct,
			At:            longNext,
			TimeUntilSecs: max(0, int64(longNext.Sub(now).Seconds())),
		}
	}

	// Short fires next (or is the only valid leg).
	// Short holder: if rate > 0, you receive; if rate < 0, you pay.
	paymentPct := short.FundingRate
	return domain.NextPaymentInfo{
		ExchangeID:    short.ExchangeID,
		Side:          domain.PositionSideShort,
		Rate:          short.FundingRate,
		PaymentPct:    paymentPct,
		At:            shortNext,
		TimeUntilSecs: max(0, int64(shortNext.Sub(now).Seconds())),
	}
}

// computeFullLoop calculates the full funding cycle (LCM of intervals) and
// generates the ordered payment schedule with cumulative P&L.
//
// An unknown interval (<= 0) has no schedule, so it returns an empty loop
// rather than assuming one. computePair never gets here with one; the guard
// also keeps the payment loops below from spinning forever on a zero step.
func computeFullLoop(long, short domain.ArbitrageLeg) domain.FullLoopInfo {
	longInt := long.IntervalHours
	shortInt := short.IntervalHours
	if longInt <= 0 || shortInt <= 0 {
		return domain.FullLoopInfo{}
	}

	loopHours := lcm(longInt, shortInt)

	// Build payment schedule.
	type paymentEvent struct {
		hour       int
		exchangeID string
		side       domain.PositionSide
		rate       decimal.Decimal
	}

	var events []paymentEvent

	// Long leg payments: every longInt hours.
	for h := longInt; h <= loopHours; h += longInt {
		// Long holder: payment_pct = -rate (positive rate means you pay).
		events = append(events, paymentEvent{
			hour:       h,
			exchangeID: long.ExchangeID,
			side:       domain.PositionSideLong,
			rate:       long.FundingRate,
		})
	}

	// Short leg payments: every shortInt hours.
	for h := shortInt; h <= loopHours; h += shortInt {
		// Short holder: payment_pct = +rate (positive rate means you receive).
		events = append(events, paymentEvent{
			hour:       h,
			exchangeID: short.ExchangeID,
			side:       domain.PositionSideShort,
			rate:       short.FundingRate,
		})
	}

	// Sort by hour, then by exchange ID for determinism.
	sort.Slice(events, func(i, j int) bool {
		if events[i].hour != events[j].hour {
			return events[i].hour < events[j].hour
		}
		return events[i].exchangeID < events[j].exchangeID
	})

	cumulative := decimal.Zero
	payments := make([]domain.LoopPayment, len(events))
	for i, ev := range events {
		var pct decimal.Decimal
		if ev.side == domain.PositionSideLong {
			pct = ev.rate.Neg() // long holder pays opposite of rate
		} else {
			pct = ev.rate // short holder receives rate
		}
		cumulative = cumulative.Add(pct)
		payments[i] = domain.LoopPayment{
			ExchangeID: ev.exchangeID,
			Side:       ev.side,
			Rate:       ev.rate,
			PaymentPct: pct,
			AtHour:     ev.hour,
			Cumulative: cumulative,
		}
	}

	return domain.FullLoopInfo{
		DurationHours: loopHours,
		Payments:      payments,
		NetPctPerLoop: cumulative,
	}
}

// gcd returns the greatest common divisor of a and b.
func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// lcm returns the least common multiple of a and b.
func lcm(a, b int) int {
	if a == 0 || b == 0 {
		return 0
	}
	return (a / gcd(a, b)) * b
}
