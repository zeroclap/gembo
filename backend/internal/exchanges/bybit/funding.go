package bybit

import (
	ccxt "github.com/ccxt/ccxt/go/v4"
)

// withReportedInterval returns fr with the funding interval Bybit reports on
// the ticker row itself, in fundingIntervalHour.
//
// CCXT instead derives Interval from its market cache, which it loads once and
// never refreshes. After Bybit changes a symbol's interval the cached one is
// wrong, and a symbol listed since then has none. So the row's value replaces
// CCXT's, and a row that reports none is unknown whatever the cache says: dated
// futures, which pay no funding, report an empty string.
func withReportedInterval(fr ccxt.FundingRate) ccxt.FundingRate {
	fr.Interval = nil
	info, _ := fr.Info.(map[string]any)
	if hours, _ := info["fundingIntervalHour"].(string); hours != "" {
		interval := hours + "h"
		fr.Interval = &interval
	}
	return fr
}
