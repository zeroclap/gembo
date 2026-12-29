package ccxtutil

import (
	"encoding/json"
	"fmt"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// ResolveMarketType maps CCXT market type fields to domain.MarketType.
func ResolveMarketType(m ccxt.MarketInterface) domain.MarketType {
	if m.Swap != nil && *m.Swap {
		return domain.MarketTypePerpetual
	}
	if m.Future != nil && *m.Future {
		return domain.MarketTypeFutures
	}
	return domain.MarketTypeSpot
}

// MapMarket converts a CCXT MarketInterface to a domain.Market.
//
// The CCXT class of every venue Gembo supports uses the TICK_SIZE precision
// mode, so precision.amount is the order amount increment itself, not a number
// of decimal places (internal/exchanges.TestVenuesReportAmountPrecisionAsStep).
// Bitget's is the exception to reading it: see amountStepOf.
//
// The symbol, base and quote are Gembo's, which on Hyperliquid are not CCXT's
// (see SharedSymbol).
func MapMarket(m ccxt.MarketInterface, exchangeID string, updatedAt time.Time) domain.Market {
	minNotional := decimalFromMarketNotional(m)
	tradingStatus, nativeStatus := TradingStatusOf(exchangeID, m)
	symbol, baseAsset, quoteAsset := sharedNames(exchangeID, m)
	return domain.Market{
		ExchangeID:    exchangeID,
		Symbol:        symbol,
		BaseAsset:     baseAsset,
		QuoteAsset:    quoteAsset,
		SettleAsset:   DerefString(m.Settle),
		MarketType:    ResolveMarketType(m),
		Active:        DerefBool(m.Active),
		TradingStatus: tradingStatus,
		NativeStatus:  nativeStatus,
		NativeID:      DerefString(m.Id),
		BaseID:        DerefString(m.BaseId),
		AssetClass:    AssetClassOf(exchangeID, m),
		ListedAt:      MillisToTime(m.Created),
		TakerFee:      FloatToDecimal(m.Taker),
		MakerFee:      FloatToDecimal(m.Maker),
		ContractSize:  FloatToDecimal(m.ContractSize),
		MinAmount:     minAmount(exchangeID, m),
		AmountStep:    amountStepOf(exchangeID, m),
		MinCost:       FloatToDecimal(m.Limits.Cost.Min),
		MinNotional:   minNotional,
		UpdatedAt:     updatedAt,
	}
}

// minAmount is the smallest order of m in contracts. For HTX's contracts CCXT
// states it in coins (the contract size, htx.go in 4.5.92) while everything else
// about the market is in contracts, so 100 DOGE read as 100 contracts of 100
// (issue #49). HTX's list states it in contracts (min_order_volume); where it
// does not, the smallest order is one step, since HTX takes whole contracts.
func minAmount(exchangeID string, m ccxt.MarketInterface) decimal.Decimal {
	if exchangeID == "htx" && DerefBool(m.Contract) {
		info, _ := m.Info.(map[string]any)
		if stated, err := decimalFromAny(info["min_order_volume"]); err == nil && stated.IsPositive() {
			return stated
		}
		return FloatToDecimal(m.Precision.Amount)
	}
	return FloatToDecimal(m.Limits.Amount.Min)
}

// volume24h is the base volume of a ticker, each trade counted once. HTX counts
// both the buyer's side and the seller's: its documentation says so, and on
// 2026-12-27 every one of 9,500 public trades and 2,200 one-minute candles held
// an even number of contracts, while half the sizes in its books were odd
// (issue #244).
func volume24h(exchangeID string, baseVolume *float64) decimal.Decimal {
	v := FloatToDecimal(baseVolume)
	if exchangeID == "htx" {
		return v.Div(decimal.NewFromInt(2))
	}
	return v
}

// amountStepOf is the order amount increment of m: precision.amount, except on
// Bitget. There it is sizeMultiplier, which every order amount must be a
// multiple of. CCXT 4.5.92 gives sizeMultiplier the number of decimals Bitget
// states in volumePlace without rescaling it, so "0.1" with "2" comes out as
// 0.01, ten times too fine. A sizeMultiplier that cannot be read leaves the
// step unknown, which refuses an order (internal/pkg/ordersize).
func amountStepOf(exchangeID string, m ccxt.MarketInterface) decimal.Decimal {
	if exchangeID != "bitget" {
		return FloatToDecimal(m.Precision.Amount)
	}
	info, _ := m.Info.(map[string]any)
	step, err := StatedNumber(info["sizeMultiplier"])
	if err != nil || !step.IsPositive() {
		return decimal.Zero
	}
	return step
}

func decimalFromMarketNotional(m ccxt.MarketInterface) decimal.Decimal {
	info, ok := m.Info.(map[string]any)
	if !ok {
		return decimal.Zero
	}

	// Binance/derivatives often expose this under "notional" filter.
	filters, ok := info["filters"]
	if !ok {
		return decimal.Zero
	}

	filterList, ok := filters.([]interface{})
	if !ok {
		return decimal.Zero
	}

	for _, f := range filterList {
		filterMap, ok := f.(map[string]interface{})
		if !ok {
			continue
		}
		filterType, _ := filterMap["filterType"].(string)
		if filterType != "MIN_NOTIONAL" && filterType != "NOTIONAL" {
			continue
		}

		if v, ok := filterMap["notional"]; ok {
			if d, err := decimalFromAny(v); err == nil {
				return d
			}
		}
		if v, ok := filterMap["minNotional"]; ok {
			if d, err := decimalFromAny(v); err == nil {
				return d
			}
		}
	}

	return decimal.Zero
}

func decimalFromAny(v interface{}) (decimal.Decimal, error) {
	switch val := v.(type) {
	case string:
		return decimal.NewFromString(val)
	case float64:
		return decimal.NewFromFloat(val), nil
	case float32:
		return decimal.NewFromFloat32(val), nil
	case int:
		return decimal.NewFromInt(int64(val)), nil
	case int64:
		return decimal.NewFromInt(val), nil
	case json.Number:
		return decimal.NewFromString(val.String())
	default:
		return decimal.Zero, fmt.Errorf("unsupported numeric type %T", v)
	}
}

// MapTicker converts a CCXT Ticker to a domain.Ticker.
func MapTicker(t ccxt.Ticker, exchangeID string, updatedAt time.Time) domain.Ticker {
	return domain.Ticker{
		ExchangeID: exchangeID,
		Symbol:     DerefString(t.Symbol),
		Price:      FloatToDecimal(t.Last),
		Bid:        FloatToDecimal(t.Bid),
		Ask:        FloatToDecimal(t.Ask),
		High24h:    FloatToDecimal(t.High),
		Low24h:     FloatToDecimal(t.Low),
		Volume24h:  volume24h(exchangeID, t.BaseVolume),
		Change24h:  change24hOf(exchangeID, t.Percentage),
		UpdatedAt:  updatedAt,
		SourceTime: MillisToTime(t.Timestamp),
		ReceivedAt: updatedAt,

		QuoteReceivedAt: updatedAt,
	}
}

// MapFundingRate converts a CCXT FundingRate to a domain.FundingRate. The time of
// the next settlement is FundingTimestamp, which every parser but one fills.
// CCXT's Aster parser states it as NextFundingTimestamp and leaves
// FundingTimestamp empty (checked against 4.5.92, issue #243), so a row with
// only that is read from it. Where both are filled FundingTimestamp is the one
// read: OKX's NextFundingTimestamp is the settlement after it.
func MapFundingRate(fr ccxt.FundingRate, exchangeID string, updatedAt time.Time) domain.FundingRate {
	settlement := fr.FundingTimestamp
	if settlement == nil {
		settlement = fr.NextFundingTimestamp
	}
	return domain.FundingRate{
		ExchangeID:          exchangeID,
		Symbol:              DerefString(fr.Symbol),
		Rate:                FloatToDecimal(fr.FundingRate),
		NextFundingTime:     TimestampToTime(settlement),
		IntervalHours:       IntervalFromString(fr.Interval),
		MarkPrice:           FloatToDecimal(fr.MarkPrice),
		IndexPrice:          FloatToDecimal(fr.IndexPrice),
		NextFundingRate:     FloatToDecimal(fr.NextFundingRate),
		PreviousFundingRate: FloatToDecimal(fr.PreviousFundingRate),
		InterestRate:        FloatToDecimal(fr.InterestRate),
		UpdatedAt:           updatedAt,
		SourceTime:          MillisToTime(fr.Timestamp),
		FetchedAt:           updatedAt,
	}
}

// MapBidAsk converts a CCXT Ticker from WatchBidsAsks into a partial
// domain.Ticker containing only the bid/ask fields and symbol metadata.
func MapBidAsk(t ccxt.Ticker, exchangeID string, updatedAt time.Time) domain.Ticker {
	return domain.Ticker{
		ExchangeID: exchangeID,
		Symbol:     DerefString(t.Symbol),
		Bid:        FloatToDecimal(t.Bid),
		Ask:        FloatToDecimal(t.Ask),
		UpdatedAt:  updatedAt,
		SourceTime: MillisToTime(t.Timestamp),
		ReceivedAt: updatedAt,

		QuoteReceivedAt: updatedAt,
	}
}

// MapOrder converts a CCXT Order to a domain.ExchangeOrder.
func MapOrder(o ccxt.Order, exchangeID string) *domain.ExchangeOrder {
	var rawResp json.RawMessage
	if o.Info != nil {
		if b, err := json.Marshal(o.Info); err == nil {
			rawResp = b
		}
	}

	return &domain.ExchangeOrder{
		ExchangeID:      exchangeID,
		ExchangeOrderID: DerefString(o.Id),
		ClientOrderID:   DerefString(o.ClientOrderId),
		Symbol:          DerefString(o.Symbol),
		Side:            NormalizeOrderSide(DerefString(o.Side)),
		RequestedQty:    FloatToDecimal(o.Amount),
		FilledQty:       FloatToDecimal(o.Filled),
		AveragePrice:    FloatToDecimal(o.Average),
		Cost:            FloatToDecimal(o.Cost),
		FeeCost:         FloatToDecimal(o.Fee.Cost),
		Status:          DerefString(o.Status),
		RawResponse:     rawResp,
	}
}
