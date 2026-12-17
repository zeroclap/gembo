package gembocli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// fundingOpp is a funding opportunity as of apiNow. The long leg is on
// longEx and the short on shortEx; the quotes were made quoteAge ago, the
// funding rates 30 seconds ago, and the whole was computed 3 seconds ago.
func fundingOpp(symbol, longEx, shortEx, apr, netAPR string, recommended bool, quoteAge time.Duration) Arbitrage {
	quote := QuoteTimes{ReceivedAt: apiNow.Add(-quoteAge)}
	if quoteAge >= 0 {
		quote.SourceTime = apiNow.Add(-quoteAge)
	}
	return Arbitrage{
		Type: ArbitrageTypeFunding, Symbol: symbol, UpdatedAt: apiNow.Add(-3 * time.Second),
		Key: "funding|" + symbol + "|" + longEx + "|" + shortEx, Version: "v1:" + netAPR,
		Funding: &FundingArbitrage{
			Long: ArbitrageLeg{
				ExchangeID: longEx, FundingRate: decimalOf("0.00005"), IntervalHours: 8, NextFundingAt: apiNow.Add(2 * time.Hour),
				Bid: decimalOf("61000.1"), Ask: decimalOf("61000.5"), MarkPrice: decimalOf("61000.3"), TakerFeePct: decimalOf("0.055"),
				Quote: quote, FundingFetchedAt: apiNow.Add(-30 * time.Second),
			},
			Short: ArbitrageLeg{
				ExchangeID: shortEx, FundingRate: decimalOf("0.00015"), IntervalHours: 4, NextFundingAt: apiNow.Add(2 * time.Hour),
				Bid: decimalOf("61020"), Ask: decimalOf("61020.4"), MarkPrice: decimalOf("61020.2"), TakerFeePct: decimalOf("0.05"),
				Quote: quote, FundingFetchedAt: apiNow.Add(-30 * time.Second),
			},
			NetRate8h: decimalOf("0.0003"), APR: decimalOf(apr), OpenSpread: decimalOf("0.0311"),
			Fees:        ArbitrageFees{RoundTripFeesPct: decimalOf("0.21"), NetAPRAfterFees: decimalOf(netAPR)},
			NextPayment: NextPaymentInfo{ExchangeID: "both", Side: "long", PaymentPct: decimalOf("0.0001"), At: apiNow.Add(2 * time.Hour), TimeUntilSecs: 7200},
			Recommended: recommended,
		},
	}
}

func spreadOpp(symbol, buyEx, sellEx, spread, fees, net string, quoteAge time.Duration) Arbitrage {
	quote := QuoteTimes{SourceTime: apiNow.Add(-quoteAge), ReceivedAt: apiNow.Add(-quoteAge)}
	return Arbitrage{
		Type: ArbitrageTypeSpread, Symbol: symbol, UpdatedAt: apiNow.Add(-3 * time.Second),
		Key: "spread|" + symbol + "|" + buyEx + "|" + sellEx, Version: "v1:" + net,
		Spread: &SpreadArbitrage{
			BuyExchangeID: buyEx, SellExchangeID: sellEx, BuyAsk: decimalOf("61000.5"), SellBid: decimalOf("61190"),
			BuyQuote: quote, SellQuote: quote,
			SpreadPct: decimalOf(spread), Fees: SpreadArbitrageFees{RoundTripFeesPct: decimalOf(fees)}, NetSpreadPct: decimalOf(net),
		},
	}
}

// fundingRows has an unknown quote time on the third row, and a row with no
// funding body at the end.
func fundingRows() []Arbitrage {
	unknown := fundingOpp("1000PEPE/USDT:USDT", "okx", "bybit", "8", "6", true, 0)
	unknown.Funding.Long.Quote, unknown.Funding.Short.Quote = QuoteTimes{}, QuoteTimes{}
	return []Arbitrage{
		fundingOpp("BTC/USDT:USDT", "bybit", "okx", "20.5", "18.2", true, 2*time.Second),
		fundingOpp("ETH/USDT:USDT", "gate", "binance", "12", "10", false, 15*time.Second),
		unknown,
		fundingOpp("WBTC/USDT:USDT", "bybit", "binance", "5", "3", true, time.Second),
		{Type: ArbitrageTypeFunding, Symbol: "BROKEN/USDT:USDT", UpdatedAt: apiNow},
	}
}

