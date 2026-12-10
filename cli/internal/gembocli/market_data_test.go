package gembocli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// tickerOf is a ticker as the API serves it, with a quote made age before apiNow.
func tickerOf(exchange, symbol, bid, ask string, age time.Duration) TickerView {
	return TickerView{
		Ticker: Ticker{
			ExchangeID: exchange, Symbol: symbol, Price: decimalOf(ask), Bid: decimalOf(bid), Ask: decimalOf(ask),
			High24h: decimalOf("62000"), Low24h: decimalOf("59000"), Volume24h: decimalOf("1234.5"),
			SourceTime: apiNow.Add(-age), QuoteReceivedAt: apiNow.Add(-age),
		},
		AgeMs: age.Milliseconds(), Valid: true,
	}
}

func fundingRateOf(exchange, symbol, rate string, age time.Duration) FundingRateView {
	return FundingRateView{
		FundingRate: FundingRate{
			ExchangeID: exchange, Symbol: symbol, Rate: decimalOf(rate), NextFundingTime: apiNow.Add(2 * time.Hour),
			IntervalHours: 8, MarkPrice: decimalOf("61000.3"), IndexPrice: decimalOf("60999.7"),
			UpdatedAt: apiNow.Add(-age), FetchedAt: apiNow.Add(-age),
		},
		AgeMs: age.Milliseconds(),
	}
}

func marketOf(symbol string) Market {
	return Market{
		ExchangeID: "bybit", Symbol: symbol, SettleAsset: "USDT", MarketType: "swap",
		TradingStatus: TradingStatusTrading, NativeStatus: "Trading", NativeID: "BTCUSDT", AssetClass: "crypto",
		TakerFee: decimalOf("0.00055"), MakerFee: decimalOf("0.0002"), ContractSize: decimalOf("1"),
		MinAmount: decimalOf("0.001"), AmountStep: decimalOf("0.002"), MinNotional: decimalOf("5"),
		UpdatedAt: apiNow.Add(-40 * time.Second),
	}
}

// onlyGets fails the test if anything but a GET was sent.
func onlyGets(t *testing.T, f *fakeAPI) {
	t.Helper()
	for _, c := range f.asked() {
		if c.Method != http.MethodGet {
			t.Errorf("a command that reads sent %s %s", c.Method, c.Path)
		}
	}
}

func TestExchangesListsWhatTheAPIServes(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/exchanges", http.StatusOK, []string{"okx", "bybit"})
	r := f.run("", "exchanges")
	wantCode(t, r, 0)
	if r.stdout != "bybit\nokx\n" {
		t.Errorf("stdout = %q", r.stdout)
	}
	r = f.run("", "-json", "exchanges")
	wantCode(t, r, 0)
	var ids []string
	if err := json.Unmarshal([]byte(r.stdout), &ids); err != nil || !sameList(ids, []string{"okx", "bybit"}) {
		t.Errorf("json = %s (%v)", r.stdout, err)
	}
	onlyGets(t, f)
}

func TestTickerShowsAStaleQuoteAndItsAge(t *testing.T) {
	f := newFakeAPI(t)
	stale := tickerOf("bybit", "BTC/USDT:USDT", "61000.1", "61000.5", 42*time.Second)
	stale.Stale = true
	f.onData("GET /v1/exchanges/{exchange}/tickers/{symbol}", http.StatusOK, stale)

	r := f.run("", "tickers", "Bybit", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Ticker BTC/USDT:USDT on bybit, from "+f.srv.URL, "as of 2020-03-01T10:00:00Z",
		"bid         61000.1", "ask         61000.5", "last        61000.5",
		"quote       42s old, STALE (no opportunity is built on it)",
		"venue time  2020-03-01T09:59:18Z",
		"24h         high 62000, low 59000, volume 1234.5, change -")
	// The symbol's slash is part of one segment of the path.
	if got := f.asked(); len(got) != 1 || got[0].Path != "/v1/exchanges/bybit/tickers/BTC%2FUSDT:USDT" {
		t.Errorf("requests = %+v", got)
	}
}

func TestTickerSaysWhetherAQuoteCanBeUsed(t *testing.T) {
	f := newFakeAPI(t)
	crossed := tickerOf("bybit", "BTC/USDT:USDT", "61001", "61000", time.Second)
	crossed.Valid, crossed.InvalidReason = false, "bid is not below ask"
	f.onData("GET /v1/exchanges/{exchange}/tickers/{symbol}", http.StatusOK, crossed)
	r := f.run("", "tickers", "bybit", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "quote       1s old, INVALID: bid is not below ask (no opportunity is built on it)")

	good := tickerOf("bybit", "BTC/USDT:USDT", "61000", "61001", 2*time.Second)
	good.Change24h = decimal.NewNullDecimal(decimalOf("1.5"))
	f.onData("GET /v1/exchanges/{exchange}/tickers/{symbol}", http.StatusOK, good)
	r = f.run("", "tickers", "bybit", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "quote       2s old, ok", "change +1.5%")
	mustNotContain(t, "stdout", r.stdout, "no opportunity")

	// A quote with no time of its own has no age to show.
	unknown := good
	unknown.SourceTime, unknown.Stale = time.Time{}, true
	f.onData("GET /v1/exchanges/{exchange}/tickers/{symbol}", http.StatusOK, unknown)
	r = f.run("", "tickers", "bybit", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "quote       ? old, STALE")
}

