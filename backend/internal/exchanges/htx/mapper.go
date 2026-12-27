package htx

import (
	"fmt"
	"strconv"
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

// mapPrice converts a ticker of the price list to a domain.Ticker with no bid or
// ask. The list has them, but the stream's are newer.
func mapPrice(t ccxt.Ticker, updatedAt time.Time) domain.Ticker {
	t.Bid, t.Ask, t.BidVolume, t.AskVolume = nil, nil, nil, nil
	return ccxtutil.MapTicker(t, exchangeID, updatedAt)
}

// mapBidAsk converts an update of the book stream into a partial domain.Ticker
// holding the best bid and ask, their sizes and the venue's time. contractSize
// is the market's, zero when it is not known.
func mapBidAsk(t ccxt.Ticker, updatedAt time.Time, contractSize decimal.Decimal) domain.Ticker {
	dt := ccxtutil.MapBidAsk(t, exchangeID, updatedAt)
	ccxtutil.SetTopOfBook(&dt, t, contractSize)
	return dt
}

// mapFundingRate converts a CCXT FundingRate to a domain.FundingRate.
func mapFundingRate(fr ccxt.FundingRate, updatedAt time.Time) domain.FundingRate {
	return ccxtutil.MapFundingRate(fr, exchangeID, updatedAt)
}

// hasFunding reports whether m is a USDT perpetual that trades.
func hasFunding(m ccxt.MarketInterface) bool {
	return ccxtutil.DerefBool(m.Active) && ccxtutil.DerefBool(m.Swap) && ccxtutil.DerefBool(m.Linear) &&
		ccxtutil.DerefString(m.Settle) == "USDT"
}

// withInterval gives fr the funding interval its contract m states
// (settlement_period, in hours) where the reply does not tell it, which is when
// it names no settlement after the next. What m does not state stays unknown.
func withInterval(fr ccxt.FundingRate, m ccxt.MarketInterface) ccxt.FundingRate {
	if ccxtutil.IntervalFromString(fr.Interval) > 0 {
		return fr
	}
	info, _ := m.Info.(map[string]any)
	hours, err := strconv.Atoi(text(info["settlement_period"]))
	if err != nil || hours <= 0 {
		return fr
	}
	interval := strconv.Itoa(hours) + "h"
	fr.Interval = &interval
	return fr
}

// text is a value of a reply as the venue wrote it, "" for none.
func text(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case *string:
		return ccxtutil.DerefString(v)
	default:
		return fmt.Sprint(v)
	}
}
