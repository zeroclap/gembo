package hyperliquid

import (
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// mapMarket converts a CCXT MarketInterface to a domain.Market. CCXT's id is the
// contract's index in the venue's list; the native id is the coin's name, which
// is what the venue's requests and frames state.
func mapMarket(m ccxt.MarketInterface, updatedAt time.Time) domain.Market {
	market := ccxtutil.MapMarket(m, exchangeID, updatedAt)
	if coin := ccxtutil.DerefString(m.BaseName); coin != "" {
		market.NativeID = coin
	}
	return market
}

// mapTicker converts a CCXT Ticker to a domain.Ticker.
func mapTicker(t ccxt.Ticker, updatedAt time.Time) domain.Ticker {
	return ccxtutil.MapTicker(t, exchangeID, updatedAt)
}

// mapFundingRate converts a CCXT FundingRate to a domain.FundingRate.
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

// withSchedule returns fr with the interval and the next funding time that the
// venue states, in place of CCXT's, which are a fixed 1 h and the next full hour.
// What the venue does not state is unknown: nothing downstream may normalise a
// rate of unknown interval. A stated time that has passed is moved on by the
// venue's own interval.
func withSchedule(fr ccxt.FundingRate, s fundingSchedule, now time.Time) ccxt.FundingRate {
	fr.Interval = nil
	fr.FundingTimestamp, fr.FundingDatetime = nil, nil
	fr.NextFundingTimestamp, fr.NextFundingDatetime = nil, nil
	if s.IntervalHours <= 0 {
		return fr
	}
	interval := fmt.Sprintf("%dh", s.IntervalHours)
	fr.Interval = &interval
	if s.NextFundingTime <= 0 {
		return fr
	}
	next, step := s.NextFundingTime, (time.Duration(s.IntervalHours) * time.Hour).Milliseconds()
	if late := now.UnixMilli() - next; late >= 0 {
		next += (late/step + 1) * step
	}
	stamp := float64(next)
	fr.FundingTimestamp = &stamp
	return fr
}

// contractNamed is the market of the main dex's contract of a coin, whose CCXT
// currency is base, with its names alone.
func contractNamed(base, coin string) ccxt.MarketInterface {
	settle := settleCoin
	symbol := base + "/" + settle + ":" + settle
	return ccxt.MarketInterface{Symbol: &symbol, BaseCurrency: &base, BaseName: &coin, QuoteCurrency: &settle, Settle: &settle}
}
