package ccxtutil

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
)

func marketWithInfo(info map[string]any) ccxt.MarketInterface {
	return ccxt.MarketInterface{Info: info}
}

// The values are those the venues sent on 2026-12-01 (issue #29).
func TestAssetClassOf(t *testing.T) {
	const (
		crypto  = domain.AssetClassCrypto
		tradfi  = domain.AssetClassTradFi
		unknown = domain.AssetClassUnknown
	)
	// htx is what HTX's contract list states of a class: the day of listing and
	// the labels.
	htx := func(created string, labels ...string) map[string]any {
		list := []any{}
		for _, l := range labels {
			list = append(list, l)
		}
		return map[string]any{"create_date": created, "labels": list}
	}
	tests := []struct {
		name     string
		exchange string
		info     map[string]any
		want     domain.AssetClass
	}{
		// Hyperliquid states no class: a contract of the main dex, named without a
		// dex prefix, is taken to be crypto (issue #246).
		{"hyperliquid main dex", "hyperliquid", map[string]any{"name": "BTC", "szDecimals": float64(5)}, crypto},
		{"hyperliquid builder dex by name", "hyperliquid", map[string]any{"name": "xyz:TSLA", "szDecimals": float64(2)}, unknown},
		{"hyperliquid builder dex by field", "hyperliquid", map[string]any{"name": "TSLA", "szDecimals": float64(2), "hip3": true}, unknown},
		{"hyperliquid dex field", "hyperliquid", map[string]any{"name": "TSLA", "szDecimals": float64(2), "dex": "xyz"}, unknown},
		{"hyperliquid no name", "hyperliquid", map[string]any{"szDecimals": float64(2)}, unknown},
		{"hyperliquid no size decimals", "hyperliquid", map[string]any{"name": "BTC"}, unknown},
		{"hyperliquid size decimals not a count", "hyperliquid", map[string]any{"name": "BTC", "szDecimals": 1.5}, unknown},

		// Bybit marks crypto with an empty string, so absent is not crypto.
		{"bybit empty is crypto", "bybit", map[string]any{"symbolType": ""}, crypto},
		{"bybit innovation is crypto", "bybit", map[string]any{"symbolType": "innovation"}, crypto},
		{"bybit stock", "bybit", map[string]any{"symbolType": "stock"}, tradfi},
		{"bybit ETF", "bybit", map[string]any{"symbolType": "ETF"}, tradfi},
		{"bybit commodity", "bybit", map[string]any{"symbolType": "commodity"}, tradfi},
		{"bybit forex", "bybit", map[string]any{"symbolType": "forex"}, tradfi},
		{"bybit absent is unknown", "bybit", map[string]any{"status": "Trading"}, unknown},
		{"bybit new value is unknown", "bybit", map[string]any{"symbolType": "bond"}, unknown},
		{"bybit non-string is unknown", "bybit", map[string]any{"symbolType": nil}, unknown},

		{"binance coin", "binance", map[string]any{"underlyingType": "COIN", "contractType": "PERPETUAL"}, crypto},
		{"binance index", "binance", map[string]any{"underlyingType": "INDEX"}, crypto},
		{"binance equity", "binance", map[string]any{"underlyingType": "EQUITY"}, tradfi},
		{"binance HK equity", "binance", map[string]any{"underlyingType": "HK_EQUITY"}, tradfi},
		{"binance KR equity", "binance", map[string]any{"underlyingType": "KR_EQUITY"}, tradfi},
		{"binance CN equity", "binance", map[string]any{"underlyingType": "CN_EQUITY"}, tradfi},
		{"binance TW equity", "binance", map[string]any{"underlyingType": "TW_EQUITY"}, tradfi},
		{"binance commodity", "binance", map[string]any{"underlyingType": "COMMODITY"}, tradfi},
		{"binance FX", "binance", map[string]any{"underlyingType": "FX"}, tradfi},
		// PREMARKET spans both kinds of asset, so contractType decides.
		{"binance pre-market crypto", "binance", map[string]any{"underlyingType": "PREMARKET", "contractType": "PERPETUAL"}, crypto},
		{"binance pre-market TradFi", "binance", map[string]any{"underlyingType": "PREMARKET", "contractType": "TRADIFI_PERPETUAL"}, tradfi},
		{"binance pre-market without contract type", "binance", map[string]any{"underlyingType": "PREMARKET"}, unknown},
		{"binance pre-market unknown contract type", "binance", map[string]any{"underlyingType": "PREMARKET", "contractType": "CURRENT_QUARTER"}, unknown},
		{"binance absent is unknown", "binance", map[string]any{"contractType": "PERPETUAL"}, unknown},
		{"binance new value is unknown", "binance", map[string]any{"underlyingType": "BOND"}, unknown},

		// OKX: "category" reads "1" even for the ON stock, so it is not used.
		{"okx crypto", "okx", map[string]any{"instCategory": "1", "category": "1"}, crypto},
		{"okx stock", "okx", map[string]any{"instCategory": "3", "category": "1"}, tradfi},
		{"okx commodity", "okx", map[string]any{"instCategory": "4"}, tradfi},
		{"okx unmapped category is unknown", "okx", map[string]any{"instCategory": "5"}, unknown},
		{"okx absent is unknown", "okx", map[string]any{"category": "1"}, unknown},

		// Gate marks crypto with an empty string, too.
		{"gate empty is crypto", "gate", map[string]any{"contract_type": ""}, crypto},
		{"gate stocks", "gate", map[string]any{"contract_type": "stocks"}, tradfi},
		{"gate indices", "gate", map[string]any{"contract_type": "indices"}, tradfi},
		{"gate metals", "gate", map[string]any{"contract_type": "metals"}, tradfi},
		{"gate commodities", "gate", map[string]any{"contract_type": "commodities"}, tradfi},
		{"gate forex", "gate", map[string]any{"contract_type": "forex"}, tradfi},
		{"gate absent is unknown", "gate", map[string]any{"type": "direct"}, unknown},
		{"gate new value is unknown", "gate", map[string]any{"contract_type": "bonds"}, unknown},

		// KuCoin names every class, crypto included.
		{"kucoin crypto", "kucoin", map[string]any{"assetClass": "CRYPTO", "marketType": "CRYPTO"}, crypto},
		{"kucoin stock", "kucoin", map[string]any{"assetClass": "STOCK", "marketType": "NASDAQ"}, tradfi},
		{"kucoin metal", "kucoin", map[string]any{"assetClass": "METAL", "marketType": "CRYPTO"}, tradfi},
		{"kucoin commodity", "kucoin", map[string]any{"assetClass": "COMMODITY", "marketType": "CRYPTO"}, tradfi},
		{"kucoin empty is unknown", "kucoin", map[string]any{"assetClass": ""}, unknown},
		{"kucoin absent is unknown", "kucoin", map[string]any{"marketType": "CRYPTO"}, unknown},
		{"kucoin new value is unknown", "kucoin", map[string]any{"assetClass": "FOREX"}, unknown},
		{"kucoin symbolType is not read", "kucoin", map[string]any{"symbolType": ""}, unknown},

		// Aster: symbolType 0/1, with underlyingSubType as the check on it. The
		// values are those of the live reply (CCXT keeps the number as an int64) and
		// of a recording (a float64).
		{"aster crypto", "aster", map[string]any{"symbolType": int64(0), "underlyingType": "COIN", "underlyingSubType": []any{"Top"}}, crypto},
		{"aster crypto, no sub-type", "aster", map[string]any{"symbolType": int64(0), "underlyingSubType": []any{}}, crypto},
		{"aster crypto, several tags", "aster", map[string]any{"symbolType": int64(0), "underlyingSubType": []any{"AI", "Meme"}}, crypto},
		{"aster crypto from a recording", "aster", map[string]any{"symbolType": float64(0), "underlyingSubType": []any{"Meme"}}, crypto},
		{"aster stock", "aster", map[string]any{"symbolType": int64(1), "underlyingType": "COIN", "underlyingSubType": []any{"STOCK"}}, tradfi},
		{"aster etf and semiconductor", "aster", map[string]any{"symbolType": float64(1), "underlyingSubType": []any{"ETF", "Semiconductor"}}, tradfi},
		{"aster commodity", "aster", map[string]any{"symbolType": int64(1), "underlyingSubType": []any{"Commodities"}}, tradfi},
		{"aster stock with the RWA tags", "aster", map[string]any{"symbolType": int64(1), "underlyingSubType": []any{"STOCK", "AOS2", "USD1-RWA"}}, tradfi},
		{"aster markers are matched in any case", "aster", map[string]any{"symbolType": int64(1), "underlyingSubType": []any{"stock"}}, tradfi},
		// POLYMARKETUSD1 on 2026-12-18: a stock that symbolType calls crypto.
		{"aster fields disagree: crypto type, stock tag", "aster", map[string]any{"symbolType": int64(0), "underlyingSubType": []any{"pre-launch", "STOCK"}}, unknown},
		{"aster fields disagree: TradFi type, no tag", "aster", map[string]any{"symbolType": int64(1), "underlyingSubType": []any{"Meme"}}, unknown},
		{"aster new symbolType is unknown", "aster", map[string]any{"symbolType": int64(2), "underlyingSubType": []any{"STOCK"}}, unknown},
		{"aster fractional symbolType is unknown", "aster", map[string]any{"symbolType": float64(0.5), "underlyingSubType": []any{}}, unknown},
		{"aster symbolType as text", "aster", map[string]any{"symbolType": "0", "underlyingSubType": []any{"Top"}}, crypto},
		{"aster no symbolType is unknown", "aster", map[string]any{"underlyingSubType": []any{"Top"}}, unknown},
		{"aster no sub-type list is unknown", "aster", map[string]any{"symbolType": int64(0)}, unknown},
		{"aster sub-type that is not a list is unknown", "aster", map[string]any{"symbolType": int64(0), "underlyingSubType": "Top"}, unknown},
		{"aster underlyingType alone is not read", "aster", map[string]any{"underlyingType": "COIN"}, unknown},

		// HTX: the labels say what is not a coin, and the day of listing what is one.
		{"htx a coin listed before any other contract (seen)", "htx", htx("20201021", "globalindex", "hot", "common"), crypto},
		{"htx a coin with no label, listed before 2026 (seen)", "htx", htx("20251230"), crypto},
		{"htx listed the day before the cutoff", "htx", htx("20251231", "common"), crypto},
		{"htx a coin listed since is unknown (seen)", "htx", htx("20260101", "common"), unknown},
		{"htx a stock (seen)", "htx", htx("20260330", "tradfi", "stock", "common", "new"), tradfi},
		{"htx a stock with the stock label alone (seen)", "htx", htx("20261117", "stock"), tradfi},
		{"htx an index (seen)", "htx", htx("20260921", "indices"), tradfi},
		{"htx a stock index (seen)", "htx", htx("20260319", "globalindex", "stockindex", "tradfi"), tradfi},
		{"htx a commodity (seen)", "htx", htx("20260122", "tradfi", "commodities", "common"), tradfi},
		{"htx tradfi alone (seen)", "htx", htx("20260901", "tradfi"), tradfi},
		// HTX lists some stocks with no label at all, and forex with "common"
		// only: neither is a coin, and nothing says so.
		{"htx a stock with no label is unknown (seen: CMCSA)", "htx", htx("20261022"), unknown},
		{"htx forex is unknown (seen: EURUSD)", "htx", htx("20260909", "common"), unknown},
		// A label nobody has seen may be a category of its own.
		{"htx a new label is unknown", "htx", htx("20201021", "common", "forex"), unknown},
		{"htx a new label beside a stock's is unknown", "htx", htx("20261117", "stock", "premarket"), unknown},
		{"htx no labels field is unknown", "htx", map[string]any{"create_date": "20201021"}, unknown},
		{"htx labels that are not a list are unknown", "htx", map[string]any{"create_date": "20201021", "labels": "common"}, unknown},
		{"htx a label that is not a string is unknown", "htx", map[string]any{"create_date": "20201021", "labels": []any{int64(1)}}, unknown},
		{"htx date as a number", "htx", map[string]any{"create_date": int64(20201021), "labels": []any{}}, crypto},
		{"htx no date is unknown", "htx", map[string]any{"labels": []any{"common"}}, unknown},
		{"htx empty date is unknown", "htx", htx(""), unknown},
		{"htx date in milliseconds is unknown", "htx", map[string]any{"create_date": int64(1603238400000), "labels": []any{}}, unknown},
		{"htx date in another order is unknown", "htx", htx("21102020"), unknown},
		{"bitget crypto", "bitget", map[string]any{"isRwa": "NO"}, crypto},
		{"bitget real-world asset", "bitget", map[string]any{"isRwa": "YES"}, tradfi},
		{"bitget empty is unknown", "bitget", map[string]any{"isRwa": ""}, unknown},
		{"bitget absent is unknown", "bitget", map[string]any{"symbolType": "perpetual"}, unknown},
		{"bitget new value is unknown", "bitget", map[string]any{"isRwa": "MAYBE"}, unknown},
		{"bitget bool is unknown", "bitget", map[string]any{"isRwa": false}, unknown},
		// WhiteBIT states the class twice, and the two must agree (issue #337).
		{"whitebit crypto", "whitebit", map[string]any{"type": "futures", "isTradFiFutures": false}, crypto},
		{"whitebit tradfi", "whitebit", map[string]any{"type": "tradfiFutures", "isTradFiFutures": true}, tradfi},
		{"whitebit type and flag disagree", "whitebit", map[string]any{"type": "futures", "isTradFiFutures": true}, unknown},
		{"whitebit flag and type disagree", "whitebit", map[string]any{"type": "tradfiFutures", "isTradFiFutures": false}, unknown},
		{"whitebit new type is unknown", "whitebit", map[string]any{"type": "forexFutures", "isTradFiFutures": false}, unknown},
		{"whitebit no flag is unknown", "whitebit", map[string]any{"type": "futures"}, unknown},
		{"whitebit no type is unknown", "whitebit", map[string]any{"isTradFiFutures": false}, unknown},

		// Venues with no rule are unverified, whatever their metadata says.
		{"no rule", "nosuch", map[string]any{"symbolType": ""}, unknown},
		{"no exchange", "", map[string]any{"symbolType": ""}, unknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AssetClassOf(tt.exchange, marketWithInfo(tt.info)); got != tt.want {
				t.Errorf("AssetClassOf(%q, %v) = %q, want %q", tt.exchange, tt.info, got, tt.want)
			}
		})
	}
}

