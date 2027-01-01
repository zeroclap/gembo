package marketapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
)

const symbol = "BTC/USDT:USDT"

// fakeStore holds tickers and the opportunities of one pair, and nothing else:
// it is a Store with no account in it.
type fakeStore struct {
	tickers       []domain.Ticker
	opportunities []domain.Arbitrage
}

func (s *fakeStore) GetMarket(context.Context, string, string) (*domain.Market, error) {
	return nil, nil
}

func (s *fakeStore) ListMarkets(context.Context, string) ([]domain.Market, error) { return nil, nil }

func (s *fakeStore) GetTicker(_ context.Context, exchangeID, sym string) (*domain.Ticker, error) {
	for _, t := range s.tickers {
		if t.ExchangeID == exchangeID && t.Symbol == sym {
			return &t, nil
		}
	}
	return nil, nil
}

func (s *fakeStore) ListTickers(_ context.Context, exchangeID string) ([]domain.Ticker, error) {
	return slices.DeleteFunc(slices.Clone(s.tickers), func(t domain.Ticker) bool { return t.ExchangeID != exchangeID }), nil
}

func (s *fakeStore) GetFundingRate(context.Context, string, string) (*domain.FundingRate, error) {
	return nil, nil
}

func (s *fakeStore) ListFundingRates(context.Context, string) ([]domain.FundingRate, error) {
	return []domain.FundingRate{
		{Symbol: "fresh", FetchedAt: time.Now().Add(-time.Second)},
		{Symbol: "old", FetchedAt: time.Now().Add(-time.Hour)},
	}, nil
}

func (s *fakeStore) GetArbitrage(_ context.Context, arbType domain.ArbitrageType, sym, _, _ string) (*domain.Arbitrage, error) {
	for _, a := range s.opportunities {
		if a.Type == arbType && a.Symbol == sym {
			return &a, nil
		}
	}
	return nil, nil
}

func (s *fakeStore) ListArbitrage(context.Context, domain.ArbitrageQuery) (domain.ArbitragePage, error) {
	return domain.ArbitragePage{Rows: s.opportunities}, nil
}

// serve asks one handler, with the values its route's path would give it.
func serve(handler http.HandlerFunc, method, body string, path map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/", strings.NewReader(body))
	for name, value := range path {
		req.SetPathValue(name, value)
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// reply is a reply's data, of a reply that must be a success.
func reply[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return env.Data
}

// failed is the error of a reply that must have failed with this status.
func failed(t *testing.T, rec *httptest.ResponseRecorder, status int) envelope.Error[struct{}] {
	t.Helper()
	var env envelope.Response[struct{}]
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Error == nil || rec.Code != status {
		t.Fatalf("status %d, want %d with an error: %s", rec.Code, status, rec.Body.String())
	}
	return *env.Error
}

// Only the venues the handlers were made for are answered, and they are listed
// as they were given.
func TestOnlyTheNamedVenuesAreServed(t *testing.T) {
	h := marketapi.New([]string{"bybit", "okx"}, &fakeStore{})
	if got := reply[[]string](t, serve(h.ListExchanges, http.MethodGet, "", nil)); !slices.Equal(got, []string{"bybit", "okx"}) {
		t.Errorf("exchanges = %v", got)
	}
	for name, handler := range map[string]http.HandlerFunc{
		"markets": h.ListMarkets, "market": h.GetMarket, "tickers": h.ListTickers,
		"ticker": h.GetTicker, "funding rates": h.ListFundingRates, "funding rate": h.GetFundingRate,
	} {
		rec := serve(handler, http.MethodGet, "", map[string]string{"exchange": "gate", "symbol": symbol})
		if e := failed(t, rec, http.StatusNotFound); e.Message != "exchange gate not found" {
			t.Errorf("%s: %+v", name, e)
		}
	}
	none := marketapi.New(nil, &fakeStore{})
	if rec := serve(none.ListExchanges, http.MethodGet, "", nil); !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Errorf("with no venue: %s", rec.Body.String())
	}
}

func TestTickerQualityFlags(t *testing.T) {
	now := time.Now().UTC()
	mk := func(src time.Time, bid, ask string) domain.Ticker {
		return domain.Ticker{
			ExchangeID: "bybit", Symbol: symbol,
			Bid: decimal.RequireFromString(bid), Ask: decimal.RequireFromString(ask),
			SourceTime: src, ReceivedAt: now,
		}
	}
	tests := []struct {
		name        string
		tk          domain.Ticker
		wantStale   bool
		wantValid   bool
		wantInvalid string
	}{
		{"fresh", mk(now.Add(-time.Second), "100", "101"), false, true, ""},
		{"stale", mk(now.Add(-time.Minute), "100", "101"), true, true, ""},
		{"crossed", mk(now, "102", "101"), false, false, domain.ErrCrossedQuote.Error()},
		{"missing source", mk(time.Time{}, "100", "101"), false, false, domain.ErrMissingSource.Error()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := marketapi.New([]string{"bybit"}, &fakeStore{tickers: []domain.Ticker{tc.tk}})
			got := reply[marketapi.TickerView](t, serve(h.GetTicker, http.MethodGet, "",
				map[string]string{"exchange": "bybit", "symbol": symbol}))

			if got.Stale != tc.wantStale || got.Valid != tc.wantValid || got.InvalidReason != tc.wantInvalid {
				t.Fatalf("flags = stale:%v valid:%v reason:%q", got.Stale, got.Valid, got.InvalidReason)
			}
			if wantUsable := tc.wantValid && !tc.wantStale; got.Usable != wantUsable {
				t.Fatalf("usable = %v, want %v", got.Usable, wantUsable)
			}
			if got.SourceTime.IsZero() != tc.tk.SourceTime.IsZero() {
				t.Fatal("source_time not round-tripped in response")
			}
		})
	}
}

