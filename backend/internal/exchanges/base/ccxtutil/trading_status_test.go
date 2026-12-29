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

// The field names and the values marked "seen" are those the venues sent on
// 2026-12-01 (issue #50); the other values come from the venues' API
// documentation and are listed in TradingStatusOf.
func TestTradingStatusOf(t *testing.T) {
	const (
		trading    = domain.TradingStatusTrading
		preMarket  = domain.TradingStatusPreMarket
		notTrading = domain.TradingStatusNotTrading
		unknown    = domain.TradingStatusUnknown
	)
	// bitgetInfo is a trading Bitget contract whose index has these sources.
	bitgetInfo := func(exchanges ...string) map[string]any {
		return map[string]any{"symbolStatus": "normal", "indexExchanges": exchanges}
	}
	// htxInfo is a contract of HTX's list with the bounds of its funding rate.
	htxInfo := func(status any, floor, ceiling string) map[string]any {
		return map[string]any{"contract_status": status, "funding_rate_floor": floor, "funding_rate_cap": ceiling}
	}
	tests := []struct {
		name       string
		exchange   string
		info       map[string]any
		want       domain.TradingStatus
		wantNative string
	}{
		// Hyperliquid states no status: a contract not marked isDelisted is taken
		// to be trading (issue #246).
		{"hyperliquid listed", "hyperliquid", map[string]any{"szDecimals": float64(5)}, trading, ""},
		{"hyperliquid delisted", "hyperliquid", map[string]any{"szDecimals": float64(1), "isDelisted": true}, notTrading, "isDelisted"},
		{"hyperliquid marked not delisted", "hyperliquid", map[string]any{"szDecimals": float64(1), "isDelisted": false}, trading, ""},
		{"hyperliquid mark is not a bool", "hyperliquid", map[string]any{"szDecimals": float64(1), "isDelisted": "yes"}, unknown, ""},
		{"hyperliquid no size decimals", "hyperliquid", map[string]any{"name": "BTC"}, unknown, ""},

		// Bybit: the default instruments list holds only Trading; PreLaunch needs
		// its own request. CCXT's active is false for PreLaunch only.
		{"bybit trading (seen)", "bybit", map[string]any{"status": "Trading", "isPreListing": false}, trading, "Trading"},
		{"bybit pre-launch (seen)", "bybit", map[string]any{"status": "PreLaunch", "isPreListing": true}, preMarket, "PreLaunch"},
		{"bybit pre-launch without the flag", "bybit", map[string]any{"status": "PreLaunch"}, preMarket, "PreLaunch"},
		{"bybit trading but pre-listing", "bybit", map[string]any{"status": "Trading", "isPreListing": true}, preMarket, "Trading"},
		{"bybit trading without the flag is unknown", "bybit", map[string]any{"status": "Trading"}, unknown, "Trading"},
		{"bybit flag is not a bool", "bybit", map[string]any{"status": "Trading", "isPreListing": "false"}, unknown, "Trading"},
		{"bybit delivering", "bybit", map[string]any{"status": "Delivering", "isPreListing": false}, notTrading, "Delivering"},
		{"bybit closed", "bybit", map[string]any{"status": "Closed", "isPreListing": false}, notTrading, "Closed"},
		{"bybit new status is unknown", "bybit", map[string]any{"status": "Halted", "isPreListing": false}, unknown, "Halted"},
		{"bybit no status is unknown", "bybit", map[string]any{"isPreListing": false}, unknown, ""},

		// Binance: PREMARKET contracts have the status TRADING, so only
		// underlyingType tells them from an ordinary one.
		{"binance trading (seen)", "binance", map[string]any{"status": "TRADING", "underlyingType": "COIN"}, trading, "TRADING"},
		{"binance TradFi trading (seen)", "binance", map[string]any{"status": "TRADING", "underlyingType": "EQUITY"}, trading, "TRADING"},
		{"binance pre-market (seen)", "binance", map[string]any{"status": "TRADING", "underlyingType": "PREMARKET"}, preMarket, "TRADING"},
		{"binance settling (seen)", "binance", map[string]any{"status": "SETTLING", "underlyingType": "COIN"}, notTrading, "SETTLING"},
		{"binance pending trading (seen)", "binance", map[string]any{"status": "PENDING_TRADING", "underlyingType": "COIN"}, notTrading, "PENDING_TRADING"},
		// Not trading wins over pre-market: one pre-market contract was settling.
		{"binance settling pre-market (seen)", "binance", map[string]any{"status": "SETTLING", "underlyingType": "PREMARKET"}, notTrading, "SETTLING"},
		{"binance delivering", "binance", map[string]any{"status": "DELIVERING"}, notTrading, "DELIVERING"},
		{"binance close", "binance", map[string]any{"status": "CLOSE"}, notTrading, "CLOSE"},
		{"binance new status is unknown", "binance", map[string]any{"status": "BREAK", "underlyingType": "COIN"}, unknown, "BREAK"},
		{"binance trading without underlying type is unknown", "binance", map[string]any{"status": "TRADING"}, unknown, "TRADING"},
		{"binance no status is unknown", "binance", map[string]any{"underlyingType": "COIN"}, unknown, ""},

		// Gate: pre-market contracts have status "trading" and is_pre_market.
		{"gate trading (seen)", "gate", map[string]any{"status": "trading", "in_delisting": false, "is_pre_market": false}, trading, "trading"},
		{"gate pre-market (seen)", "gate", map[string]any{"status": "trading", "in_delisting": false, "is_pre_market": true}, preMarket, "trading"},
		{"gate delisting flag", "gate", map[string]any{"status": "trading", "in_delisting": true, "is_pre_market": false}, notTrading, "trading"},
		{"gate delisting wins over pre-market", "gate", map[string]any{"status": "trading", "in_delisting": true, "is_pre_market": true}, notTrading, "trading"},
		{"gate prelaunch status", "gate", map[string]any{"status": "prelaunch", "in_delisting": false, "is_pre_market": false}, preMarket, "prelaunch"},
		{"gate delisted", "gate", map[string]any{"status": "delisted", "in_delisting": false, "is_pre_market": false}, notTrading, "delisted"},
		{"gate circuit breaker", "gate", map[string]any{"status": "circuit_breaker"}, notTrading, "circuit_breaker"},
		{"gate new status is unknown", "gate", map[string]any{"status": "paused", "in_delisting": false, "is_pre_market": false}, unknown, "paused"},
		{"gate no pre-market field is unknown", "gate", map[string]any{"status": "trading", "in_delisting": false}, unknown, "trading"},
		{"gate no delisting field is unknown", "gate", map[string]any{"status": "trading", "is_pre_market": false}, unknown, "trading"},
		{"gate no status is unknown", "gate", map[string]any{"in_delisting": false, "is_pre_market": false}, unknown, ""},

		// OKX: pre-market contracts are state "live" with ruleType "pre_market".
		{"okx live (seen)", "okx", map[string]any{"state": "live", "ruleType": "normal"}, trading, "live"},
		{"okx pre-market (seen)", "okx", map[string]any{"state": "live", "ruleType": "pre_market"}, preMarket, "live"},
		{"okx suspended", "okx", map[string]any{"state": "suspend", "ruleType": "normal"}, notTrading, "suspend"},
		{"okx pre-open", "okx", map[string]any{"state": "preopen", "ruleType": "normal"}, notTrading, "preopen"},
		{"okx test", "okx", map[string]any{"state": "test", "ruleType": "normal"}, notTrading, "test"},
		{"okx new rule type is unknown", "okx", map[string]any{"state": "live", "ruleType": "rfq"}, unknown, "live"},
		{"okx live without rule type is unknown", "okx", map[string]any{"state": "live"}, unknown, "live"},
		{"okx new state is unknown", "okx", map[string]any{"state": "frozen", "ruleType": "normal"}, unknown, "frozen"},
		{"okx no state is unknown", "okx", map[string]any{"ruleType": "normal"}, unknown, ""},

		// KuCoin: pre-market contracts are status "Open" with marketStage PRE_MARKET.
		{"kucoin open (seen)", "kucoin", map[string]any{"status": "Open", "marketStage": "NORMAL"}, trading, "Open"},
		{"kucoin pre-market (seen)", "kucoin", map[string]any{"status": "Open", "marketStage": "PRE_MARKET"}, preMarket, "Open"},
		{"kucoin not yet open", "kucoin", map[string]any{"status": "Init", "marketStage": "NORMAL"}, notTrading, "Init"},
		{"kucoin cancel only", "kucoin", map[string]any{"status": "CancelOnly", "marketStage": "NORMAL"}, notTrading, "CancelOnly"},
		{"kucoin settled", "kucoin", map[string]any{"status": "Settled"}, notTrading, "Settled"},
		{"kucoin new stage is unknown", "kucoin", map[string]any{"status": "Open", "marketStage": "AUCTION"}, unknown, "Open"},
		{"kucoin open without stage is unknown", "kucoin", map[string]any{"status": "Open"}, unknown, "Open"},
		{"kucoin new status is unknown", "kucoin", map[string]any{"status": "Halted", "marketStage": "NORMAL"}, unknown, "Halted"},

		// Aster: pre-market contracts are TRADING with "pre-launch" among the tags.
		{"aster trading (seen)", "aster", map[string]any{"status": "TRADING", "underlyingSubType": []any{"Top"}}, trading, "TRADING"},
		{"aster trading with no tags (seen)", "aster", map[string]any{"status": "TRADING", "underlyingSubType": []any{}}, trading, "TRADING"},
		{"aster trading from a recording", "aster", map[string]any{"status": "TRADING", "underlyingSubType": []any{"STOCK", "USD1-RWA"}}, trading, "TRADING"},
		{"aster pre-market (seen)", "aster", map[string]any{"status": "TRADING", "underlyingSubType": []any{"pre-launch", "STOCK"}}, preMarket, "TRADING"},
		{"aster pre-market tag in any position and case", "aster", map[string]any{"status": "TRADING", "underlyingSubType": []any{"USD1-RWA", "Pre-Launch"}}, preMarket, "TRADING"},
		{"aster settling (seen)", "aster", map[string]any{"status": "SETTLING", "underlyingSubType": []any{}}, notTrading, "SETTLING"},
		{"aster pending (seen)", "aster", map[string]any{"status": "PENDING_TRADING", "underlyingSubType": []any{}}, notTrading, "PENDING_TRADING"},
		{"aster pre-settle", "aster", map[string]any{"status": "PRE_SETTLE", "underlyingSubType": []any{}}, notTrading, "PRE_SETTLE"},
		{"aster closed", "aster", map[string]any{"status": "CLOSE"}, notTrading, "CLOSE"},
		{"aster a pre-launch contract that is settling is not trading", "aster", map[string]any{"status": "SETTLING", "underlyingSubType": []any{"pre-launch", "STOCK"}}, notTrading, "SETTLING"},
		{"aster trading without the tag list is unknown", "aster", map[string]any{"status": "TRADING"}, unknown, "TRADING"},
		{"aster tag list that is not a list is unknown", "aster", map[string]any{"status": "TRADING", "underlyingSubType": "pre-launch"}, unknown, "TRADING"},
		{"aster new status is unknown", "aster", map[string]any{"status": "HALTED", "underlyingSubType": []any{}}, unknown, "HALTED"},
		{"aster no status is unknown", "aster", map[string]any{"underlyingSubType": []any{}}, unknown, ""},

		// HTX: the status is a number, an int64 in a live reply and a float64 in
		// a recording. The bounds of the funding rate are the pre-market marker.
		{"htx listing (seen)", "htx", htxInfo(int64(1), "-0.02", "0.02"), trading, "1"},
		{"htx listing from a recording", "htx", htxInfo(float64(1), "-0.003000000000000000", "0.003000000000000000"), trading, "1"},
		{"htx listing as text", "htx", htxInfo("1", "-0.02", "0.02"), trading, "1"},
		{"htx a rate fixed above zero is pre-market (seen: OPENAI)", "htx", htxInfo(int64(1), "0.000050000000000000", "0.000050000000000000"), preMarket, "1"},
		{"htx a rate fixed at zero is pre-market (seen: POLYMARKET)", "htx", htxInfo(int64(1), "0", "0"), preMarket, "1"},
		{"htx symmetric small bounds are not (seen: INIT)", "htx", htxInfo(int64(1), "-0.000050", "0.000050"), trading, "1"},
		{"htx trading without the bounds is unknown", "htx", map[string]any{"contract_status": int64(1)}, unknown, "1"},
		{"htx trading without a floor is unknown", "htx", map[string]any{"contract_status": int64(1), "funding_rate_cap": "0.02"}, unknown, "1"},
		{"htx a bound that is no number is unknown", "htx", htxInfo(int64(1), "", "0.02"), unknown, "1"},
		{"htx delisting", "htx", htxInfo(int64(0), "-0.02", "0.02"), notTrading, "0"},
		{"htx pending listing", "htx", map[string]any{"contract_status": int64(2)}, notTrading, "2"},
		{"htx suspension (seen)", "htx", htxInfo(int64(3), "0", "0"), notTrading, "3"},
		{"htx in settlement", "htx", map[string]any{"contract_status": int64(5)}, notTrading, "5"},
		{"htx suspending of trade", "htx", map[string]any{"contract_status": int64(9)}, notTrading, "9"},
		{"htx new status is unknown", "htx", htxInfo(int64(10), "-0.02", "0.02"), unknown, "10"},
		{"htx negative status is unknown", "htx", map[string]any{"contract_status": int64(-1)}, unknown, "-1"},
		{"htx no status is unknown", "htx", map[string]any{"contract_type": "swap"}, unknown, ""},
		// Bitget marks no pre-market contract: the sources of its index, which the
		// adapter adds, do (issue #247).
		{"bitget with outside sources", "bitget", bitgetInfo("BINANCE", "OKX", "BITGET_FUTURE"), trading, "normal"},
		{"bitget a recording's list", "bitget", map[string]any{"symbolStatus": "normal", "indexExchanges": []any{"BINANCE"}}, trading, "normal"},
		{"bitget spot is a market", "bitget", bitgetInfo("BITGET"), trading, "normal"},
		{"bitget its own index is pre-market (seen: OPENAI)", "bitget", bitgetInfo("BITGET_CROSS"), preMarket, "normal"},
		{"bitget its own futures only is pre-market", "bitget", bitgetInfo("BITGET_CROSS", "BITGET_FUTURE"), preMarket, "normal"},
		{"bitget sources not read is unknown", "bitget", map[string]any{"symbolStatus": "normal"}, unknown, "normal"},
		{"bitget no source is unknown", "bitget", bitgetInfo(), unknown, "normal"},
		{"bitget listed", "bitget", map[string]any{"symbolStatus": "listed"}, notTrading, "listed"},
		{"bitget maintenance", "bitget", map[string]any{"symbolStatus": "maintain"}, notTrading, "maintain"},
		{"bitget opening is limited", "bitget", map[string]any{"symbolStatus": "limit_open"}, notTrading, "limit_open"},
		{"bitget off", "bitget", map[string]any{"symbolStatus": "off"}, notTrading, "off"},
		{"bitget closed to the API", "bitget", map[string]any{"symbolStatus": "restrictedAPI"}, notTrading, "restrictedAPI"},
		{"bitget new status is unknown", "bitget", map[string]any{"symbolStatus": "halted"}, unknown, "halted"},
		{"bitget no status is unknown", "bitget", map[string]any{"status": "online"}, unknown, ""},

		// WhiteBIT states no pre-market field: whether a market can be traded,
		// and since when it is delisted (issue #337).
		{"whitebit trading", "whitebit", map[string]any{"tradesEnabled": true, "delistedAt": nil}, trading, "tradesEnabled"},
		{"whitebit trades off", "whitebit", map[string]any{"tradesEnabled": false, "delistedAt": nil}, notTrading, "tradesEnabled false"},
		{"whitebit delisting date", "whitebit", map[string]any{"tradesEnabled": true, "delistedAt": float64(1798553284)}, notTrading, "delistedAt"},
		{"whitebit no delisting field is unknown", "whitebit", map[string]any{"tradesEnabled": true}, unknown, ""},
		{"whitebit no trades field is unknown", "whitebit", map[string]any{"delistedAt": nil}, unknown, ""},
		{"whitebit trades field as text is unknown", "whitebit", map[string]any{"tradesEnabled": "true", "delistedAt": nil}, unknown, ""},

		// A value is matched whatever its case, and a value that is not a string
		// is not a status.
		{"case is ignored", "okx", map[string]any{"state": "LIVE", "ruleType": "NORMAL"}, trading, "LIVE"},
		{"status is not a string", "binance", map[string]any{"status": 1, "underlyingType": "COIN"}, unknown, ""},

		// Venues with no rule are unknown, whatever their metadata says.
		{"no rule", "nosuch", map[string]any{"status": "TRADING"}, unknown, ""},
		{"no exchange", "", map[string]any{"status": "TRADING"}, unknown, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, native := TradingStatusOf(tt.exchange, marketWithInfo(tt.info))
			if got != tt.want || native != tt.wantNative {
				t.Errorf("TradingStatusOf(%q, %v) = %q, %q; want %q, %q", tt.exchange, tt.info, got, native, tt.want, tt.wantNative)
			}
		})
	}
}