func TestASymbolTheVenueDoesNotListSaysWhatToLookAt(t *testing.T) {
	for command, what := range map[string]string{"markets": "market", "tickers": "ticker", "funding-rates": "funding rate"} {
		f := newFakeAPI(t)
		f.on("GET /v1/exchanges/{exchange}/"+command+"/{symbol}", func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusNotFound, "not_found", what+" not found")
		})
		r := f.run("", command, "bybit", "NOPE/USDT:USDT")
		wantCode(t, r, 1)
		mustContain(t, command+" stderr", r.stderr,
			what+" not found",
			"the API has no "+what+" for NOPE/USDT:USDT on bybit",
			fmt.Sprintf("gembo -api %s %s -symbol NOPE bybit", f.srv.URL, command),
			fmt.Sprintf("gembo -api %s exchanges", f.srv.URL))
		if r.stdout != "" {
			t.Errorf("%s: stdout = %q, want nothing", command, r.stdout)
		}
	}
}

func TestAnExchangeTheAPIDoesNotServeSaysWhereTheNamesAre(t *testing.T) {
	for _, command := range []string{"markets", "tickers", "funding-rates"} {
		f := newFakeAPI(t)
		f.on("GET /v1/exchanges/{exchange}/"+command, func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusNotFound, "not_found", "exchange not found")
		})
		r := f.run("", command, "nowhere")
		wantCode(t, r, 1)
		mustContain(t, command+" stderr", r.stderr, "exchange not found", "names the exchanges the API serves")
	}
}

func TestTickersOfAnExchangeAreFilteredSortedAndCut(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/exchanges/{exchange}/tickers", http.StatusOK, []TickerView{
		tickerOf("bybit", "WBTC/USDT:USDT", "60900", "60901", time.Second),
		tickerOf("bybit", "ETH/USDT:USDT", "3000", "3001", time.Second),
		tickerOf("bybit", "BTC/USDT:USDT", "61000", "61001", time.Second),
	})

	r := f.run("", "tickers", "-symbol", "btc", "bybit")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Tickers of bybit on "+f.srv.URL, "SYMBOL", "BID", "AGE", "QUOTE", "BTC/USDT:USDT", "WBTC/USDT:USDT", "2 matching of 3 in all")
	mustNotContain(t, "stdout", r.stdout, "ETH/USDT")
	if strings.Index(r.stdout, "\nBTC/USDT") > strings.Index(r.stdout, "\nWBTC/USDT") {
		t.Errorf("rows are not in the order of their symbols:\n%s", r.stdout)
	}

	r = f.run("", "tickers", "-limit", "1", "bybit")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "BTC/USDT:USDT", "showing 1 of 3 matching (3 in all): -limit 0 shows every one")
	mustNotContain(t, "stdout", r.stdout, "ETH/USDT")

	r = f.run("", "tickers", "-symbol", "DOGE", "bybit")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "none match -symbol (3 in all)")

	f.onData("GET /v1/exchanges/{exchange}/tickers", http.StatusOK, []TickerView{})
	r = f.run("", "tickers", "bybit")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "none: the API has no tickers here. Is market-data-collector running?")
	onlyGets(t, f)
}

func TestAListIsCutOnTheScreenButNotInJSONUnlessAsked(t *testing.T) {
	f := newFakeAPI(t)
	var rows []Market
	for i := range defaultListLimit + 5 {
		rows = append(rows, marketOf(fmt.Sprintf("C%02d/USDT:USDT", i)))
	}
	f.onData("GET /v1/exchanges/{exchange}/markets", http.StatusOK, rows)

	r := f.run("", "markets", "bybit")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "showing 20 of 25 matching (25 in all)")
	for args, want := range map[string]int{"": 25, "-limit 2": 2, "-limit 0": 25} {
		r = f.run("", append(append([]string{"-json", "markets"}, strings.Fields(args)...), "bybit")...)
		wantCode(t, r, 0)
		var got []Market
		if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || len(got) != want {
			t.Errorf("-json %q: %d rows (%v), want %d", args, len(got), err, want)
		}
	}
}

func TestTickersOfEveryExchange(t *testing.T) {
	f := newFakeAPI(t)
	stale := tickerOf("okx", "BTC/USDT:USDT", "61010", "61011", 75*time.Second)
	stale.Stale = true
	f.onData("GET /v1/tickers", http.StatusOK, []TickerRow{
		{Symbol: "ETH/USDT:USDT", Tickers: []TickerView{tickerOf("gate", "ETH/USDT:USDT", "3000", "3001", time.Second)}},
		{Symbol: "BTC/USDT:USDT", Tickers: []TickerView{stale, tickerOf("bybit", "BTC/USDT:USDT", "61000", "61001", time.Second)}},
	})
	r := f.run("", "tickers")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Tickers on "+f.srv.URL, "EXCHANGE", "61000", "61010", "gate", "STALE")
	if b, o := strings.Index(r.stdout, "bybit"), strings.Index(r.stdout, "okx"); b < 0 || o < b {
		t.Errorf("exchanges of a symbol are not in order:\n%s", r.stdout)
	}

	r = f.run("", "-json", "tickers", "-symbol", "ETH")
	wantCode(t, r, 0)
	var got []TickerRow
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || len(got) != 1 || got[0].Symbol != "ETH/USDT:USDT" {
		t.Errorf("json = %s (%v)", r.stdout, err)
	}
	onlyGets(t, f)
}

