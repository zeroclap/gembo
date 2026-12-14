package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

const (
	btcUSDT = "BTC/USDT:USDT"
	ethUSDT = "ETH/USDT:USDT"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Every venue the probe can be asked for reads a book.
func TestEveryVenueOfTheProbeReadsABook(t *testing.T) {
	for _, venue := range []string{"bybit", "okx", "binance", "gate"} {
		ex, err := newExchangeClient(venue, discard(), config.ExchangeCfg{ID: venue}, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ex.(venueReader); !ok {
			t.Errorf("%s reads no order book", venue)
		}
	}
}

// fakeAPI is the two routes the probe signs in and reads by, and the sign-out.
type fakeAPI struct {
	calls []string
	list  []pair
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	reply := func(status int, data any, code string) {
		w.WriteHeader(status)
		body := map[string]any{"data": data, "error": nil}
		if code != "" {
			body["error"] = map[string]string{"code": code, "message": "refused"}
		}
		_ = json.NewEncoder(w).Encode(body)
	}
	if r.URL.Path == "/v1/auth/login" {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["email"] != "op@example.test" || in["password"] != "made up for the test" {
			reply(http.StatusUnauthorized, nil, "invalid_credentials")
			return
		}
		reply(http.StatusOK, map[string]string{"token": "test-token"}, "")
		return
	}
	if r.Header.Get("Authorization") != "Bearer test-token" {
		reply(http.StatusUnauthorized, nil, "unauthorized")
		return
	}
	switch r.URL.Path {
	case "/v1/arbitrage/funding", "/v1/arbitrage/spread":
		reply(http.StatusOK, f.list, "")
	case "/v1/auth/logout":
		reply(http.StatusOK, map[string]bool{"revoked": true}, "")
	default:
		reply(http.StatusNotFound, nil, "not_found")
	}
}

func topOptions(api string) depthOptions {
	return depthOptions{
		venues: []string{"bybit", "okx", "binance"}, top: 2, list: "funding",
		api: api, email: "op@example.test", levels: 50, reads: 1, timeout: 5 * time.Second,
	}
}

func TestDepthTargetsAreEverySymbolAndBothLegsOfTheTopPairs(t *testing.T) {
	api := &fakeAPI{list: []pair{
		{Symbol: "A/USDT:USDT", ExchangeA: "binance", ExchangeB: "okx"},
		// Gate was not asked for, and bybit's BTC is listed already.
		{Symbol: btcUSDT, ExchangeA: "bybit", ExchangeB: "gate"},
		{Symbol: "C/USDT:USDT", ExchangeA: "bybit", ExchangeB: "okx"}, // beyond the top 2
	}}
	server := httptest.NewServer(api)
	defer server.Close()
	o := topOptions(server.URL)
	o.symbols = []string{btcUSDT}

	got, err := depthTargets(context.Background(), o, strings.NewReader("made up for the test\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []bookTarget{
		{"bybit", btcUSDT}, {"okx", btcUSDT}, {"binance", btcUSDT},
		{"binance", "A/USDT:USDT"}, {"okx", "A/USDT:USDT"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("targets = %v, want %v", got, want)
	}
	// Signed in, read, signed out: the token does not outlive the read.
	calls := []string{"POST /v1/auth/login", "GET /v1/arbitrage/funding", "POST /v1/auth/logout"}
	if !slices.Equal(api.calls, calls) {
		t.Errorf("calls = %v, want %v", api.calls, calls)
	}
}

func TestTopPairsReportsWhatIsWrong(t *testing.T) {
	api := &fakeAPI{}
	server := httptest.NewServer(api)
	defer server.Close()
	elsewhere := httptest.NewServer(http.RedirectHandler("http://example.invalid/", http.StatusTemporaryRedirect))
	defer elsewhere.Close()

	for name, tc := range map[string]struct {
		change   func(*depthOptions)
		password string
		want     string
	}{
		"a wrong password":     {func(*depthOptions) {}, "guess\n", "invalid_credentials"},
		"no password":          {func(*depthOptions) {}, "", "no password"},
		"no email":             {func(o *depthOptions) { o.email = "" }, "x\n", "-email"},
		"an unknown list":      {func(o *depthOptions) { o.list = "both" }, "x\n", "-depth-list"},
		"plain http elsewhere": {func(o *depthOptions) { o.api = "http://gembo.example.com" }, "x\n", "https"},
		"no api":               {func(o *depthOptions) { o.api = "" }, "x\n", "-api"},
		// The password is not sent on to where the reply points.
		"a redirect": {func(o *depthOptions) { o.api = elsewhere.URL }, "x\n", "307"},
	} {
		o := topOptions(server.URL)
		tc.change(&o)
		_, err := topPairs(context.Background(), o, strings.NewReader(tc.password))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want one naming %q", name, err, tc.want)
		}
		if secret := strings.TrimSpace(tc.password); err != nil && len(secret) > 1 && strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error holds the password: %v", name, err)
		}
	}
}

func TestAPIBase(t *testing.T) {
	for raw, ok := range map[string]bool{
		"http://localhost:8080":         true,
		"http://127.0.0.1:8080/":        true,
		"http://[::1]:8080":             true,
		"https://gembo.example.com":     true,
		"http://gembo.example.com":      false,
		"http://localhost.example.com":  false,
		"https://user:pw@gembo.example": false,
		"localhost:8080":                false,
		"":                              false,
	} {
		if _, err := apiBase(raw); (err == nil) != ok {
			t.Errorf("apiBase(%q) error = %v, want accepted=%v", raw, err, ok)
		}
	}
}

// fakeVenue serves the books it is given, one call after another.
type fakeVenue struct {
	markets []domain.Market
	books   []func() (base.OrderBook, error)
	asked   []int
}

func (v *fakeVenue) Markets(context.Context) ([]domain.Market, error) { return v.markets, nil }

func (v *fakeVenue) FetchOrderBook(_ context.Context, symbol string, limit int) (base.OrderBook, error) {
	v.asked = append(v.asked, limit)
	next := v.books[0]
	if len(v.books) > 1 {
		v.books = v.books[1:]
	}
	book, err := next()
	book.Symbol = symbol
	return book, err
}

func market(symbol, contractSize string) domain.Market {
	return domain.Market{Symbol: symbol, QuoteAsset: "USDT", SettleAsset: "USDT", ContractSize: decimal.RequireFromString(contractSize)}
}

// bookAged is a two-level book of the given age: 1 and 100 contracts at 99 and
// 98, and at 101 and 102.
func bookAged(age time.Duration) func() (base.OrderBook, error) {
	return func() (base.OrderBook, error) {
		level := func(price, amount int64) base.BookLevel {
			return base.BookLevel{Price: decimal.NewFromInt(price), Amount: decimal.NewFromInt(amount)}
		}
		now := time.Now()
		return base.OrderBook{
			Bids:       []base.BookLevel{level(99, 1), level(98, 100)},
			Asks:       []base.BookLevel{level(101, 1), level(102, 100)},
			SourceTime: now.Add(-age), ReceivedAt: now,
		}, nil
	}
}

func failedRead() (base.OrderBook, error) { return base.OrderBook{}, errors.New("venue says no") }

func measureWith(t *testing.T, venue *fakeVenue, symbols ...string) []bookReport {
	t.Helper()
	pause := readPause
	readPause = 0
	t.Cleanup(func() { readPause = pause })

	var targets []bookTarget
	for _, s := range symbols {
		targets = append(targets, bookTarget{"okx", s})
	}
	o := depthOptions{levels: 2, reads: 3, timeout: 5 * time.Second, quality: domain.DefaultQualityPolicy()}
	return measureBooks(context.Background(), o, targets, func(string) (venueReader, error) { return venue, nil })
}

func TestMeasureBooksTimesTheReadsAndCountsWhatIsRefused(t *testing.T) {
	venue := &fakeVenue{
		markets: []domain.Market{market(btcUSDT, "0.01")},
		// The first read is the warm-up, then a fresh book, a stale one and a
		// failure.
		books: []func() (base.OrderBook, error){bookAged(0), bookAged(time.Second), bookAged(2 * time.Minute), failedRead},
	}
	got := measureWith(t, venue, btcUSDT)[0]

	if got.err != nil || len(got.latencies) != 2 || len(got.ages) != 2 || got.failed != 1 {
		t.Fatalf("err %v, %d latencies, %d ages, %d failed; want nil, 2, 2, 1", got.err, len(got.latencies), len(got.ages), got.failed)
	}
	if got.refused["stale"] != 1 || len(got.refused) != 1 {
		t.Errorf("refused = %v, want one stale", got.refused)
	}
	if !slices.Equal(venue.asked, []int{2, 2, 2, 2}) {
		t.Errorf("asked for %v levels, want 2 each time", venue.asked)
	}
}

func TestMeasureBooksReportsWhatItCannotRead(t *testing.T) {
	inverse := market("BTC/USD:BTC", "100")
	inverse.QuoteAsset, inverse.SettleAsset = "USD", "BTC"
	venue := &fakeVenue{
		markets: []domain.Market{market(btcUSDT, "0.01"), market(ethUSDT, "0"), inverse},
		books:   []func() (base.OrderBook, error){failedRead},
	}
	for i, want := range []string{"venue says no", "no contract size", "not a linear contract", "no such market"} {
		symbols := []string{btcUSDT, ethUSDT, "BTC/USD:BTC", "XYZ/USDT:USDT"}
		got := measureWith(t, venue, symbols...)[i]
		if got.err == nil || !strings.Contains(got.err.Error(), want) {
			t.Errorf("%s: error = %v, want one naming %q", symbols[i], got.err, want)
		}
	}
}

func TestDepthReport(t *testing.T) {
	venue := &fakeVenue{
		markets: []domain.Market{market(btcUSDT, "0.01")},
		books:   []func() (base.OrderBook, error){bookAged(time.Second)},
	}
	reports := measureWith(t, venue, btcUSDT, "XYZ/USDT:USDT")
	var out strings.Builder
	writeDepthReport(&out, depthOptions{levels: 2, reads: 3, quality: domain.DefaultQualityPolicy()}, reports)

	for _, want := range []string{
		// Two levels a side were asked for and came. Within 0.1% of 99 and 101
		// is the best level alone, which is the value; within 1% of 99 the
		// bids reach 98.01, so 98 is outside, and the asks' 102 is within 1%
		// of 101, so there may be more beyond it.
		"| reach % |",
		"| okx | BTC/USDT:USDT | 2 / 2 | 1.010 / 0.990 | $1 / $1 | $1 / $1 | $1 / ≥$103 |",
		// $10 is 0.1 of the base asset at the mid of 100: one of 0.01 at the
		// best and the rest at the next. $1,000 is 10, and about 1.01 is there.
		"| okx | BTC/USDT:USDT | 1.9000% / 1.9000% | 1.9900% / 1.9900% | >1.9990% / >1.9990% |",
		"| okx | 3 |",
		"FAIL okx XYZ/USDT:USDT: the venue lists no such market",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestMoney(t *testing.T) {
	for in, want := range map[string]string{"0": "$0", "999.4": "$999", "1000": "$1.0k", "183048": "$183.0k", "2500000": "$2.5M"} {
		if got := money(decimal.RequireFromString(in)); got != want {
			t.Errorf("money(%s) = %s, want %s", in, got, want)
		}
	}
}
