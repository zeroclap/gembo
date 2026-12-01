package binance

import (
	ccxt "github.com/ccxt/ccxt/go/v4"
)

// withReportedInterval returns fr with the funding interval Binance reports for
// its symbol in intervals (the fundingInfo response of FetchFundingIntervals),
// when fr has none of its own.
//
// The premium-index rows that FetchFundingRates returns never carry an
// interval, so without this every row would map to IntervalHours 0 (unknown).
// It never guesses: a symbol that fundingInfo does not list, or lists with an
// empty interval, stays unknown, and nothing downstream may normalize it.
func withReportedInterval(fr ccxt.FundingRate, intervals map[string]ccxt.FundingRate) ccxt.FundingRate {
	if fr.Interval != nil || fr.Symbol == nil {
		return fr
	}
	if i, ok := intervals[*fr.Symbol]; ok && i.Interval != nil && *i.Interval != "" {
		fr.Interval = i.Interval
	}
	return fr
}
