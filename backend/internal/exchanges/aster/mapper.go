package aster

import (
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// mapMarket converts a CCXT MarketInterface to a domain.Market.
func mapMarket(m ccxt.MarketInterface, updatedAt time.Time) domain.Market {
	return ccxtutil.MapMarket(m, exchangeID, updatedAt)
}

// mapTicker converts a CCXT Ticker to a domain.Ticker.
func mapTicker(t ccxt.Ticker, updatedAt time.Time) domain.Ticker {
	return ccxtutil.MapTicker(t, exchangeID, updatedAt)
}

// mapFundingRate converts a CCXT FundingRate to a domain.FundingRate. CCXT's
// Aster parser states the next settlement as NextFundingTimestamp, which
// ccxtutil.MapFundingRate reads when FundingTimestamp is empty.
func mapFundingRate(fr ccxt.FundingRate, updatedAt time.Time) domain.FundingRate {
	return ccxtutil.MapFundingRate(fr, exchangeID, updatedAt)
}

// mapBidAsk converts a book from the stream into a partial domain.Ticker holding
// only the bid and ask, their sizes and symbol metadata. contractSize is the
// market's, zero when it is not known.
func mapBidAsk(t ccxt.Ticker, updatedAt time.Time, contractSize decimal.Decimal) domain.Ticker {
	dt := ccxtutil.MapBidAsk(t, exchangeID, updatedAt)
	ccxtutil.SetTopOfBook(&dt, t, contractSize)
	return dt
}

// applyTickerUpdate merges a price update into in-memory state.
func applyTickerUpdate(state map[string]*domain.Ticker, t domain.Ticker) *domain.Ticker {
	return ccxtutil.ApplyTickerUpdate(state, t)
}

// applyBidAskUpdate merges a book update into in-memory state.
func applyBidAskUpdate(state map[string]*domain.Ticker, t domain.Ticker) *domain.Ticker {
	return ccxtutil.ApplyBidAskUpdate(state, t)
}

// withReportedInterval returns fr with the funding interval Aster reports for its
// symbol in intervals (the fundingInfo response of FetchFundingIntervals), when fr
// has none of its own.
//
// The premium-index rows that FetchFundingRates returns never carry an interval:
// of 771 rows read on 2026-12-18, none did, while fundingInfo states 1, 2, 4 or 8
// hours for each. It never guesses: a symbol that fundingInfo does not list, or
// lists with an empty interval, stays unknown, and nothing downstream may
// normalize it.
func withReportedInterval(fr ccxt.FundingRate, intervals map[string]ccxt.FundingRate) ccxt.FundingRate {
	if fr.Interval != nil || fr.Symbol == nil {
		return fr
	}
	if i, ok := intervals[*fr.Symbol]; ok && i.Interval != nil && *i.Interval != "" {
		fr.Interval = i.Interval
	}
	return fr
}
