package gembocli

import (
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func topValue(s string) decimal.NullDecimal {
	if s == "" {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(decimalOf(s))
}

func TestTopText(t *testing.T) {
	for value, want := range map[string]string{
		"": "—", "0": "0", "4.78": "4", "950.7": "950", "999.999": "999", "1000": "1k",
		// Rounded down: a row is never shown with more than -min-top-usd saw.
		"9999": "9.99k", "38512.3": "38.5k", "236000.9": "236k", "999999": "999k",
		"1040000": "1.04M", "12345678": "12.3M", "2500000000": "2.5B",
	} {
		if got := topText(topValue(value)); got != want {
			t.Errorf("topText(%q) = %q, want %q", value, got, want)
		}
	}
}

// topAPI has a row of each kind with $38,512 to go in, one with $950 and one
// where a size is unknown.
func topAPI(t *testing.T) *fakeAPI {
	t.Helper()
	funding := func(symbol, entry, exit string) Arbitrage {
		a := fundingOpp(symbol, "bybit", "okx", "20", "18", true, time.Second)
		a.Funding.EntryTopUSD, a.Funding.ExitTopUSD = topValue(entry), topValue(exit)
		return a
	}
	spread := func(symbol, entry, exit string) Arbitrage {
		a := spreadOpp(symbol, "bybit", "okx", "0.31", "0.22", "0.09", time.Second)
		a.Spread.EntryTopUSD, a.Spread.ExitTopUSD = topValue(entry), topValue(exit)
		return a
	}
	f := newFakeAPI(t)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, []Arbitrage{
		funding("DEEP/USDT:USDT", "38512", "236000"), funding("THIN/USDT:USDT", "950", ""), funding("UNKNOWN/USDT:USDT", "", "50000"),
	})
	f.onData("GET /v1/arbitrage/spread", http.StatusOK, []Arbitrage{
		spread("DEEP/USDT:USDT", "38512", "236000"), spread("THIN/USDT:USDT", "950", ""), spread("UNKNOWN/USDT:USDT", "", "50000"),
	})
	return f
}

func TestOpportunitiesShowTheTopOfBook(t *testing.T) {
	for _, kind := range []string{"funding", "spread"} {
		t.Run(kind, func(t *testing.T) {
			f := topAPI(t)
			r := f.run("", "opportunities", kind)
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout,
				"top $ 38.5k to go in, 236k to come out (both legs, at the quoted prices)",
				"top $ 950 to go in, — to come out",
				"top $ — to go in, 50k to come out")

			// One line per row holds the value to go in only.
			r = f.run("", "opportunities", kind, "-short")
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, "TOP $", "38.5k", "950", "—")
			mustNotContain(t, "stdout", r.stdout, "236k")
		})
	}
}

func TestOpportunitiesMinTopUSD(t *testing.T) {
	for name, tc := range map[string]struct {
		min  string
		want []string
	}{
		"not given":              {"", []string{"DEEP/USDT:USDT", "THIN/USDT:USDT", "UNKNOWN/USDT:USDT"}},
		"at least the value":     {"950", []string{"DEEP/USDT:USDT", "THIN/USDT:USDT"}},
		"above the thin one":     {"950.01", []string{"DEEP/USDT:USDT"}},
		"an unknown is not 0":    {"0", []string{"DEEP/USDT:USDT", "THIN/USDT:USDT"}},
		"only the way in counts": {"40000", []string{}},
	} {
		for _, kind := range []string{"funding", "spread"} {
			t.Run(name+", "+kind, func(t *testing.T) {
				args := []string{"-json", "opportunities", kind}
				if tc.min != "" {
					args = append(args, "-min-top-usd", tc.min)
				}
				r := topAPI(t).run("", args...)
				wantCode(t, r, 0)
				if got := shownSymbols(t, r); !sameList(got, tc.want) {
					t.Errorf("rows = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

func TestTickerShowsTheSizesAtItsPrices(t *testing.T) {
	f := newFakeAPI(t)
	sized := tickerOf("okx", "BTC/USDT:USDT", "61000.1", "61000.5", time.Second)
	sized.BidQty = topValue("6.6055")
	f.onData("GET /v1/exchanges/{exchange}/tickers/{symbol}", http.StatusOK, sized)

	r := f.run("", "tickers", "okx", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	// A size that is not known is not shown, rather than shown as 0.
	mustContain(t, "stdout", r.stdout, "bid         61000.1, size 6.6055\n", "ask         61000.5\n")
}