func TestAssetClassOf_InfoIsNotAMap(t *testing.T) {
	for _, info := range []any{nil, "BTCUSDT", []any{"symbolType"}} {
		if got := AssetClassOf("bybit", ccxt.MarketInterface{Info: info}); got != domain.AssetClassUnknown {
			t.Errorf("AssetClassOf with info %#v = %q, want unknown", info, got)
		}
	}
}

// ON on the four venues, as they report it: Bybit and OKX list the stock,
// Binance and Gate the coin. The classes are what stops the pair from forming.
func TestAssetClassOf_ONOnFourVenues(t *testing.T) {
	want := map[string]domain.AssetClass{
		"bybit":   domain.AssetClassTradFi, // symbolType "stock"
		"okx":     domain.AssetClassTradFi, // instCategory "3"
		"binance": domain.AssetClassCrypto, // underlyingType "COIN"
		"gate":    domain.AssetClassCrypto, // contract_type ""
	}
	info := map[string]map[string]any{
		"bybit":   {"symbolType": "stock"},
		"okx":     {"instCategory": "3", "category": "1"},
		"binance": {"underlyingType": "COIN", "contractType": "PERPETUAL"},
		"gate":    {"contract_type": ""},
	}
	for venue, class := range want {
		if got := AssetClassOf(venue, marketWithInfo(info[venue])); got != class {
			t.Errorf("%s ON = %q, want %q", venue, got, class)
		}
	}
}