func spreadRows() []Arbitrage {
	return []Arbitrage{
		spreadOpp("BTC/USDT:USDT", "bybit", "okx", "0.31", "0.22", "0.09", 2*time.Second),
		spreadOpp("ETH/USDT:USDT", "gate", "binance", "0.1", "0.22", "-0.12", 20*time.Second),
		{Type: ArbitrageTypeSpread, Symbol: "BROKEN/USDT:USDT", UpdatedAt: apiNow},
	}
}

func opportunitiesAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, fundingRows())
	f.onData("GET /v1/arbitrage/spread", http.StatusOK, spreadRows())
	return f
}

// shownSymbols are the symbols of the rows that -json printed.
func shownSymbols(t *testing.T, r result) []string {
	t.Helper()
	var rows []Arbitrage
	if err := json.Unmarshal([]byte(r.stdout), &rows); err != nil {
		t.Fatalf("stdout is not a list of opportunities: %v\n%s\nstderr:\n%s", err, r.stdout, r.stderr)
	}
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = row.Symbol
	}
	return out
}

func sameList(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestOpportunitiesFundingShowsBothLegsAndTheCommandThatOpensIt(t *testing.T) {
	f := opportunitiesAPI(t)
	r := f.run("", "opportunities", "funding", "-symbol", "BTC")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Funding opportunities on "+f.srv.URL, "highest APR first", "2020-03-01T10:00:00Z",
		"1. BTC/USDT:USDT", "long bybit, short okx", "RECOMMENDED",
		"APR 20.5%", "net APR after fees 18.2% (round trip 0.21%)", "net rate 0.03% per 8h", "open spread 0.0311%",
		// 0.0001 of the size is 0.01%, for both legs, in two hours.
		"next payment 2020-03-01T12:00:00Z (in 2h 0m), on both legs together: +0.01% of the size",
		"LEG", "EXCHANGE", "BID", "ASK", "MARK", "FUNDING RATE", "INTERVAL", "NEXT FUNDING", "TAKER FEE", "QUOTE AGE", "FUNDING AGE",
		"61000.1", "61000.5", "61000.3", "0.005%", "8h", "0.055%",
		"61020", "61020.4", "61020.2", "0.015%", "4h", "0.05%",
		"2s", "30s", "computed 3s ago",
		"open: gembo -api "+f.srv.URL+" positions open -symbol BTC/USDT:USDT -long bybit -short okx -size SIZE")
	// A base coin is that coin, and no other coin that ends in its letters.
	mustNotContain(t, "stdout", r.stdout, "WBTC", "ETH/USDT", "-target-spread")
	if got := f.asked(); len(got) != 1 || got[0].Method != http.MethodGet || got[0].Path != "/v1/arbitrage/funding?limit=500" {
		t.Fatalf("requests = %+v, want one read of the first page of the funding route and nothing else", got)
	}
}

