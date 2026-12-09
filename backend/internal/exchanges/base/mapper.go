package base

import (
	"encoding/json"
	"errors"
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

// SinglePosition returns the open position among the entries a venue lists for
// one symbol, or nil if none is open. With nothing open a venue lists no entry
// or one of zero contracts. Two open entries are a long and a short side by
// side (hedge mode), which Gembo does not trade: that is an error, so that no
// caller acts on one leg and misses the other.
func SinglePosition(positions []ccxt.Position) (*ExchangePosition, error) {
	var open *ExchangePosition
	for _, p := range positions {
		ep := MapPosition(p)
		if ep.Contracts.IsZero() {
			continue
		}
		if open != nil {
			return nil, errors.New("more than one open position")
		}
		open = ep
	}
	return open, nil
}

// OpenPositions converts the positions a venue lists for the whole account to
// base.ExchangePosition values. A venue lists an entry of zero contracts for a
// symbol that was traded and is flat now, and for the empty side of a hedge-mode
// pair: those are not positions and are left out, so that an empty result means
// the account is flat. The order is the venue's.
func OpenPositions(positions []ccxt.Position) []ExchangePosition {
	out := make([]ExchangePosition, 0, len(positions))
	for _, p := range positions {
		if ep := MapPosition(p); !ep.Contracts.IsZero() {
			out = append(out, *ep)
		}
	}
	return out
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

// MapTrades converts the account's CCXT trades to base.Trade values. A row with
// no ID, price, amount or timestamp is not an execution that can be recorded and
// is dropped: the caller then finds that its order does not add up.
func MapTrades(rows []ccxt.Trade) []Trade {
	out := make([]Trade, 0, len(rows))
	for _, row := range rows {
		id := ccxtutil.DerefString(row.Id)
		if id == "" || row.Price == nil || row.Amount == nil || row.Timestamp == nil {
			continue
		}
		var raw json.RawMessage
		if row.Info != nil {
			if b, err := json.Marshal(row.Info); err == nil {
				raw = b
			}
		}
		out = append(out, Trade{
			ID:          id,
			OrderID:     ccxtutil.DerefString(row.Order),
			Symbol:      ccxtutil.DerefString(row.Symbol),
			Side:        ccxtutil.NormalizeOrderSide(ccxtutil.DerefString(row.Side)),
			Price:       ccxtutil.FloatToDecimal(row.Price),
			Amount:      ccxtutil.FloatToDecimal(row.Amount),
			FeeCost:     ccxtutil.FloatToDecimal(row.Fee.Cost),
			FeeCurrency: ccxtutil.DerefString(row.Fee.Currency),
			Liquidity:   ccxtutil.DerefString(row.TakerOrMaker),
			Timestamp:   time.UnixMilli(*row.Timestamp).UTC(),
			Raw:         raw,
		})
	}
	return out
}

// MyTradesOptions are the CCXT options of a TradeQuery. orderParam is what the
// venue calls an order ID.
func MyTradesOptions(q TradeQuery, orderParam string, limit int64) []ccxt.FetchMyTradesOptions {
	opts := []ccxt.FetchMyTradesOptions{
		ccxt.WithFetchMyTradesSymbol(q.Symbol),
		ccxt.WithFetchMyTradesLimit(limit),
	}
	if !q.Since.IsZero() {
		opts = append(opts, ccxt.WithFetchMyTradesSince(q.Since.UnixMilli()))
	}
	if q.OrderID != "" {
		opts = append(opts, ccxt.WithFetchMyTradesParams(map[string]any{orderParam: q.OrderID}))
	}
	return opts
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
