package kucoin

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

// mapTicker converts a ticker of the price list to a domain.Ticker. The list
// has no bid or ask.
func mapTicker(t ccxt.Ticker, updatedAt time.Time) domain.Ticker {
	return ccxtutil.MapTicker(t, exchangeID, updatedAt)
}

// mapFundingRate converts a CCXT FundingRate to a domain.FundingRate.
func mapFundingRate(fr ccxt.FundingRate, updatedAt time.Time) domain.FundingRate {
	return ccxtutil.MapFundingRate(fr, exchangeID, updatedAt)
}

// mapBidAsk converts an update of the book stream into a partial domain.Ticker
// holding the best bid and ask, their sizes and the venue's time. contractSize
// is the market's, zero when it is not known.
func mapBidAsk(t ccxt.Ticker, updatedAt time.Time, contractSize decimal.Decimal) domain.Ticker {
	dt := ccxtutil.MapBidAsk(t, exchangeID, updatedAt)
	ccxtutil.SetTopOfBook(&dt, t, contractSize)
	return dt
}