func TestOpportunitiesFundingFilters(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want []string
	}{
		"none":                    {nil, []string{"BTC/USDT:USDT", "ETH/USDT:USDT", "1000PEPE/USDT:USDT", "WBTC/USDT:USDT"}},
		"an exchange on a leg":    {[]string{"-exchange", "okx"}, []string{"BTC/USDT:USDT", "1000PEPE/USDT:USDT"}},
		"an exchange, upper case": {[]string{"-exchange", "BINANCE"}, []string{"ETH/USDT:USDT", "WBTC/USDT:USDT"}},
		"the whole symbol":        {[]string{"-symbol", "eth/usdt:usdt"}, []string{"ETH/USDT:USDT"}},
		"a base coin":             {[]string{"-symbol", "btc"}, []string{"BTC/USDT:USDT"}},
		"recommended":             {[]string{"-recommended"}, []string{"BTC/USDT:USDT", "1000PEPE/USDT:USDT", "WBTC/USDT:USDT"}},
		"a minimum APR":           {[]string{"-min-apr", "12"}, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}},
		"a minimum net APR":       {[]string{"-min-net-apr", "10.5"}, []string{"BTC/USDT:USDT"}},
		"a negative minimum":      {[]string{"-min-apr", "-1"}, []string{"BTC/USDT:USDT", "ETH/USDT:USDT", "1000PEPE/USDT:USDT", "WBTC/USDT:USDT"}},
		// ETH's quotes are 15 s old and PEPE's have no time of their own.
		"a maximum age":     {[]string{"-max-age", "10s"}, []string{"BTC/USDT:USDT", "WBTC/USDT:USDT"}},
		"a looser age":      {[]string{"-max-age", "20s"}, []string{"BTC/USDT:USDT", "ETH/USDT:USDT", "WBTC/USDT:USDT"}},
		"all of them":       {[]string{"-exchange", "bybit", "-recommended", "-min-apr", "6", "-max-age", "10s"}, []string{"BTC/USDT:USDT"}},
		"a limit":           {[]string{"-limit", "2"}, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}},
		"a limit after one": {[]string{"-recommended", "-limit", "1"}, []string{"BTC/USDT:USDT"}},
		"nothing matches":   {[]string{"-min-apr", "100"}, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			f := opportunitiesAPI(t)
			r := f.run("", append([]string{"-json", "opportunities", "funding"}, tc.args...)...)
			wantCode(t, r, 0)
			if got := shownSymbols(t, r); !sameList(got, tc.want) {
				t.Errorf("rows = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpportunitiesJSONKeepsWhatTheAPIWroteAndEveryRowUnlessLimited(t *testing.T) {
	f := newFakeAPI(t)
	rows := make([]map[string]any, 0, 25)
	for i := range 25 {
		raw, err := json.Marshal(fundingOpp(fmt.Sprintf("C%02d/USDT:USDT", i), "bybit", "okx", "10", "8", true, time.Second))
		if err != nil {
			t.Fatal(err)
		}
		row := map[string]any{}
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		row["a_field_the_cli_does_not_know"] = "kept"
		rows = append(rows, row)
	}
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, rows)

	// The default cut-off is for a screen: a script gets every row.
	r := f.run("", "-json", "opportunities", "funding")
	wantCode(t, r, 0)
	if got := shownSymbols(t, r); len(got) != 25 {
		t.Fatalf("rows = %d, want all 25", len(got))
	}
	mustContain(t, "stdout", r.stdout, `"a_field_the_cli_does_not_know": "kept"`)

	r = f.run("", "-json", "opportunities", "funding", "-limit", "3")
	wantCode(t, r, 0)
	if got := shownSymbols(t, r); len(got) != 3 {
		t.Fatalf("rows = %d, want 3 as asked", len(got))
	}
	r = f.run("", "-json", "opportunities", "funding", "-limit", "0")
	wantCode(t, r, 0)
	if got := shownSymbols(t, r); len(got) != 25 {
		t.Fatalf("rows = %d, want all 25", len(got))
	}

	// On a screen the default is twenty, and it says that it cut the list.
	r = f.run("", "opportunities", "funding", "-short")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "showing 20 of 25 matching (25 in all): -limit 0 shows every row", "C19/USDT:USDT")
	mustNotContain(t, "stdout", r.stdout, "C20/USDT:USDT")
	r = f.run("", "opportunities", "funding", "-short", "-limit", "0")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "C24/USDT:USDT")
	mustNotContain(t, "stdout", r.stdout, "showing")
}

func TestOpportunitiesFundingShortIsOneLinePerRow(t *testing.T) {
	f := opportunitiesAPI(t)
	r := f.run("", "opportunities", "funding", "-short", "-exchange", "okx")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "SYMBOL", "LONG", "SHORT", "APR", "NET APR", "NET RATE 8H", "OPEN SPREAD", "NEXT PAYMENT", "QUOTE AGE", "REC",
		"BTC/USDT:USDT", "20.5%", "18.2%", "0.03%", "2020-03-01T12:00:00Z", "2s", "yes",
		"2 matching of 4 in all")
	mustNotContain(t, "stdout", r.stdout, "BID", "open:", "RECOMMENDED")
	var rowsWithSymbols int
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.Contains(line, "/USDT:USDT") && !strings.HasPrefix(line, "Funding") {
			rowsWithSymbols++
		}
	}
	if rowsWithSymbols != 2 {
		t.Errorf("lines with a symbol = %d, want 2 (one per row):\n%s", rowsWithSymbols, r.stdout)
	}
	// 1000PEPE has quotes with no time of their own: its age is not guessed.
	mustContain(t, "stdout", r.stdout, "1000PEPE/USDT:USDT")
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.Contains(line, "1000PEPE") && !strings.Contains(line, "?") {
			t.Errorf("a row whose quote has no time shows an age: %q", line)
		}
	}
}