func TestMarketShowsTheLimitsTheOpenPreflightUses(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/exchanges/{exchange}/markets/{symbol}", http.StatusOK, marketOf("BTC/USDT:USDT"))
	r := f.run("", "markets", "bybit", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Market BTC/USDT:USDT on bybit, from "+f.srv.URL,
		"venue id        BTCUSDT", "type            swap, settles in USDT, asset class crypto",
		`trading status  trading (the venue says "Trading")`,
		"contract size   1", "min amount      0.001 contracts", "amount step     0.002 contracts",
		"min cost        -", "min notional    5", "fees            taker 0.055%, maker 0.02%", "stored          40s ago")
	mustNotContain(t, "stdout", r.stdout, "no opportunity")

	early := marketOf("NEW/USDT:USDT")
	early.TradingStatus, early.NativeStatus = "pre_market", ""
	f.onData("GET /v1/exchanges/{exchange}/markets/{symbol}", http.StatusOK, early)
	r = f.run("", "markets", "bybit", "NEW/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "trading status  pre_market: no opportunity is built on it")

	f.onData("GET /v1/exchanges/{exchange}/markets", http.StatusOK, []Market{marketOf("BTC/USDT:USDT")})
	r = f.run("", "markets", "bybit")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "TRADING STATUS", "CONTRACT SIZE", "MIN AMOUNT", "AMOUNT STEP", "MIN NOTIONAL", "TAKER FEE", "0.055%")
	onlyGets(t, f)
}

func TestFundingRateShowsRateIntervalNextTimeAndAge(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/exchanges/{exchange}/funding-rates/{symbol}", http.StatusOK, fundingRateOf("bybit", "BTC/USDT:USDT", "0.0001", 30*time.Second))
	r := f.run("", "funding-rates", "bybit", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Funding rate BTC/USDT:USDT on bybit, from "+f.srv.URL,
		"rate           0.01%, interval 8h", "next funding   2020-03-01T12:00:00Z (in 2h 0m)",
		"next rate      - (the venue's prediction)", "mark price     61000.3", "index price    60999.7", "fetched        30s ago")
	mustNotContain(t, "stdout", r.stdout, "STALE")

	old := fundingRateOf("bybit", "BTC/USDT:USDT", "-0.0002", 5*time.Minute)
	old.Stale, old.IntervalHours = true, 0
	f.onData("GET /v1/exchanges/{exchange}/funding-rates/{symbol}", http.StatusOK, old)
	r = f.run("", "funding-rates", "bybit", "BTC/USDT:USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "rate           -0.02%, interval ?", "fetched        5m ago, STALE (no opportunity is built on it)")

	f.onData("GET /v1/exchanges/{exchange}/funding-rates", http.StatusOK, []FundingRateView{
		fundingRateOf("bybit", "ETH/USDT:USDT", "0.0003", time.Second), old,
	})
	r = f.run("", "funding-rates", "bybit")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Funding rates of bybit on "+f.srv.URL, "RATE", "INTERVAL", "NEXT FUNDING", "MARK", "INDEX", "AGE", "0.03%", "-0.02%", "STALE")
	onlyGets(t, f)
}

func TestMarketDataJSONKeepsEveryFieldOfTheReply(t *testing.T) {
	// A field this build does not know is passed on, not dropped.
	row := map[string]any{"exchange_id": "bybit", "symbol": "BTC/USDT:USDT", "bid": "1", "ask": "2", "added_later": true}
	f := newFakeAPI(t)
	f.onData("GET /v1/exchanges/{exchange}/tickers/{symbol}", http.StatusOK, row)
	f.onData("GET /v1/exchanges/{exchange}/tickers", http.StatusOK, []any{row})
	f.onData("GET /v1/exchanges/{exchange}/markets/{symbol}", http.StatusOK, row)
	f.onData("GET /v1/exchanges/{exchange}/funding-rates", http.StatusOK, []any{row})
	for _, args := range [][]string{
		{"tickers", "bybit", "BTC/USDT:USDT"},
		{"tickers", "bybit"},
		{"markets", "bybit", "BTC/USDT:USDT"},
		{"funding-rates", "bybit"},
	} {
		r := f.run("", append([]string{"-json"}, args...)...)
		wantCode(t, r, 0)
		if !json.Valid([]byte(r.stdout)) {
			t.Errorf("gembo -json %v: not JSON:\n%s", args, r.stdout)
		}
		mustContain(t, strings.Join(args, " "), r.stdout, `"added_later": true`)
	}
}