// The recordings are real CCXT markets, so this holds the field names and
// shapes above against what each adapter actually returns. They are rewritten
// by `make test-integration`; BTC and ETH are crypto on every venue.
func TestMapMarket_RecordedMarketsAreCrypto(t *testing.T) {
	for _, venue := range []string{"binance", "bybit", "gate", "okx"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", venue, "testdata", "fixtures", "markets.json"))
		if err != nil {
			t.Fatalf("read %s recording: %v", venue, err)
		}
		var markets map[string]ccxt.MarketInterface
		if err := json.Unmarshal(raw, &markets); err != nil {
			t.Fatalf("decode %s recording: %v", venue, err)
		}
		for _, symbol := range []string{"BTC/USDT:USDT", "ETH/USDT:USDT"} {
			m, ok := markets[symbol]
			if !ok {
				t.Fatalf("%s recording has no market %s", venue, symbol)
			}
			dm := MapMarket(m, venue, time.Now().UTC())
			if dm.AssetClass != domain.AssetClassCrypto {
				t.Errorf("%s %s: asset class = %q, want crypto", venue, symbol, dm.AssetClass)
			}
			if dm.NativeID == "" || dm.BaseID == "" {
				t.Errorf("%s %s: native id %q and base id %q must both be set", venue, symbol, dm.NativeID, dm.BaseID)
			}
			if dm.ListedAt.IsZero() {
				t.Errorf("%s %s: listing time is zero, but the venue reports one", venue, symbol)
			}
		}
	}
}