func TestTradingStatusOf_InfoIsNotAMap(t *testing.T) {
	for _, info := range []any{nil, "BTCUSDT", []any{"status"}} {
		got, native := TradingStatusOf("bybit", ccxt.MarketInterface{Info: info})
		if got != domain.TradingStatusUnknown || native != "" {
			t.Errorf("TradingStatusOf with info %#v = %q, %q; want unknown", info, got, native)
		}
	}
}

func TestTradingStatus_Known(t *testing.T) {
	known := []domain.TradingStatus{domain.TradingStatusTrading, domain.TradingStatusPreMarket, domain.TradingStatusNotTrading}
	for _, s := range known {
		if !s.Known() {
			t.Errorf("%q.Known() = false, want true", s)
		}
	}
	for _, s := range []domain.TradingStatus{domain.TradingStatusUnknown, "live", "TRADING"} {
		if s.Known() {
			t.Errorf("%q.Known() = true, want false", s)
		}
	}
}

// The pre-market contracts of 2026-12-01 (issue #50), as each venue sent them:
// CCXT's active flag is true for three of these, which is why the flag is not
// used, and none of them may map to an ordinary trading contract.
func TestMapMarket_PreMarketContractsAreNotTrading(t *testing.T) {
	active := true
	inactive := false
	tests := []struct {
		venue  string
		active *bool
		info   map[string]any
		native string
	}{
		{"bybit", &inactive, map[string]any{"status": "PreLaunch", "isPreListing": true, "symbolType": ""}, "PreLaunch"},
		{"binance", &active, map[string]any{"status": "TRADING", "underlyingType": "PREMARKET", "contractType": "PERPETUAL"}, "TRADING"},
		{"gate", &active, map[string]any{"status": "trading", "in_delisting": false, "is_pre_market": true, "contract_type": ""}, "trading"},
		{"okx", &active, map[string]any{"state": "live", "ruleType": "pre_market", "instCategory": "1"}, "live"},
	}
	for _, tt := range tests {
		m := ccxt.MarketInterface{Symbol: ptrString("BP/USDT:USDT"), Active: tt.active, Info: tt.info}
		dm := MapMarket(m, tt.venue, time.Now().UTC())
		if dm.TradingStatus != domain.TradingStatusPreMarket {
			t.Errorf("%s: TradingStatus = %q, want pre_market (CCXT active = %v)", tt.venue, dm.TradingStatus, *tt.active)
		}
		if dm.NativeStatus != tt.native {
			t.Errorf("%s: NativeStatus = %q, want %q", tt.venue, dm.NativeStatus, tt.native)
		}
	}
}

// The recordings are real CCXT markets, so this holds the field names and
// shapes above against what each adapter actually returns. They are rewritten
// by `make test-integration`; BTC and ETH trade normally on every venue.
func TestMapMarket_RecordedMarketsAreTrading(t *testing.T) {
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
			if dm.TradingStatus != domain.TradingStatusTrading {
				t.Errorf("%s %s: trading status = %q (native %q), want trading", venue, symbol, dm.TradingStatus, dm.NativeStatus)
			}
			if dm.NativeStatus == "" {
				t.Errorf("%s %s: native status is empty, but the venue reports one", venue, symbol)
			}
		}
	}
}