func TestStaleFundingRatesAreMarked(t *testing.T) {
	h := marketapi.New([]string{"bybit"}, &fakeStore{})
	got := reply[[]marketapi.FundingView](t, serve(h.ListFundingRates, http.MethodGet, "",
		map[string]string{"exchange": "bybit"}))
	if len(got) != 2 || got[0].Stale || !got[1].Stale {
		t.Fatalf("stale flags: %+v", got)
	}
}

// pair is a funding and a spread opportunity of a long at "a" and a short at
// "b". The funding legs' middles are 101 and 99, so that the gap between them is
// 2 % of the middle of the two and against the trade, and each leg's half width
// is 1 % of its own middle.
func pair() *fakeStore {
	d := decimal.RequireFromString
	leg := func(exchangeID, price, bid, ask string) domain.ArbitrageLeg {
		return domain.ArbitrageLeg{
			ExchangeID: exchangeID, Price: d(price), Bid: d(bid), Ask: d(ask), ContractSize: d("1"),
		}
	}
	return &fakeStore{opportunities: []domain.Arbitrage{
		{
			Type: domain.ArbitrageTypeFunding, Symbol: symbol,
			Funding: &domain.FundingArbitrage{
				Fees: domain.ArbitrageFees{OpenFeesPct: d("0.1"), CloseFeesPct: d("0.1")},
				Long: leg("a", "101", "99.99", "102.01"), Short: leg("b", "99", "98.01", "99.99"),
			},
		},
		{
			Type: domain.ArbitrageTypeSpread, Symbol: symbol,
			Spread: &domain.SpreadArbitrage{
				Fees:          domain.SpreadArbitrageFees{OpenFeesPct: d("0.1"), CloseFeesPct: d("0.1")},
				BuyExchangeID: "a", SellExchangeID: "b",
				BuyBid: d("99"), BuyAsk: d("100"), SellBid: d("101"), SellAsk: d("102"),
				SpreadPct: d("1"),
			},
		},
	}}
}

const (
	fundingBody = `{"symbol":"` + symbol + `","long_exchange_id":"a","short_exchange_id":"b",` +
		`"size_type":"quantity","quantity":"2"}`
	spreadBody = `{"symbol":"` + symbol + `","buy_exchange_id":"a","sell_exchange_id":"b",` +
		`"position_size":"1000","target_spread_pct":"0"}`
)

func wantCost(t *testing.T, name string, got decimal.NullDecimal, want string) {
	t.Helper()
	if !got.Valid || !got.Decimal.Round(8).Equal(decimal.RequireFromString(want)) {
		t.Errorf("%s = %+v, want %s", name, got, want)
	}
}

