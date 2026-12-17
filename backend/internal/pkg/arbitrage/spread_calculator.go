package arbitrage

import (
	"context"
	"log/slog"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// SpreadCalculator recomputes cross-exchange spread arbitrage opportunities
// from ticker data. It finds symbols traded on 2+ exchanges where the bid
// on one exchange exceeds the ask on another, indicating a price spread.
type SpreadCalculator struct {
	store    store.Store
	logger   *slog.Logger
	policy   domain.QualityPolicy
	identity IdentityRules
	reporter identityReporter
}

// NewSpreadCalculator creates a new spread arbitrage calculator.
func NewSpreadCalculator(st store.Store, logger *slog.Logger, opts ...Option) *SpreadCalculator {
	s := applyOptions(opts)
	return &SpreadCalculator{
		store:    st,
		logger:   logger,
		policy:   s.policy,
		identity: s.identity,
	}
}

// Policy returns the quote-quality thresholds the calculator judges inputs by.
func (c *SpreadCalculator) Policy() domain.QualityPolicy { return c.policy }

// NewPass starts counting what a run of Compute leaves out; Finish reports it.
func (c *SpreadCalculator) NewPass() *Pass { return &Pass{gate: newPairGate(c.identity)} }

// Finish logs what the pass left out, at most once a minute.
func (c *SpreadCalculator) Finish(p *Pass, now time.Time) {
	if p != nil {
		c.reporter.report(p.gate, c.logger, "spread", now)
	}
}

// Audit logs the tickers that Compute cannot use, as a recompute always did. See
// Calculator.Audit.
func (c *SpreadCalculator) Audit(in *Inputs, now time.Time) {
	for _, id := range in.ids {
		v := in.venues[id]
		tickers := make([]domain.Ticker, 0, len(v.tickers))
		for _, t := range v.tickers {
			tickers = append(tickers, t)
		}
		usableTickers(c.logger, id, tickers, now, c.policy)
	}
}

// Recompute loads all tickers and markets from the store, finds symbols on 2+
// exchanges, computes the price spread and fee-adjusted net spread, and writes
// results back to the store. It is Compute run over every symbol.
func (c *SpreadCalculator) Recompute(ctx context.Context, exchangeIDs []string) error {
	now := time.Now().UTC()

	in := NewInputs(exchangeIDs, c.policy)
	for _, eid := range exchangeIDs {
		tickers, err := c.store.ListTickers(ctx, eid)
		if err != nil {
			c.logger.Warn("spread: list tickers", "exchange", eid, "error", err)
			continue
		}
		markets, err := c.store.ListMarkets(ctx, eid)
		if err != nil {
			c.logger.Warn("spread: list markets", "exchange", eid, "error", err)
			continue
		}
		in.Replace(eid, markets, tickers, nil, now)
	}
	c.Audit(in, now)

	// A shared symbol is not a shared instrument: pair only verified contracts.
	pass := c.NewPass()
	for _, symbol := range in.Symbols() {
		for _, arb := range c.Compute(in, symbol, nil, now, pass) {
			if err := c.store.SetArbitrage(ctx, arb); err != nil {
				c.logger.Warn("spread: store arbitrage", "symbol", symbol, "error", err)
			}
		}
	}
	c.Finish(pass, now)

	return nil
}

// Compute works out the spread opportunities of one symbol at now: one for each
// pair of venues that has a usable ticker for it and whose contracts are verified
// to be the same instrument. Only the pairs with a venue in touched are worked out
// (nil: all). See Calculator.Compute.
func (c *SpreadCalculator) Compute(in *Inputs, symbol string, touched Venues, now time.Time, pass *Pass) []domain.Arbitrage {
	var buf [16]string
	eids := buf[:0]
	for _, id := range in.ids {
		if t, ok := in.venues[id].tickers[symbol]; ok && t.Usable(now, c.policy) {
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
			arb := c.computeSpreadPair(symbol, exA, exB, dataA, dataB, now)
			if arb == nil {
				continue
			}
			if err := arb.Identify(); err != nil {
				c.logger.Warn("spread: identify arbitrage", "symbol", symbol, "error", err)
				continue
			}
			out = append(out, *arb)
		}
	}
	return out
}

// computeSpreadPair computes the spread opportunity between two exchanges for a
// symbol. The buy side is the exchange with the lower ask, the sell side has the
// higher bid. Returns nil if data is insufficient or prices are invalid.
func (c *SpreadCalculator) computeSpreadPair(
	symbol, exA, exB string,
	dataA, dataB *exchangeData,
	now time.Time,
) *domain.Arbitrage {
	tA, okA := dataA.tickers[symbol]
	tB, okB := dataB.tickers[symbol]
	if !okA || !okB || !tA.Usable(now, c.policy) || !tB.Usable(now, c.policy) {
		return nil
	}

	// Need valid bid/ask on both sides.
	if tA.Ask.IsZero() || tA.Bid.IsZero() || tB.Ask.IsZero() || tB.Bid.IsZero() {
		return nil
	}

	// Determine buy/sell direction: buy where ask is lower, sell where bid is higher.
	// Direction 1: buy on A (ask_A), sell on B (bid_B).
	// Direction 2: buy on B (ask_B), sell on A (bid_A).
	// Pick the direction with the larger positive spread.
	spreadAB := tB.Bid.Sub(tA.Ask) // buy A, sell B
	spreadBA := tA.Bid.Sub(tB.Ask) // buy B, sell A

	var buyExID, sellExID string
	var buyAsk, sellBid decimal.Decimal
	var buyVolume, sellVolume decimal.Decimal
	var buyData, sellData *exchangeData
	var buyQuote, sellQuote domain.QuoteTimes
	var buyTicker, sellTicker domain.Ticker

	if spreadAB.GreaterThanOrEqual(spreadBA) {
		buyExID, sellExID = exA, exB
		buyAsk, sellBid = tA.Ask, tB.Bid
		buyVolume, sellVolume = tA.Volume24h, tB.Volume24h
		buyData, sellData = dataA, dataB
		buyQuote, sellQuote = domain.QuoteTimesOf(tA), domain.QuoteTimesOf(tB)
		buyTicker, sellTicker = tA, tB
	} else {
		buyExID, sellExID = exB, exA
		buyAsk, sellBid = tB.Ask, tA.Bid
		buyVolume, sellVolume = tB.Volume24h, tA.Volume24h
		buyData, sellData = dataB, dataA
		buyQuote, sellQuote = domain.QuoteTimesOf(tB), domain.QuoteTimesOf(tA)
		buyTicker, sellTicker = tB, tA
	}

	spreadAbs := sellBid.Sub(buyAsk)
	midPrice := buyAsk.Add(sellBid).Div(dec2)
	if midPrice.IsZero() {
		return nil
	}

	spreadPct := spreadAbs.Div(midPrice).Mul(dec100)

	// Fee calculation: need market fees from both sides.
	buyFees, okBF := getMarketFees(buyData, symbol)
	sellFees, okSF := getMarketFees(sellData, symbol)
	if !okBF || !okSF {
		return nil
	}

	// Round-trip fees: taker on buy + taker on sell for open, same for close.
	buyTakerPct := buyFees.Taker.Mul(dec100)
	sellTakerPct := sellFees.Taker.Mul(dec100)
	openFeesPct := buyTakerPct.Add(sellTakerPct)
	closeFeesPct := buyTakerPct.Add(sellTakerPct)
	roundTripFeesPct := openFeesPct.Add(closeFeesPct)

	netSpreadPct := spreadPct.Sub(roundTripFeesPct)

	// What closing now would cost, at the same two quotes (issue #236): selling
	// the buy venue's contract at its bid and buying back the sell venue's at its
	// ask, as a spread position's exit is measured.
	exitSpreadPct := domain.ExitSpreadOf(buyTicker.Bid, sellTicker.Ask)

	// The buy exchange is the long leg.
	entryTop, exitTop := topOfBook(buyTicker, sellTicker)

	return &domain.Arbitrage{
		Type:      domain.ArbitrageTypeSpread,
		Symbol:    symbol,
		ExchangeA: exA,
		ExchangeB: exB,
		Spread: &domain.SpreadArbitrage{
			BuyExchangeID:  buyExID,
			SellExchangeID: sellExID,
			BuyAsk:         buyAsk,
			SellBid:        sellBid,
			BuyBid:         buyTicker.Bid,
			SellAsk:        sellTicker.Ask,
			BuyQuote:       buyQuote,
			SellQuote:      sellQuote,
			MidPrice:       midPrice,
			SpreadPct:      spreadPct,
			SpreadAbs:      spreadAbs,

			ExitSpreadPct:    exitSpreadPct,
			BookRoundTripPct: domain.BookRoundTrip(spreadPct, exitSpreadPct),

			EntryTopUSD:   entryTop,
			ExitTopUSD:    exitTop,
			BuyVolume24h:  buyVolume,
			SellVolume24h: sellVolume,
			Fees: domain.SpreadArbitrageFees{
				BuyTakerFeePct:   buyTakerPct,
				SellTakerFeePct:  sellTakerPct,
				OpenFeesPct:      openFeesPct,
				CloseFeesPct:     closeFeesPct,
				RoundTripFeesPct: roundTripFeesPct,
			},
			NetSpreadPct: netSpreadPct,
		},
		UpdatedAt: now,
	}
}
