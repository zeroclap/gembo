package arbitrage

// The exit spread and the book round trip that both calculators serve (issue
// #236). The expected values are worked out here from the quotes, not by the
// code under test: a funding pair with a long leg of 100.00 / 100.10 and a
// short leg of 100.50 / 100.80, and a spread pair that buys on 99.90 / 100.00
// and sells on 100.40 / 100.60.

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage/recommend"
)

// is4 checks a figure that has to be there, to four places.
func is4[T figure](t *testing.T, name string, got T, want string) {
	t.Helper()
	if v := known(t, name, got); v.StringFixed(4) != want {
		t.Errorf("%s = %s, want %s", name, v.StringFixed(4), want)
	}
}

// monitorsExitSpread is what the spread monitor and a spread position's target
// and stop-loss measure for the same two quotes: an opportunity and a position
// cannot disagree.
func monitorsExitSpread(t *testing.T, long, short domain.Ticker) decimal.Decimal {
	t.Helper()
	want, err := domain.ExitSpreadPct(&long, &short, time.Now(), domain.DefaultQualityPolicy())
	if err != nil {
		t.Fatalf("exit spread of the quotes: %v", err)
	}
	return want
}

// Whichever of the two venues is long, the exit spread is that of the long leg's
// bid and the short leg's ask, and the book round trip is what the entry gives
// up to it.
func TestFundingOpportunityServesTheExitSpread(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	for name, longIsFirst := range map[string]bool{
		"the long leg is the first venue":  true,
		"the long leg is the second venue": false,
	} {
		t.Run(name, func(t *testing.T) {
			long, short := pinnedQuote("bybit", sym, "100.00", "100.10"), pinnedQuote("binance", sym, "100.50", "100.80")
			dataA, dataB := pinnedPair(sym, "binance", "0.0005", short, "bybit", "0.0001", long)
			if longIsFirst {
				long.ExchangeID, short.ExchangeID = "binance", "bybit"
				dataA, dataB = pinnedPair(sym, "binance", "0.0001", long, "bybit", "0.0005", short)
			}
			arb := NewCalculator(nil, nil).computePair(sym, "binance", "bybit", dataA, dataB, time.Now().UTC())
			if arb == nil {
				t.Fatal("no opportunity")
			}
			f := arb.Funding
			is4(t, "open spread", f.OpenSpread, "0.3988")
			is4(t, "exit spread", f.ExitSpread, "0.7968")
			is4(t, "book round trip", f.BookRoundTripPct, "-0.3980")
			if got, want := known(t, "book round trip", f.BookRoundTripPct), f.OpenSpread.Sub(f.ExitSpread.Decimal); !got.Equal(want) {
				t.Errorf("book round trip %s is not open spread less exit spread, %s", got, want)
			}
			if !f.ExitSpread.Decimal.GreaterThan(f.OpenSpread) {
				t.Errorf("exit spread %s is not above the open spread %s", f.ExitSpread.Decimal, f.OpenSpread)
			}
			if want := monitorsExitSpread(t, long, short); !f.ExitSpread.Decimal.Equal(want) {
				t.Errorf("exit spread %s, but the spread monitor measures %s", f.ExitSpread.Decimal, want)
			}
		})
	}
}

// The buy venue is the long leg: closing sells there at its bid and buys back on
// the sell venue at its ask, whichever of the pair that is.
func TestSpreadOpportunityServesTheExitSpread(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	for name, buyIsFirst := range map[string]bool{
		"buy on the first venue":  true,
		"buy on the second venue": false,
	} {
		t.Run(name, func(t *testing.T) {
			buy, sell := pinnedQuote("bybit", sym, "99.90", "100.00"), pinnedQuote("binance", sym, "100.40", "100.60")
			buyEx, sellEx := "bybit", "binance"
			dataA, dataB := pinnedPair(sym, "binance", "0.0001", sell, "bybit", "0.0001", buy)
			if buyIsFirst {
				buyEx, sellEx = "binance", "bybit"
				buy.ExchangeID, sell.ExchangeID = buyEx, sellEx
				dataA, dataB = pinnedPair(sym, "binance", "0.0001", buy, "bybit", "0.0001", sell)
			}
			arb := NewSpreadCalculator(nil, nil).computeSpreadPair(sym, "binance", "bybit", dataA, dataB, time.Now().UTC())
			if arb == nil {
				t.Fatal("no opportunity")
			}
			s := arb.Spread
			if s.BuyExchangeID != buyEx || s.SellExchangeID != sellEx {
				t.Fatalf("buy %s, sell %s, want buy %s, sell %s", s.BuyExchangeID, s.SellExchangeID, buyEx, sellEx)
			}
			// The two prices that closing uses are each venue's own.
			if s.BuyBid.String() != "99.9" || s.SellAsk.String() != "100.6" {
				t.Errorf("buy bid %s, sell ask %s, want the buy venue's bid 99.9 and the sell venue's ask 100.6", s.BuyBid, s.SellAsk)
			}
			is4(t, "spread", s.SpreadPct, "0.3992")
			is4(t, "exit spread", s.ExitSpreadPct, "0.6983")
			is4(t, "book round trip", s.BookRoundTripPct, "-0.2991")
			if got, want := known(t, "book round trip", s.BookRoundTripPct), s.SpreadPct.Sub(s.ExitSpreadPct.Decimal); !got.Equal(want) {
				t.Errorf("book round trip %s is not spread less exit spread, %s", got, want)
			}
			if want := monitorsExitSpread(t, buy, sell); !s.ExitSpreadPct.Decimal.Equal(want) {
				t.Errorf("exit spread %s, but the spread monitor measures %s", s.ExitSpreadPct.Decimal, want)
			}
		})
	}
}