func TestOpportunitiesLeavesOutARowWithNoBodyAndSaysSo(t *testing.T) {
	f := opportunitiesAPI(t)
	r := f.run("", "opportunities", "funding")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "1 row(s) without the funding data the API should hold were left out")
	mustNotContain(t, "stdout", r.stdout, "BROKEN")
	r = f.run("", "-json", "opportunities", "funding")
	wantCode(t, r, 0)
	mustNotContain(t, "stdout", r.stdout, "BROKEN")
}

func TestOpportunitiesWithNoneOrNoMatch(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, []Arbitrage{})
	r := f.run("", "opportunities", "funding")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "none: the API holds no funding opportunity")
	r = f.run("", "-json", "opportunities", "funding")
	wantCode(t, r, 0)
	if strings.TrimSpace(r.stdout) != "[]" {
		t.Errorf("stdout = %q, want an empty list", r.stdout)
	}

	f = opportunitiesAPI(t)
	r = f.run("", "opportunities", "funding", "-min-apr", "99")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "none match the filters (4 in all)")
}

// A quote's age is the API's own time less the quote's, so a clock on this
// machine that is wrong changes nothing.
func TestOpportunitiesAgesAreAsOfTheAPIsClock(t *testing.T) {
	f := opportunitiesAPI(t)
	r := runCLI(t, "", map[string]string{envConfigDir: signedInDir(t, f.srv.URL)}, f.against("opportunities", "funding", "-symbol", "ETH")...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "15s")
}

func TestOpportunitiesWithoutATimeOnTheReplyHideEverythingByAge(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/arbitrage/funding", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": fundingRows(), "error": nil})
	})
	r := f.run("", "-json", "opportunities", "funding", "-max-age", "1h")
	wantCode(t, r, 0)
	if got := shownSymbols(t, r); len(got) != 0 {
		t.Errorf("rows = %v, want none: with no time to measure by, no age is known", got)
	}
	r = f.run("", "opportunities", "funding", "-symbol", "BTC")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "?")
}

