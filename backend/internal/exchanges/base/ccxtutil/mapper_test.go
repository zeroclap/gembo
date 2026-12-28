package ccxtutil

import (
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"
	"github.com/zeroclap/gembo/internal/domain"
)

func TestResolveMarketType(t *testing.T) {
	tests := []struct {
		name   string
		swap   *bool
		future *bool
		want   domain.MarketType
	}{
		{"swap", ptrBool(true), ptrBool(false), domain.MarketTypePerpetual},
		{"future", ptrBool(false), ptrBool(true), domain.MarketTypeFutures},
		{"spot", ptrBool(false), ptrBool(false), domain.MarketTypeSpot},
		{"nil", nil, nil, domain.MarketTypeSpot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := ccxt.MarketInterface{Swap: tt.swap, Future: tt.future}
			got := ResolveMarketType(m)
			if got != tt.want {
				t.Errorf("ResolveMarketType() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMapMarket(t *testing.T) {
	now := time.Now().UTC()
	m := ccxt.MarketInterface{
		Symbol:        ptrString("BTC/USDT:USDT"),
		BaseCurrency:  ptrString("BTC"),
		QuoteCurrency: ptrString("USDT"),
		Settle:        ptrString("USDT"),
		Active:        ptrBool(true),
		Swap:          ptrBool(true),
		Future:        ptrBool(false),
		Taker:         ptrFloat(0.0004),
		Maker:         ptrFloat(0.0002),
		Precision:     ccxt.Precision{Amount: ptrFloat(0.001), Price: ptrFloat(0.1)},
		Limits: ccxt.Limits{
			Amount: ccxt.MinMax{Min: ptrFloat(1)},
			Cost:   ccxt.MinMax{Min: ptrFloat(5)},
		},
		Info: map[string]interface{}{
			"filters": []interface{}{
				map[string]interface{}{
					"filterType":  "MIN_NOTIONAL",
					"minNotional": "5",
				},
			},
		},
	}

	dm := MapMarket(m, "testexch", now)

	if dm.ExchangeID != "testexch" {
		t.Errorf("ExchangeID = %q, want %q", dm.ExchangeID, "testexch")
	}
	if dm.Symbol != "BTC/USDT:USDT" {
		t.Errorf("Symbol = %q, want %q", dm.Symbol, "BTC/USDT:USDT")
	}
	if dm.BaseAsset != "BTC" {
		t.Errorf("BaseAsset = %q, want %q", dm.BaseAsset, "BTC")
	}
	if dm.QuoteAsset != "USDT" {
		t.Errorf("QuoteAsset = %q, want %q", dm.QuoteAsset, "USDT")
	}
	if dm.MarketType != domain.MarketTypePerpetual {
		t.Errorf("MarketType = %q, want %q", dm.MarketType, domain.MarketTypePerpetual)
	}
	if !dm.Active {
		t.Error("Active = false, want true")
	}
	if !dm.TakerFee.Equal(decimal.NewFromFloat(0.0004)) {
		t.Errorf("TakerFee = %s, want 0.0004", dm.TakerFee)
	}
	if !dm.MinAmount.Equal(decimal.NewFromInt(1)) {
		t.Errorf("MinAmount = %s, want 1", dm.MinAmount)
	}
	if dm.AmountStep.String() != "0.001" {
		t.Errorf("AmountStep = %s, want 0.001", dm.AmountStep)
	}
	if !dm.MinCost.Equal(decimal.NewFromInt(5)) {
		t.Errorf("MinCost = %s, want 5", dm.MinCost)
	}
	if !dm.MinNotional.Equal(decimal.NewFromInt(5)) {
		t.Errorf("MinNotional = %s, want 5", dm.MinNotional)
	}
}

// The venue's own ids and listing time are kept: the normalized symbol is built
// from the ticker alone and cannot tell two assets that share one apart.
func TestMapMarket_KeepsVenueIdentity(t *testing.T) {
	listed := time.Date(2026, 7, 21, 8, 0, 0, 0, time.UTC)
	created := listed.UnixMilli()
	m := ccxt.MarketInterface{
		Symbol:       ptrString("ON/USDT:USDT"),
		Id:           ptrString("ONUSDT"),
		BaseId:       ptrString("ON"),
		BaseCurrency: ptrString("ON"),
		Created:      &created,
		Info:         map[string]any{"symbolType": "stock", "status": "Trading", "isPreListing": false},
	}

	dm := MapMarket(m, "bybit", time.Now().UTC())

	if dm.NativeID != "ONUSDT" {
		t.Errorf("NativeID = %q, want ONUSDT", dm.NativeID)
	}
	if dm.BaseID != "ON" {
		t.Errorf("BaseID = %q, want ON", dm.BaseID)
	}
	if dm.AssetClass != domain.AssetClassTradFi {
		t.Errorf("AssetClass = %q, want %q", dm.AssetClass, domain.AssetClassTradFi)
	}
	if dm.TradingStatus != domain.TradingStatusTrading || dm.NativeStatus != "Trading" {
		t.Errorf("TradingStatus = %q, NativeStatus = %q, want trading, Trading", dm.TradingStatus, dm.NativeStatus)
	}
	if !dm.ListedAt.Equal(listed) {
		t.Errorf("ListedAt = %s, want %s", dm.ListedAt, listed)
	}
}

// Bitget's step is sizeMultiplier, not the precision CCXT works out from it;
// a step that cannot be read is unknown, never CCXT's.
func TestMapMarket_BitgetStepIsSizeMultiplier(t *testing.T) {
	precision := 0.01
	for name, tt := range map[string]struct {
		info map[string]any
		want string
	}{
		"as stated":    {map[string]any{"sizeMultiplier": "0.1"}, "0.1"},
		"whole":        {map[string]any{"sizeMultiplier": "10"}, "10"},
		"missing":      {map[string]any{}, "0"},
		"not a number": {map[string]any{"sizeMultiplier": ""}, "0"},
		"zero":         {map[string]any{"sizeMultiplier": "0"}, "0"},
		"negative":     {map[string]any{"sizeMultiplier": "-1"}, "0"},
	} {
		m := ccxt.MarketInterface{Info: tt.info}
		m.Precision.Amount = &precision
		if got := MapMarket(m, "bitget", time.Now()).AmountStep.String(); got != tt.want {
			t.Errorf("%s: amount step %s, want %s", name, got, tt.want)
		}
	}
}

func TestMapMarket_NilFields(t *testing.T) {
	now := time.Now().UTC()
	dm := MapMarket(ccxt.MarketInterface{}, "testexch", now)

	if dm.Symbol != "" {
		t.Errorf("Symbol = %q, want empty", dm.Symbol)
	}
	if dm.MarketType != domain.MarketTypeSpot {
		t.Errorf("MarketType = %q, want %q", dm.MarketType, domain.MarketTypeSpot)
	}
	if !dm.AmountStep.IsZero() {
		t.Errorf("AmountStep = %s, want 0 (unknown)", dm.AmountStep)
	}
	if dm.NativeID != "" || dm.BaseID != "" || !dm.ListedAt.IsZero() {
		t.Errorf("identity = %q, %q, %s, want all unknown", dm.NativeID, dm.BaseID, dm.ListedAt)
	}
	if dm.AssetClass != domain.AssetClassUnknown {
		t.Errorf("AssetClass = %q, want unknown", dm.AssetClass)
	}
	if dm.TradingStatus != domain.TradingStatusUnknown || dm.NativeStatus != "" {
		t.Errorf("TradingStatus = %q, NativeStatus = %q, want unknown and empty", dm.TradingStatus, dm.NativeStatus)
	}
}

func TestMapTicker(t *testing.T) {
	now := time.Now().UTC()
	tk := ccxt.Ticker{
		Symbol:     ptrString("ETH/USDT:USDT"),
		Last:       ptrFloat(3500.50),
		Bid:        ptrFloat(3500.00),
		Ask:        ptrFloat(3501.00),
		High:       ptrFloat(3600.00),
		Low:        ptrFloat(3400.00),
		BaseVolume: ptrFloat(12345.67),
		Percentage: ptrFloat(2.5),
	}

	dt := MapTicker(tk, "testexch", now)

	if dt.ExchangeID != "testexch" {
		t.Errorf("ExchangeID = %q, want %q", dt.ExchangeID, "testexch")
	}
	if dt.Symbol != "ETH/USDT:USDT" {
		t.Errorf("Symbol = %q, want %q", dt.Symbol, "ETH/USDT:USDT")
	}
	if !dt.Price.Equal(decimal.NewFromFloat(3500.50)) {
		t.Errorf("Price = %s, want 3500.50", dt.Price)
	}
	if !dt.Volume24h.Equal(decimal.NewFromFloat(12345.67)) {
		t.Errorf("Volume24h = %s, want 12345.67", dt.Volume24h)
	}
}

func TestMapFundingRate(t *testing.T) {
	now := time.Now().UTC()
	ts := float64(1700000000000)
	fr := ccxt.FundingRate{
		Symbol:           ptrString("BTC/USDT:USDT"),
		FundingRate:      ptrFloat(0.0001),
		FundingTimestamp: &ts,
		Interval:         ptrString("8h"),
		MarkPrice:        ptrFloat(42000.0),
		IndexPrice:       ptrFloat(41999.0),
	}

	dfr := MapFundingRate(fr, "testexch", now)

	if dfr.ExchangeID != "testexch" {
		t.Errorf("ExchangeID = %q, want %q", dfr.ExchangeID, "testexch")
	}
	if !dfr.Rate.Equal(decimal.NewFromFloat(0.0001)) {
		t.Errorf("Rate = %s, want 0.0001", dfr.Rate)
	}
	if dfr.IntervalHours != 8 {
		t.Errorf("IntervalHours = %d, want 8", dfr.IntervalHours)
	}
	if dfr.NextFundingTime.IsZero() {
		t.Error("NextFundingTime is zero, want non-zero")
	}
}

// The next settlement is FundingTimestamp, and for a parser that states only
// NextFundingTimestamp (CCXT's Aster) that one. Where both are stated, the first
// is read: OKX's second is the settlement after it.
func TestMapFundingRate_PaymentTime(t *testing.T) {
	at := func(ms float64) *float64 { return &ms }
	for name, tc := range map[string]struct {
		funding, next *float64
		want          time.Time
	}{
		"funding timestamp":             {at(1_797_609_600_000), nil, time.UnixMilli(1_797_609_600_000).UTC()},
		"only the next":                 {nil, at(1_797_638_400_000), time.UnixMilli(1_797_638_400_000).UTC()},
		"both: the funding one is read": {at(1_797_177_600_000), at(1_797_206_400_000), time.UnixMilli(1_797_177_600_000).UTC()},
		"neither":                       {nil, nil, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			fr := ccxt.FundingRate{Symbol: ptrString("BTC/USDT:USDT"), FundingTimestamp: tc.funding, NextFundingTimestamp: tc.next}
			if got := MapFundingRate(fr, "x", time.Now()).NextFundingTime; !got.Equal(tc.want) {
				t.Errorf("NextFundingTime = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMapBidAsk(t *testing.T) {
	now := time.Now().UTC()
	tk := ccxt.Ticker{
		Symbol: ptrString("BTC/USDT:USDT"),
		Bid:    ptrFloat(41999.0),
		Ask:    ptrFloat(42001.0),
	}

	dt := MapBidAsk(tk, "testexch", now)

	if dt.ExchangeID != "testexch" {
		t.Errorf("ExchangeID = %q, want %q", dt.ExchangeID, "testexch")
	}
	if dt.Symbol != "BTC/USDT:USDT" {
		t.Errorf("Symbol = %q, want %q", dt.Symbol, "BTC/USDT:USDT")
	}
	if !dt.Bid.Equal(decimal.NewFromFloat(41999.0)) {
		t.Errorf("Bid = %s, want 41999", dt.Bid)
	}
	if !dt.Ask.Equal(decimal.NewFromFloat(42001.0)) {
		t.Errorf("Ask = %s, want 42001", dt.Ask)
	}
	// Price should be zero — MapBidAsk only maps bid/ask.
	if !dt.Price.IsZero() {
		t.Errorf("Price = %s, want 0 (bid/ask only)", dt.Price)
	}
}

func TestMapOrder(t *testing.T) {
	o := ccxt.Order{
		Id:      ptrString("ord-123"),
		Symbol:  ptrString("ETH/USDT:USDT"),
		Side:    ptrString("buy"),
		Amount:  ptrFloat(10.0),
		Filled:  ptrFloat(10.0),
		Average: ptrFloat(3500.0),
		Cost:    ptrFloat(35000.0),
		Status:  ptrString("closed"),
		Fee:     ccxt.Fee{Cost: ptrFloat(14.0)},
		Info:    map[string]interface{}{"orderId": "ord-123"},
	}

	eo := MapOrder(o, "testexch")

	if eo.ExchangeID != "testexch" {
		t.Errorf("ExchangeID = %q, want %q", eo.ExchangeID, "testexch")
	}
	if eo.ExchangeOrderID != "ord-123" {
		t.Errorf("ExchangeOrderID = %q, want %q", eo.ExchangeOrderID, "ord-123")
	}
	if eo.Symbol != "ETH/USDT:USDT" {
		t.Errorf("Symbol = %q, want %q", eo.Symbol, "ETH/USDT:USDT")
	}
	if eo.Side != "buy" {
		t.Errorf("Side = %q, want %q", eo.Side, "buy")
	}
	if !eo.RequestedQty.Equal(decimal.NewFromFloat(10.0)) {
		t.Errorf("RequestedQty = %s, want 10", eo.RequestedQty)
	}
	if !eo.FilledQty.Equal(decimal.NewFromFloat(10.0)) {
		t.Errorf("FilledQty = %s, want 10", eo.FilledQty)
	}
	if !eo.AveragePrice.Equal(decimal.NewFromFloat(3500.0)) {
		t.Errorf("AveragePrice = %s, want 3500", eo.AveragePrice)
	}
	if !eo.FeeCost.Equal(decimal.NewFromFloat(14.0)) {
		t.Errorf("FeeCost = %s, want 14", eo.FeeCost)
	}
	if eo.Status != "closed" {
		t.Errorf("Status = %q, want %q", eo.Status, "closed")
	}
	if eo.RawResponse == nil {
		t.Error("RawResponse is nil, want non-nil")
	}
}

func TestMapOrder_ClientOrderID(t *testing.T) {
	o := ccxt.Order{Id: ptrString("ord-1"), ClientOrderId: ptrString("g0123")}
	if got := MapOrder(o, "testexch").ClientOrderID; got != "g0123" {
		t.Errorf("ClientOrderID = %q, want %q", got, "g0123")
	}
	if got := MapOrder(ccxt.Order{Id: ptrString("ord-1")}, "testexch").ClientOrderID; got != "" {
		t.Errorf("ClientOrderID = %q, want none", got)
	}
}

func TestMapOrder_NilInfo(t *testing.T) {
	o := ccxt.Order{
		Id:     ptrString("ord-456"),
		Symbol: ptrString("BTC/USDT:USDT"),
		Side:   ptrString("sell"),
	}

	eo := MapOrder(o, "testexch")

	if eo.RawResponse != nil {
		t.Errorf("RawResponse = %s, want nil for nil Info", string(eo.RawResponse))
	}
}

// Verify return types satisfy the expected interfaces/types at compile time.
var _ *domain.ExchangeOrder = MapOrder(ccxt.Order{}, "")

func TestMapTicker_SourceAndReceiveTime(t *testing.T) {
	recv := time.Date(2026, 1, 1, 12, 0, 1, 0, time.UTC)
	ms := int64(1767268800000) // 2026-01-01T12:00:00Z
	tk := ccxt.Ticker{Symbol: ptrString("BTC/USDT:USDT"), Timestamp: &ms}

	for name, dt := range map[string]domain.Ticker{
		"MapTicker": MapTicker(tk, "x", recv),
		"MapBidAsk": MapBidAsk(tk, "x", recv),
	} {
		if want := time.UnixMilli(ms).UTC(); !dt.SourceTime.Equal(want) {
			t.Errorf("%s SourceTime = %v, want %v", name, dt.SourceTime, want)
		}
		if !dt.ReceivedAt.Equal(recv) || !dt.UpdatedAt.Equal(recv) {
			t.Errorf("%s ReceivedAt/UpdatedAt = %v/%v, want %v", name, dt.ReceivedAt, dt.UpdatedAt, recv)
		}
	}

	if dt := MapTicker(ccxt.Ticker{}, "x", recv); !dt.SourceTime.IsZero() {
		t.Errorf("missing timestamp must map to zero SourceTime, got %v", dt.SourceTime)
	}
}

func TestMapFundingRate_SourceAndFetchTime(t *testing.T) {
	fetched := time.Date(2026, 1, 1, 12, 0, 1, 0, time.UTC)
	ms := int64(1767268800000)
	dfr := MapFundingRate(ccxt.FundingRate{Symbol: ptrString("BTC/USDT:USDT"), Timestamp: &ms}, "x", fetched)
	if !dfr.SourceTime.Equal(time.UnixMilli(ms).UTC()) {
		t.Errorf("SourceTime = %v", dfr.SourceTime)
	}
	if !dfr.FetchedAt.Equal(fetched) {
		t.Errorf("FetchedAt = %v, want %v", dfr.FetchedAt, fetched)
	}
	if !MapFundingRate(ccxt.FundingRate{}, "x", fetched).SourceTime.IsZero() {
		t.Error("missing timestamp must map to zero SourceTime")
	}
}

// Only HTX's contracts have their minimum in coins (issue #49): another venue's,
// or an HTX spot market's, is left as CCXT states it. HTX's own list states the
// minimum in contracts.
func TestMapMarketMinimumAmount(t *testing.T) {
	stated := map[string]any{"min_order_volume": float64(3)}
	for _, tt := range []struct {
		name, exchange string
		contract       bool
		info           any
		want           string
	}{
		{"an htx contract states its minimum in contracts", "htx", true, stated, "3"},
		{"an htx contract states it as a string, as CCXT reads it", "htx", true, map[string]any{"min_order_volume": "3.000000000000000000"}, "3"},
		{"an htx contract that states none takes one step", "htx", true, map[string]any{}, "1"},
		{"an htx contract that states zero takes one step", "htx", true, map[string]any{"min_order_volume": float64(0)}, "1"},
		{"an htx spot market", "htx", false, stated, "100"},
		{"another venue", "gate", true, stated, "100"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := ccxt.MarketInterface{
				Contract:     ptrBool(tt.contract),
				ContractSize: ptrFloat(100),
				Precision:    ccxt.Precision{Amount: ptrFloat(1)},
				Limits:       ccxt.Limits{Amount: ccxt.MinMax{Min: ptrFloat(100)}},
				Info:         tt.info,
			}
			if got := MapMarket(m, tt.exchange, time.Now()).MinAmount; got.String() != tt.want {
				t.Errorf("minimum %s, want %s", got, tt.want)
			}
		})
	}
}

// HTX counts the buyer's side and the seller's of every trade in its volume, so
// half of it is what another venue would state.
func TestMapTickerVolume(t *testing.T) {
	for exchange, want := range map[string]string{"htx": "617.25", "gate": "1234.5"} {
		if got := MapTicker(ccxt.Ticker{BaseVolume: ptrFloat(1234.5)}, exchange, time.Now()).Volume24h; got.String() != want {
			t.Errorf("%s: volume %s, want %s", exchange, got, want)
		}
	}
	if got := MapTicker(ccxt.Ticker{}, "htx", time.Now()).Volume24h; !got.IsZero() {
		t.Errorf("no volume reads %s", got)
	}
}
