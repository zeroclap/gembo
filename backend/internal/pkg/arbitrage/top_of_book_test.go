package arbitrage

import (
	"context"
	"log/slog"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// sized gives a ticker the sizes at its best bid and ask; "" is unknown.
func sized(t domain.Ticker, bidQty, askQty string) domain.Ticker {
	if bidQty != "" {
		t.BidQty = decimal.NewNullDecimal(d(bidQty))
	}
	if askQty != "" {
		t.AskQty = decimal.NewNullDecimal(d(askQty))
	}
	return t
}

// Long at bid 99 / ask 100, short at bid 110 / ask 111.
func TestTopOfBookIsTheSmallerSideOfEachWay(t *testing.T) {
	long := domain.Ticker{Bid: d("99"), Ask: d("100")}
	short := domain.Ticker{Bid: d("110"), Ask: d("111")}
	for name, tc := range map[string]struct {
		long, short domain.Ticker
		entry, exit string // "" is null
	}{
		// In: long's ask 5×100=500, short's bid 3×110=330.
		// Out: long's bid 2×99=198, short's ask 4×111=444.
		"the smaller side wins": {sized(long, "2", "5"), sized(short, "3", "4"), "330", "198"},
		// The other side of each way is the smaller now.
		"either leg can be the smaller": {sized(long, "10", "1"), sized(short, "20", "2"), "100", "222"},
		"an empty side holds nothing":   {sized(long, "2", "0"), sized(short, "3", "4"), "0", "198"},
		// Only the way that needs the unknown size is null, never 0.
		"long ask unknown":  {sized(long, "2", ""), sized(short, "3", "4"), "", "198"},
		"short bid unknown": {sized(long, "2", "5"), sized(short, "", "4"), "", "198"},
		"long bid unknown":  {sized(long, "", "5"), sized(short, "3", "4"), "330", ""},
		"short ask unknown": {sized(long, "2", "5"), sized(short, "3", ""), "330", ""},
		"no sizes":          {long, short, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			entry, exit := topOfBook(tc.long, tc.short)
			for _, got := range []struct {
				way   string
				value decimal.NullDecimal
				want  string
			}{{"entry", entry, tc.entry}, {"exit", exit, tc.exit}} {
				switch {
				case got.want == "" && got.value.Valid:
					t.Errorf("%s = %s, want null", got.way, got.value.Decimal)
				case got.want != "" && !got.value.Valid:
					t.Errorf("%s is null, want %s", got.way, got.want)
				case got.want != "":
					assertDecimalEqual(t, got.way, d(got.want), got.value.Decimal)
				}
			}
		})
	}
}

// Both calculators take the sizes of the leg that is long, not of the exchange
// first in the alphabet: here the long leg is bybit.
func TestOpportunitiesCarryTheirTopOfBook(t *testing.T) {
	sym := "BTC/USDT:USDT"
	exchanges := []string{"binance", "bybit"}
	binance := sized(makeTickerWithPrices("binance", sym, "50090", "50100", "1"), "0.5", "7")
	bybit := sized(makeTickerWithPrices("bybit", sym, "49990", "50000", "1"), "0.3", "2")

	// Buy (long) bybit, sell (short) binance.
	// In:  min(2×50000, 0.5×50090) = 25045.
	// Out: min(0.3×49990, 7×50100) = 14997.
	t.Run("spread", func(t *testing.T) {
		st := newSpreadMockStore()
		st.tickers["binance"], st.tickers["bybit"] = []domain.Ticker{binance}, []domain.Ticker{bybit}
		st.markets["binance"] = []domain.Market{makeMarket("binance", sym)}
		st.markets["bybit"] = []domain.Market{makeMarket("bybit", sym)}
		if err := NewSpreadCalculator(st, slog.Default()).Recompute(context.Background(), exchanges); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if len(st.spreads) != 1 {
			t.Fatalf("spreads = %d, want 1", len(st.spreads))
		}
		for _, arb := range st.spreads {
			if arb.Spread.BuyExchangeID != "bybit" || !arb.Spread.EntryTopUSD.Valid || !arb.Spread.ExitTopUSD.Valid {
				t.Fatalf("spread = %+v, want long bybit with both values", arb.Spread)
			}
			assertDecimalEqual(t, "entry", d("25045"), arb.Spread.EntryTopUSD.Decimal)
			assertDecimalEqual(t, "exit", d("14997"), arb.Spread.ExitTopUSD.Decimal)
		}
	})

	t.Run("funding", func(t *testing.T) {
		st := newMockStore()
		st.tickers["binance"], st.tickers["bybit"] = []domain.Ticker{binance}, []domain.Ticker{bybit}
		st.markets["binance"] = []domain.Market{makeMarket("binance", sym)}
		st.markets["bybit"] = []domain.Market{makeMarket("bybit", sym)}
		st.fundingRates["binance"] = []domain.FundingRate{makeFundingRate("binance", sym, "0.0003", 8)}
		st.fundingRates["bybit"] = []domain.FundingRate{makeFundingRate("bybit", sym, "0.0001", 8)}
		if err := NewCalculator(st, slog.Default()).Recompute(context.Background(), exchanges); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		if len(st.arbitrages) != 1 {
			t.Fatalf("arbitrages = %d, want 1", len(st.arbitrages))
		}
		for _, arb := range st.arbitrages {
			f := arb.Funding
			if f.Long.ExchangeID != "bybit" || !f.EntryTopUSD.Valid || !f.ExitTopUSD.Valid {
				t.Fatalf("funding = %+v, want long bybit with both values", f)
			}
			assertDecimalEqual(t, "entry", d("25045"), f.EntryTopUSD.Decimal)
			assertDecimalEqual(t, "exit", d("14997"), f.ExitTopUSD.Decimal)
		}
	})
}
