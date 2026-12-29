package whitebit

import (
	"fmt"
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

// mapFundingRate converts a CCXT FundingRate to a domain.FundingRate.
func mapFundingRate(fr ccxt.FundingRate, updatedAt time.Time) domain.FundingRate {
	return ccxtutil.MapFundingRate(withStatedFields(fr), exchangeID, updatedAt)
}

// withStatedFields returns fr with what CCXT 4.5.92 leaves out of a row of the
// futures list, read from the row: the funding interval (funding_interval_minutes),
// and the mark and index prices, which CCXT looks for under keys the venue does
// not send (markPrice for mark_price). A field that is missing stays empty, and
// so does an interval that is no whole number of hours: nothing is guessed.
//
// The integration test records rows with these filled in, because the replay
// maps the recording with the shared mapper, which reads them from there.
func withStatedFields(fr ccxt.FundingRate) ccxt.FundingRate {
	info, _ := fr.Info.(map[string]any)
	if fr.Interval == nil {
		if minutes, err := ccxtutil.StatedNumber(info["funding_interval_minutes"]); err == nil {
			fr.Interval = hours(minutes)
		}
	}
	if fr.MarkPrice == nil {
		fr.MarkPrice = stated(info["mark_price"])
	}
	if fr.IndexPrice == nil {
		fr.IndexPrice = stated(info["index_price"])
	}
	return fr
}

// stated is a number of a raw reply as CCXT holds one, or nil if there is none.
func stated(v any) *float64 {
	d, err := ccxtutil.StatedNumber(v)
	if err != nil {
		return nil
	}
	f := d.InexactFloat64()
	return &f
}

// hours is minutes as CCXT writes an interval of hours, or nil if it is not a
// whole number of them. ccxtutil.IntervalFromString judges the range.
func hours(minutes decimal.Decimal) *string {
	n := minutes.DivRound(decimal.NewFromInt(60), 6)
	if !n.IsInteger() {
		return nil
	}
	s := fmt.Sprintf("%sh", n)
	return &s
}

// mapBidAsk converts a book from the stream into a partial domain.Ticker holding
// only the bid and ask, their sizes and symbol metadata. contractSize is the
// market's, zero when it is not known.
func mapBidAsk(t ccxt.Ticker, updatedAt time.Time, contractSize decimal.Decimal) domain.Ticker {
	dt := ccxtutil.MapBidAsk(t, exchangeID, updatedAt)
	ccxtutil.SetTopOfBook(&dt, t, contractSize)
	return dt
}
