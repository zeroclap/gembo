package ccxtutil

import (
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"
)

func TestSetTopOfBook(t *testing.T) {
	const symbol = "BTC/USDT:USDT"
	for name, tc := range map[string]struct {
		exchange       string
		bid, ask       *float64
		contractSize   string
		wantBid, wantA string // "" is null
	}{
		"contracts of one unit":     {"bybit", new(1.593), new(4.511), "1", "1.593", "4.511"},
		"contracts of 0.01":         {"okx", new(660.55), new(536.57), "0.01", "6.6055", "5.3657"},
		"contracts of 0.0001":       {"gate", new(266.0), new(15219.0), "0.0001", "0.0266", "1.5219"},
		"htx":                       {"htx", new(38.0), new(205.0), "0.001", "0.038", "0.205"},
		"binance":                   {"binance", new(10.599), new(0.983), "1", "10.599", "0.983"},
		"an empty side is 0":        {"binance", new(0.0), new(2.0), "1", "0", "2"},
		"a side the venue left out": {"okx", nil, new(2.0), "0.01", "", "0.02"},
		"a negative size":           {"okx", new(-1.0), new(2.0), "0.01", "", "0.02"},
		"an unknown market":         {"okx", new(660.55), new(536.57), "0", "", ""},
		"aster":                     {"aster", new(0.067), new(0.598), "1", "0.067", "0.598"},
		// Nobody has checked what unit these state.
		"no rule": {"nosuch", new(1.0), new(1.0), "1", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			raw := ccxt.Ticker{Symbol: new(symbol), BidVolume: tc.bid, AskVolume: tc.ask}
			got := MapTicker(raw, tc.exchange, time.Now())
			SetTopOfBook(&got, raw, decimal.RequireFromString(tc.contractSize))
			for _, side := range []struct {
				name string
				qty  decimal.NullDecimal
				want string
			}{{"bid_qty", got.BidQty, tc.wantBid}, {"ask_qty", got.AskQty, tc.wantA}} {
				switch {
				case side.want == "" && side.qty.Valid:
					t.Errorf("%s = %s, want null", side.name, side.qty.Decimal)
				case side.want != "" && (!side.qty.Valid || side.qty.Decimal.String() != side.want):
					t.Errorf("%s = %v, want %s", side.name, side.qty, side.want)
				}
			}
		})
	}
}

func TestMarketLoaderContractSize(t *testing.T) {
	var loader MarketLoader
	if got := loader.ContractSize("BTC/USDT:USDT"); !got.IsZero() {
		t.Errorf("before the markets are loaded = %s, want 0", got)
	}
	err := loader.Load(func(...any) (map[string]ccxt.MarketInterface, error) {
		return map[string]ccxt.MarketInterface{
			"BTC/USDT:USDT": {ContractSize: new(0.0001)},
			"BTC/USDT":      {},
			"BTC/USD:BTC":   {ContractSize: new(100.0), Inverse: new(true)},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for symbol, want := range map[string]string{
		"BTC/USDT:USDT": "0.0001",
		"BTC/USDT":      "0", // states none
		"BTC/USD:BTC":   "0", // its contract is 100 USD, not 100 BTC
		"ETH/USDT:USDT": "0", // not listed
	} {
		if got := loader.ContractSize(symbol); got.String() != want {
			t.Errorf("ContractSize(%s) = %s, want %s", symbol, got, want)
		}
	}
}