// Whatever it costs to close, the opportunity is recommended as it was: nothing
// ranks or recommends on the exit spread (the decisions of #160).
func TestExitFiguresDoNotChangeWhatIsRecommended(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	short, long := pinnedQuote("binance", sym, "100.50", "100.80"), pinnedQuote("bybit", sym, "100.00", "100.10")
	dataA, dataB := pinnedPair(sym, "binance", "0.0005", short, "bybit", "0.0001", long)
	f := NewCalculator(nil, nil).computePair(sym, "binance", "bybit", dataA, dataB, time.Now().UTC()).Funding
	before := recommend.Default().IsRecommended(f)
	for _, exit := range []string{"0.0001", "9", "-3"} {
		f.ExitSpread = decimal.NewNullDecimal(decimal.RequireFromString(exit))
		f.BookRoundTripPct = domain.BookRoundTrip(f.OpenSpread, f.ExitSpread)
		if got := recommend.Default().IsRecommended(f); got != before {
			t.Errorf("exit spread %s: recommended = %v, was %v", exit, got, before)
		}
	}
	f.ExitSpread, f.BookRoundTripPct = decimal.NullDecimal{}, decimal.NullDecimal{}
	if got := recommend.Default().IsRecommended(f); got != before {
		t.Errorf("no exit spread: recommended = %v, was %v", got, before)
	}
}

// What is stored carries both figures and the version of the second scheme, as
// the worker writes it.
func TestRecomputeStoresTheExitSpread(t *testing.T) {
	const sym = "BTC/USDT:USDT"
	ctx := context.Background()

	fst := newMockStore()
	fst.tickers["binance"] = []domain.Ticker{pinnedQuote("binance", sym, "100.50", "100.80")}
	fst.tickers["bybit"] = []domain.Ticker{pinnedQuote("bybit", sym, "100.00", "100.10")}
	fst.fundingRates["binance"] = []domain.FundingRate{makeFundingRate("binance", sym, "0.0005", 8)}
	fst.fundingRates["bybit"] = []domain.FundingRate{makeFundingRate("bybit", sym, "0.0001", 8)}
	fst.markets["binance"] = []domain.Market{makeMarket("binance", sym)}
	fst.markets["bybit"] = []domain.Market{makeMarket("bybit", sym)}
	if err := NewCalculator(fst, slog.Default()).Recompute(ctx, []string{"binance", "bybit"}); err != nil {
		t.Fatalf("funding recompute: %v", err)
	}
	if len(fst.arbitrages) != 1 {
		t.Fatalf("stored %d funding opportunities, want 1", len(fst.arbitrages))
	}
	for _, arb := range fst.arbitrages {
		if !strings.HasPrefix(arb.Version, "v2:") {
			t.Errorf("funding version %q, want the v2 scheme", arb.Version)
		}
		is4(t, "stored exit spread", arb.Funding.ExitSpread, "0.7968")
		is4(t, "stored book round trip", arb.Funding.BookRoundTripPct, "-0.3980")
	}

	sst := newSpreadMockStore()
	sst.tickers["binance"] = []domain.Ticker{pinnedQuote("binance", sym, "99.90", "100.00")}
	sst.tickers["bybit"] = []domain.Ticker{pinnedQuote("bybit", sym, "100.40", "100.60")}
	sst.markets["binance"] = []domain.Market{makeMarket("binance", sym)}
	sst.markets["bybit"] = []domain.Market{makeMarket("bybit", sym)}
	if err := NewSpreadCalculator(sst, slog.Default()).Recompute(ctx, []string{"binance", "bybit"}); err != nil {
		t.Fatalf("spread recompute: %v", err)
	}
	if len(sst.spreads) != 1 {
		t.Fatalf("stored %d spread opportunities, want 1", len(sst.spreads))
	}
	for _, arb := range sst.spreads {
		if !strings.HasPrefix(arb.Version, "v2:") {
			t.Errorf("spread version %q, want the v2 scheme", arb.Version)
		}
		is4(t, "stored exit spread", arb.Spread.ExitSpreadPct, "0.6983")
		is4(t, "stored book round trip", arb.Spread.BookRoundTripPct, "-0.2991")
	}

	// A change of a closing quote alone, the one the entry does not use, is a
	// new version of the offer: the exit spread moved.
	was := ""
	for _, arb := range sst.spreads {
		was = arb.Version
	}
	sst.tickers["binance"] = []domain.Ticker{pinnedQuote("binance", sym, "99.80", "100.00")}
	if err := NewSpreadCalculator(sst, slog.Default()).Recompute(ctx, []string{"binance", "bybit"}); err != nil {
		t.Fatalf("spread recompute: %v", err)
	}
	for _, arb := range sst.spreads {
		if arb.Version == was {
			t.Errorf("version %s did not change when the buy venue's bid did", was)
		}
	}
}