func TestOpportunitiesHintsAreSafeToPaste(t *testing.T) {
	f := newFakeAPI(t)
	row := fundingOpp("A B'C/USDT:USDT", "by bit", "okx", "10", "8", true, time.Second)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, []Arbitrage{row})
	r := f.run("", "opportunities", "funding")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, `-symbol 'A B'\''C/USDT:USDT' -long 'by bit' -short okx`)

	for in, want := range map[string]string{
		"BTC/USDT:USDT":      "BTC/USDT:USDT",
		"1000PEPE/USDT:USDT": "1000PEPE/USDT:USDT",
		"a;b":                "'a;b'",
		"$(x)":               "'$(x)'",
		"a\x1bb":             "'a?b'",
	} {
		if got := shellWord(in); got != want {
			t.Errorf("shellWord(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOpportunitiesSpreadShowsBothPricesAndTheCommandThatOpensIt(t *testing.T) {
	f := opportunitiesAPI(t)
	r := f.run("", "opportunities", "spread", "-symbol", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Spread opportunities on "+f.srv.URL, "highest net spread first",
		"1. BTC/USDT:USDT", "buy (long) bybit, sell (short) okx",
		"spread 0.31%, round-trip fees 0.22%, net spread 0.09%",
		"SIDE", "PRICE", "QUOTE AGE", "ask 61000.5", "bid 61190", "2s", "computed 3s ago",
		// A position with no target or stop-loss would be a funding position.
		"open: gembo -api "+f.srv.URL+" positions open -symbol BTC/USDT:USDT -long bybit -short okx -size SIZE -target-spread TARGET -stop-loss-spread STOP")
	mustNotContain(t, "stdout", r.stdout, "ETH/USDT", "BROKEN")
	if got := f.asked(); len(got) != 1 || got[0].Path != "/v1/arbitrage/spread?limit=500" {
		t.Fatalf("requests = %+v, want one read of the first page of the spread route", got)
	}
}

func TestOpportunitiesSpreadFilters(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want []string
	}{
		"none":                  {nil, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}},
		"an exchange":           {[]string{"-exchange", "binance"}, []string{"ETH/USDT:USDT"}},
		"a minimum spread":      {[]string{"-min-spread", "0.2"}, []string{"BTC/USDT:USDT"}},
		"a minimum net spread":  {[]string{"-min-net-spread", "0"}, []string{"BTC/USDT:USDT"}},
		"a negative net spread": {[]string{"-min-net-spread", "-1"}, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}},
		"a maximum age":         {[]string{"-max-age", "10s"}, []string{"BTC/USDT:USDT"}},
		"a base coin":           {[]string{"-symbol", "ETH"}, []string{"ETH/USDT:USDT"}},
		"a limit":               {[]string{"-limit", "1"}, []string{"BTC/USDT:USDT"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := opportunitiesAPI(t)
			r := f.run("", append([]string{"-json", "opportunities", "spread"}, tc.args...)...)
			wantCode(t, r, 0)
			if got := shownSymbols(t, r); !sameList(got, tc.want) {
				t.Errorf("rows = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpportunitiesSpreadShort(t *testing.T) {
	f := opportunitiesAPI(t)
	r := f.run("", "opportunities", "spread", "-short")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "SYMBOL", "BUY (LONG)", "SELL (SHORT)", "BUY ASK", "SELL BID", "SPREAD", "FEES", "NET SPREAD", "QUOTE AGE",
		"BTC/USDT:USDT", "0.31%", "0.22%", "0.09%", "ETH/USDT:USDT", "-0.12%", "20s")
	mustNotContain(t, "stdout", r.stdout, "open:")
}

func TestOpportunitiesRefusesAWrongCommandLineBeforeAnythingIsSent(t *testing.T) {
	for name, args := range map[string][]string{
		"no subcommand":                  {},
		"an unknown subcommand":          {"arbitrage"},
		"an argument":                    {"funding", "BTC"},
		"a minimum that is not a number": {"funding", "-min-apr", "high"},
		"a net minimum that is not one":  {"funding", "-min-net-apr", "1,5"},
		"a spread minimum, not a number": {"spread", "-min-net-spread", "x"},
		"a negative limit":               {"funding", "-limit", "-1"},
		"a negative age":                 {"funding", "-max-age", "-1s"},
		"an age with no unit":            {"funding", "-max-age", "10"},
		"recommended is for funding":     {"spread", "-recommended"},
		"min-apr is for funding":         {"spread", "-min-apr", "1"},
		"min-spread is for spread":       {"funding", "-min-spread", "1"},
		"a paid minimum, not a number":   {"funding", "-min-paid-apr-7d", "x"},
		"a negative count against":       {"funding", "-max-against-7d", "-1"},
		"a count against, not a number":  {"funding", "-max-against-7d", "few"},
		"a top minimum, not a number":    {"funding", "-min-top-usd", "10k"},
		"an unknown sort":                {"funding", "-sort", "paid24h"},
		"sort is for funding":            {"spread", "-sort", "apr"},
		"no sort by book RT on spread":   {"spread", "-sort", "book-rt"},
		"a book RT minimum, no number":   {"funding", "-min-book-rt", "cheap"},
		"a spread book RT minimum, same": {"spread", "-min-book-rt", "x"},
		"complete-only is for funding":   {"spread", "-complete-only"},
	} {
		t.Run(name, func(t *testing.T) {
			f := opportunitiesAPI(t)
			wantCode(t, f.run("", append([]string{"opportunities"}, args...)...), 2)
			if len(f.calls) != 0 {
				t.Fatalf("requests = %+v, want none", f.calls)
			}
		})
	}
}

func TestOpportunitiesNeedASession(t *testing.T) {
	f := opportunitiesAPI(t)
	r := f.runSignedOut("", "opportunities", "funding")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in")
	if len(f.calls) != 0 {
		t.Fatalf("requests = %+v, want none", f.calls)
	}
}

func TestSymbolMatches(t *testing.T) {
	for _, tc := range []struct {
		want, symbol string
		ok           bool
	}{
		{"BTC", "BTC/USDT:USDT", true},
		{"btc", "BTC/USDT:USDT", true},
		{"BTC/USDT:USDT", "BTC/USDT:USDT", true},
		{"BTC/USDT", "BTC/USDT:USDT", false},
		{"BTC", "WBTC/USDT:USDT", false},
		{"TC", "BTC/USDT:USDT", false},
		{"USDT", "BTC/USDT:USDT", false},
		{"BTC", "BTC", true},
	} {
		if got := symbolMatches(tc.want, tc.symbol); got != tc.ok {
			t.Errorf("symbolMatches(%q, %q) = %v, want %v", tc.want, tc.symbol, got, tc.ok)
		}
	}
}
