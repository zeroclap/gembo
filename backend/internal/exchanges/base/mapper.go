package base

import (
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// MapPosition converts a CCXT Position to a base.ExchangePosition.
func MapPosition(p ccxt.Position) *ExchangePosition {
	return &ExchangePosition{
		Symbol:            ccxtutil.DerefString(p.Symbol),
		Side:              ccxtutil.NormalizePositionSide(ccxtutil.DerefString(p.Side)),
		Contracts:         ccxtutil.FloatToDecimal(p.Contracts),
		EntryPrice:        ccxtutil.FloatToDecimal(p.EntryPrice),
		MarkPrice:         ccxtutil.FloatToDecimal(p.MarkPrice),
		LiquidationPrice:  ccxtutil.FloatToDecimal(p.LiquidationPrice),
		UnrealizedPnL:     ccxtutil.FloatToDecimal(p.UnrealizedPnl),
		Leverage:          ccxtutil.FloatToDecimal(p.Leverage),
		MarginMode:        ccxtutil.DerefString(p.MarginMode),
		Notional:          ccxtutil.FloatToDecimal(p.Notional),
		InitialMargin:     ccxtutil.FloatToDecimal(p.InitialMargin),
		MaintenanceMargin: ccxtutil.FloatToDecimal(p.MaintenanceMargin),
		MarginRatio:       ccxtutil.FloatToDecimal(p.MarginRatio),
		Collateral:        ccxtutil.FloatToDecimal(p.Collateral),
		AdlQuantile:       ccxtutil.InfoAdlQuantile(p.Info),
	}
}

// MapBalances converts CCXT Balances to a slice of base.Balance.
func MapBalances(b ccxt.Balances) []Balance {
	var out []Balance
	for currency, bal := range b.Balances {
		out = append(out, Balance{
			Currency: currency,
			Free:     ccxtutil.FloatToDecimal(bal.Free),
			Used:     ccxtutil.FloatToDecimal(bal.Used),
			Total:    ccxtutil.FloatToDecimal(bal.Total),
		})
	}
	return out
}

// MapFundingHistory converts CCXT funding history rows to
// base.FundingHistoryEntry values. A row without an amount or a timestamp is not
// a payment that can be recorded and is dropped. The currency is CCXT's unified
// currency code ("code"), which is where its funding history parsers put it.
func MapFundingHistory(rows []ccxt.FundingHistory) []FundingHistoryEntry {
	out := make([]FundingHistoryEntry, 0, len(rows))
	for _, row := range rows {
		if row.Amount == nil || row.Timestamp == nil {
			continue
		}
		out = append(out, FundingHistoryEntry{
			ID:        ccxtutil.DerefString(row.Id),
			Symbol:    ccxtutil.DerefString(row.Symbol),
			Amount:    decimal.NewFromFloat(*row.Amount),
			Currency:  ccxtutil.DerefString(row.Code),
			Timestamp: time.UnixMilli(*row.Timestamp).UTC(),
		})
	}
	return out
}