// Without order books a simulation charges what filling at the best prices
// costs, the two half widths and the gap between the legs among it, and says that
// it read no book.
func TestSimulationsWithoutBooksUseTheBestPricesAndSaySo(t *testing.T) {
	h := marketapi.New([]string{"a", "b"}, pair())

	rec := serve(h.SimulateFundingArbitrage, http.MethodPost, fundingBody, nil)
	funding := reply[domain.SimulationResult](t, rec)
	if !funding.BestPricesOnly || funding.Depth != nil || len(funding.DepthIssues) != 0 {
		t.Errorf("best %v, depth %+v, issues %+v", funding.BestPricesOnly, funding.Depth, funding.DepthIssues)
	}
	// 200 of size: 1 % on each leg is 4; the gap of 2 % another 4 going in; 0.1 %
	// of fees 0.2 each way.
	wantCost(t, "entry depth cost", funding.EntryDepthCost, "4")
	wantCost(t, "exit depth cost", funding.ExitDepthCost, "4")
	wantCost(t, "entry cost", funding.EntryCost, "8.2")
	wantCost(t, "exit cost", funding.ExitCost, "4.2")
	if !strings.Contains(rec.Body.String(), `"best_prices_only":true`) {
		t.Errorf("the reply does not say so: %s", rec.Body.String())
	}

	spread := reply[domain.SpreadSimulationResult](t,
		serve(h.SimulateSpreadArbitrage, http.MethodPost, spreadBody, nil))
	if !spread.BestPricesOnly || spread.Depth != nil || len(spread.DepthIssues) != 0 {
		t.Errorf("best %v, depth %+v, issues %+v", spread.BestPricesOnly, spread.Depth, spread.DepthIssues)
	}
	// The spreads are at the best prices already: nothing is added to the fees.
	wantCost(t, "entry depth cost", spread.EntryDepthCost, "0")
	wantCost(t, "total cost", spread.TotalCost, "2")
}

// A leg that has no bid and ask has nothing to fill at: the costs that need one
// are unknown, never computed without it.
func TestALegWithoutAQuoteLeavesTheCostsUnknown(t *testing.T) {
	st := pair()
	st.opportunities[0].Funding.Short.Bid = decimal.Zero
	st.opportunities[1].Spread.SellAsk = decimal.Zero
	h := marketapi.New([]string{"a", "b"}, st)

	funding := reply[domain.SimulationResult](t,
		serve(h.SimulateFundingArbitrage, http.MethodPost, fundingBody, nil))
	spread := reply[domain.SpreadSimulationResult](t,
		serve(h.SimulateSpreadArbitrage, http.MethodPost, spreadBody, nil))

	for name, got := range map[string]struct {
		total  decimal.NullDecimal
		issues []domain.DepthIssue
	}{"funding": {funding.TotalCost, funding.DepthIssues}, "spread": {spread.TotalCost, spread.DepthIssues}} {
		if got.total.Valid {
			t.Errorf("%s: total cost = %s, want unknown", name, got.total.Decimal)
		}
		if len(got.issues) != 1 || got.issues[0].ExchangeID != "b" || got.issues[0].Reason != domain.DepthNoPrice {
			t.Errorf("%s: issues = %+v", name, got.issues)
		}
	}
}

// books answers every read the same way.
type books struct{ err error }

func (b books) Depth(context.Context, string, string, string, decimal.Decimal) (*domain.PairDepth, []domain.DepthIssue, error) {
	return nil, []domain.DepthIssue{{ExchangeID: "a", Reason: domain.DepthReadFailed}}, b.err
}

// With order books, what they say is what is served: nothing falls back to the
// best prices, and nothing says they were used.
func TestSimulationsWithBooksNeverFallBackToTheBestPrices(t *testing.T) {
	h := marketapi.New([]string{"a", "b"}, pair(), marketapi.WithBooks(books{}))
	rec := serve(h.SimulateFundingArbitrage, http.MethodPost, fundingBody, nil)
	got := reply[domain.SimulationResult](t, rec)
	if got.BestPricesOnly || got.TotalCost.Valid || len(got.DepthIssues) != 1 ||
		strings.Contains(rec.Body.String(), "best_prices_only") {
		t.Errorf("reply = %s", rec.Body.String())
	}
}

func TestABusyVenueIsAnsweredWithWhenToComeBack(t *testing.T) {
	busy := &marketapi.Busy{Venue: "b", Wait: 1500 * time.Millisecond}
	h := marketapi.New([]string{"a", "b"}, pair(), marketapi.WithBooks(books{err: busy}))
	for path, call := range map[string]func() *httptest.ResponseRecorder{
		"funding": func() *httptest.ResponseRecorder {
			return serve(h.SimulateFundingArbitrage, http.MethodPost, fundingBody, nil)
		},
		"spread": func() *httptest.ResponseRecorder {
			return serve(h.SimulateSpreadArbitrage, http.MethodPost, spreadBody, nil)
		},
	} {
		rec := call()
		e := failed(t, rec, http.StatusTooManyRequests)
		if e.Code != "depth_rate_limited" || e.Message != "too many order book reads of b; try again in 1.5s" ||
			rec.Header().Get("Retry-After") != "2" {
			t.Errorf("%s: %+v, Retry-After %q", path, e, rec.Header().Get("Retry-After"))
		}
	}
}

func TestThereIsNoFeedWithoutRedis(t *testing.T) {
	h := marketapi.New(nil, &fakeStore{})
	e := failed(t, serve(h.ArbitrageFeed, http.MethodGet, "", nil), http.StatusServiceUnavailable)
	if e.Code != "unavailable" {
		t.Errorf("error = %+v", e)
	}
}
