package domain

import (
	"time"

	"github.com/shopspring/decimal"
)

// MarketType describes the kind of instrument.
type MarketType string

const (
	MarketTypeSpot      MarketType = "spot"
	MarketTypePerpetual MarketType = "perpetual"
	MarketTypeFutures   MarketType = "futures"
)

// AssetClass says what kind of asset a contract tracks, as the venue itself
// reports it. Two contracts that share a ticker are only the same instrument if
// they share a class: "ON" is On Semiconductor stock on Bybit and OKX and the
// Orochi Network coin on Binance and Gate.
//
// The class is a necessary condition for pairing venues, not a sufficient one:
// it separates a stock from a coin but not two coins with the same ticker.
type AssetClass string

const (
	// AssetClassUnknown means the venue did not report a class, or reported a
	// value Gembo does not know. It is never treated as crypto: Bybit and Gate
	// mark crypto with an empty string, so an absent field must not read as one.
	AssetClassUnknown AssetClass = ""
	// AssetClassCrypto is a coin or token, or an index of them.
	AssetClassCrypto AssetClass = "crypto"
	// AssetClassTradFi is a stock, ETF, commodity, index or currency from
	// traditional finance.
	AssetClassTradFi AssetClass = "tradfi"
)

// Known reports whether the venue's class could be determined.
func (c AssetClass) Known() bool { return c == AssetClassCrypto || c == AssetClassTradFi }

// TradingStatus says whether a contract is an ordinary, trading one, as the
// venue itself reports it (issue #50). CCXT's Active flag is not that: it is set
// from the trading status alone, so it is true for a pre-market contract on
// Binance, Gate and OKX, and a settling or delisting contract is not always
// marked on it either.
//
// Only TradingStatusTrading is usable. A pre-market contract is live on its
// venue but has no spot or index price behind it, and the same ticker can be a
// different instrument on each venue, so it is kept out of opportunities until a
// pre-market pair can be verified (issues #29 and #50).
type TradingStatus string

const (
	// TradingStatusUnknown means the venue did not report a state, or reported a
	// value Gembo does not know. It is never treated as trading: the zero value
	// of a market stored before the field existed must not read as tradable.
	TradingStatusUnknown TradingStatus = ""
	// TradingStatusTrading is a contract the venue lists as trading and does not
	// mark as pre-market.
	TradingStatusTrading TradingStatus = "trading"
	// TradingStatusPreMarket is a contract the venue marks as pre-market or
	// pre-launch. It may already accept orders.
	TradingStatusPreMarket TradingStatus = "pre_market"
	// TradingStatusNotTrading is a contract the venue does not list as trading:
	// settling, delivering, delisting, suspended or not yet open.
	TradingStatusNotTrading TradingStatus = "not_trading"
)

// Known reports whether the venue's state could be determined.
func (s TradingStatus) Known() bool {
	return s == TradingStatusTrading || s == TradingStatusPreMarket || s == TradingStatusNotTrading
}

// Market represents a tradable instrument on an exchange.
type Market struct {
	ExchangeID  string     `json:"exchange_id"`  // e.g. "bybit"
	Symbol      string     `json:"symbol"`       // normalized, e.g. "BTC/USDT:USDT"
	BaseAsset   string     `json:"base_asset"`   // e.g. "BTC"
	QuoteAsset  string     `json:"quote_asset"`  // e.g. "USDT"
	SettleAsset string     `json:"settle_asset"` // e.g. "USDT" (derivatives only)
	MarketType  MarketType `json:"market_type"`  // spot | perpetual | futures
	Active      bool       `json:"active"`

	// State as the venue reports it, from the venue's own status and pre-market
	// fields, not from Active (see TradingStatus).
	TradingStatus TradingStatus `json:"trading_status"` // trading | pre_market | not_trading | "" (unknown)
	NativeStatus  string        `json:"native_status"`  // the venue's own status value, e.g. "TRADING", "SETTLING", "PreLaunch"; "" if none

	// Identity as the venue reports it. The normalized Symbol is built from the
	// ticker alone, so it cannot tell two assets with the same ticker apart.
	NativeID   string     `json:"native_id"`   // the venue's own instrument id, e.g. "ONUSDT", "ON_USDT", "ON-USDT-SWAP"
	BaseID     string     `json:"base_id"`     // the venue's own base-asset id; equal ids do not make equal assets
	AssetClass AssetClass `json:"asset_class"` // crypto | tradfi | "" (unknown)
	// ListedAt is when the venue listed the contract. Zero means unknown. It is
	// a signal, not proof: real pairs list months or years apart.
	ListedAt time.Time `json:"listed_at"`

	// Trading fees as reported by the exchange (ratios, e.g. 0.00055 = 0.055%).
	TakerFee decimal.Decimal `json:"taker_fee"`
	MakerFee decimal.Decimal `json:"maker_fee"`

	// ContractSize is how much of the underlying one contract stands for: base
	// units for linear contracts (1 on Binance and Bybit, 0.01 for BTC on OKX),
	// quote units for inverse ones (e.g. 100 USD per contract). It is not the
	// smallest order, which can be a fraction of a contract (see AmountStep).
	// Zero means "unknown / not reported".
	ContractSize decimal.Decimal `json:"contract_size"`

	// Trading limits as reported by exchange market metadata.
	// Zero means "unknown / not reported".
	MinAmount   decimal.Decimal `json:"min_amount"`   // minimum contracts/amount
	AmountStep  decimal.Decimal `json:"amount_step"`  // order amount increment, in contracts for derivatives
	MinCost     decimal.Decimal `json:"min_cost"`     // generic minimum cost/notional
	MinNotional decimal.Decimal `json:"min_notional"` // explicit notional floor when available

	UpdatedAt time.Time `json:"updated_at"`
}

// MarketFilter defines criteria for including markets. Empty slices mean "no filter" (include all).
type MarketFilter struct {
	QuoteAssets  []string     // e.g. ["USDT"] — only include markets with these quote assets
	SettleAssets []string     // e.g. ["USDT"] — only include markets settled in these assets
	MarketTypes  []MarketType // e.g. ["perpetual"] — only include these market types
}

// IsEmpty returns true if the filter has no constraints.
func (f MarketFilter) IsEmpty() bool {
	return len(f.QuoteAssets) == 0 && len(f.SettleAssets) == 0 && len(f.MarketTypes) == 0
}

// Match returns true if the market passes all filter criteria.
func (f MarketFilter) Match(m Market) bool {
	if len(f.QuoteAssets) > 0 && !containsStr(f.QuoteAssets, m.QuoteAsset) {
		return false
	}
	if len(f.SettleAssets) > 0 && !containsStr(f.SettleAssets, m.SettleAsset) {
		return false
	}
	if len(f.MarketTypes) > 0 && !containsMT(f.MarketTypes, m.MarketType) {
		return false
	}
	return true
}

// FilterMarkets returns only the markets that pass the filter.
// If the filter is empty, all markets are returned unchanged.
func FilterMarkets(markets []Market, f MarketFilter) []Market {
	if f.IsEmpty() {
		return markets
	}
	filtered := make([]Market, 0, len(markets))
	for _, m := range markets {
		if f.Match(m) {
			filtered = append(filtered, m)
		}
	}
	return filtered
}

func containsStr(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

func containsMT(ts []MarketType, t MarketType) bool {
	for _, v := range ts {
		if v == t {
			return true
		}
	}
	return false
}
