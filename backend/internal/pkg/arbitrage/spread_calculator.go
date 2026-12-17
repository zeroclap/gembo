package arbitrage

import (
	"context"
	"log/slog"
	"sort"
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

// Recompute loads all tickers and markets from the store, finds symbols on 2+
// exchanges, computes the price spread and fee-adjusted net spread, and writes
// results back to the store.
func (c *SpreadCalculator) Recompute(ctx context.Context, exchangeIDs []string) error {
	now := time.Now().UTC()

	// Load tickers and markets per exchange.
	data := make(map[string]*exchangeData, len(exchangeIDs))
	for _, eid := range exchangeIDs {
		ed := &exchangeData{
			funding: make(map[string]domain.FundingRate),
			tickers: make(map[string]domain.Ticker),
			markets: make(map[string]domain.Market),
		}

		tickers, err := c.store.ListTickers(ctx, eid)
		if err != nil {
			c.logger.Warn("spread: list tickers", "exchange", eid, "error", err)
			continue
		}
		for _, t := range usableTickers(c.logger, eid, tickers, now, c.policy) {
			ed.tickers[t.Symbol] = t
		}

		markets, err := c.store.ListMarkets(ctx, eid)
		if err != nil {
			c.logger.Warn("spread: list markets", "exchange", eid, "error", err)
			continue
		}
		for _, m := range markets {
			ed.markets[m.Symbol] = m
		}

		data[eid] = ed
	}

	// Collect all symbols that appear on at least 2 exchanges (by ticker).
	symbolExchanges := make(map[string][]string)
	for eid, ed := range data {
		for sym := range ed.tickers {
			symbolExchanges[sym] = append(symbolExchanges[sym], eid)
		}
	}

	// A shared symbol is not a shared instrument: pair only verified contracts.
	gate := newPairGate(c.identity)

	for sym, eids := range symbolExchanges {
		if len(eids) < 2 {
			continue
		}
		sort.Strings(eids)

		for i := 0; i < len(eids); i++ {
			for j := i + 1; j < len(eids); j++ {
				exA, exB := eids[i], eids[j]
				if !gate.allow(sym, exA, exB, data[exA], data[exB]) {
					continue
				}
				arb := c.computeSpreadPair(sym, exA, exB, data[exA], data[exB], now)
				if arb == nil {
					continue
				}
				if err := arb.Identify(); err != nil {
					c.logger.Warn("spread: identify arbitrage", "symbol", sym, "error", err)
					continue
				}
				if err := c.store.SetArbitrage(ctx, *arb); err != nil {
					c.logger.Warn("spread: store arbitrage",
						"symbol", sym, "error", err)
				}
			}
		}
	}
	c.reporter.report(gate, c.logger, "spread", now)

	return nil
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
	if !okA || !okB {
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
