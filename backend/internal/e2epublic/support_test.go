package e2epublic

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
	serviceapi "github.com/zeroclap/gembo/internal/service/api"
	"github.com/zeroclap/gembo/internal/store"
)

// baseFixtures is the committed Bybit recording from issue #5.
const baseFixtures = "../exchanges/bybit/testdata/fixtures"

// memStore is an in-memory store.Store for the market-data methods the API's
// read routes use. It also satisfies Reader. Calling any other Store method
// panics (nil embedded interface), which is what a test of read routes wants.
type memStore struct {
	store.Store
	mu      sync.RWMutex
	markets map[string]domain.Market
	tickers map[string]domain.Ticker
	funding map[string]domain.FundingRate
}

func newMemStore() *memStore {
	return &memStore{
		markets: map[string]domain.Market{},
		tickers: map[string]domain.Ticker{},
		funding: map[string]domain.FundingRate{},
	}
}

func key(ex, sym string) string { return ex + "|" + sym }

func (s *memStore) SetMarket(_ context.Context, m domain.Market) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markets[key(m.ExchangeID, m.Symbol)] = m
	return nil
}

func (s *memStore) SetTicker(_ context.Context, t domain.Ticker) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tickers[key(t.ExchangeID, t.Symbol)] = t
	return nil
}

func (s *memStore) SetFundingRate(_ context.Context, f domain.FundingRate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.funding[key(f.ExchangeID, f.Symbol)] = f
	return nil
}

func (s *memStore) GetMarket(_ context.Context, ex, sym string) (*domain.Market, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if m, ok := s.markets[key(ex, sym)]; ok {
		return &m, nil
	}
	return nil, nil
}

func (s *memStore) GetTicker(_ context.Context, ex, sym string) (*domain.Ticker, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if t, ok := s.tickers[key(ex, sym)]; ok {
		return &t, nil
	}
	return nil, nil
}

func (s *memStore) GetFundingRate(_ context.Context, ex, sym string) (*domain.FundingRate, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if f, ok := s.funding[key(ex, sym)]; ok {
		return &f, nil
	}
	return nil, nil
}

func (s *memStore) ListMarkets(_ context.Context, ex string) ([]domain.Market, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []domain.Market
	for _, m := range s.markets {
		if m.ExchangeID == ex {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *memStore) ListTickers(_ context.Context, ex string) ([]domain.Ticker, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []domain.Ticker
	for _, t := range s.tickers {
		if t.ExchangeID == ex {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *memStore) ListFundingRates(_ context.Context, ex string) ([]domain.FundingRate, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []domain.FundingRate
	for _, f := range s.funding {
		if f.ExchangeID == ex {
			out = append(out, f)
		}
	}
	return out, nil
}

// miniStack is the in-process stand-in for the real stack: a replay exchange
// feeds a memStore the way market-data-collector feeds Redis, and the real API
// handler serves it over HTTP.
type miniStack struct {
	api      *APIClient
	store    *memStore
	secret   string
	url      string
	stopFeed context.CancelFunc // freezes the stored data, as a dead exchange feed would
}

const testSecret = "unit-test-secret-not-used-anywhere-else"

// startMiniStack replays the fixtures in dir into a memStore and serves the
// real API handler on a test server. Everything stops when the test ends.
func startMiniStack(t *testing.T, spec Spec, dir string) *miniStack {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ex, err := replay.New(logger, spec.Exchange, dir,
		replay.WithTickerInterval(20*time.Millisecond), replay.WithFundingInterval(200*time.Millisecond))
	if err != nil {
		t.Fatalf("replay.New: %v", err)
	}
	reg := base.NewRegistry()
	reg.Register(ex)

	st := newMemStore()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	feedCtx, stopFeed := context.WithCancel(ctx)

	markets, err := ex.Markets(ctx)
	if err != nil {
		t.Fatalf("replay markets: %v", err)
	}
	for _, m := range markets {
		_ = st.SetMarket(ctx, m)
	}
	var symbols []string
	for _, m := range markets {
		symbols = append(symbols, m.Symbol)
	}
	tickers, err := ex.Tickers(feedCtx, symbols)
	if err != nil {
		t.Fatalf("replay tickers: %v", err)
	}
	funding, err := ex.FundingRates(feedCtx)
	if err != nil {
		t.Fatalf("replay funding: %v", err)
	}
	go func() {
		for tk := range tickers {
			_ = st.SetTicker(ctx, tk)
		}
	}()
	go func() {
		for f := range funding {
			_ = st.SetFundingRate(ctx, f)
		}
	}()

	handler := serviceapi.NewHandler(reg, st,
		serviceapi.WithJWTSecret(testSecret),
		serviceapi.WithTokenTTL(time.Hour),
		serviceapi.WithQualityPolicy(spec.Policy()))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	token, err := MintToken(testSecret, time.Hour, time.Now())
	if err != nil {
		t.Fatalf("MintToken: %v", err)
	}
	return &miniStack{api: NewAPIClient(srv.URL, token), store: st, secret: testSecret, url: srv.URL, stopFeed: stopFeed}
}

// ---- fixture doctoring ------------------------------------------------------

// copyBaseFixtures copies the committed fixtures into a fresh temp dir.
func copyBaseFixtures(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	for _, name := range []string{"markets.json", "tickers.json", "funding_rates.json"} {
		b, err := os.ReadFile(filepath.Join(baseFixtures, name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), b, 0o644); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
	}
	return dst
}

// editFixture applies edit to the generic JSON object stored in dir/name.
func editFixture(t *testing.T, dir, name string, edit func(m map[string]map[string]any)) {
	t.Helper()
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	m := map[string]map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	edit(m)
	if b, err = json.Marshal(m); err != nil {
		t.Fatalf("encode %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// newestTickerMillis is the newest ticker timestamp in the base recording.
const newestTickerMillis = 1793896321221

// doctoring scenarios, shared by the in-process and the process-level tests.
type scenario struct {
	name string
	// wantKind is the violation kind the scenario must raise.
	wantKind string
	doctor   func(t *testing.T, dir string)
}

var scenarios = []scenario{
	{
		name: "stale-feed", wantKind: KindStale,
		// The snapshot was taken five minutes after the newest quote: every
		// ticker replays five minutes old.
		doctor: func(t *testing.T, dir string) {
			meta := map[string]string{"recorded_at": time.UnixMilli(newestTickerMillis).Add(5 * time.Minute).UTC().Format(time.RFC3339Nano)}
			b, _ := json.Marshal(meta)
			if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	},
	{
		name: "zero-bid", wantKind: KindBidNotPositive,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "tickers.json", func(m map[string]map[string]any) { m[btc]["Bid"] = 0 })
		},
	},
	{
		name: "missing-btc", wantKind: KindMarketMissing,
		doctor: func(t *testing.T, dir string) {
			for _, f := range []string{"markets.json", "tickers.json", "funding_rates.json"} {
				editFixture(t, dir, f, func(m map[string]map[string]any) { delete(m, btc) })
			}
		},
	},
	{
		name: "no-exchange-timestamp", wantKind: KindNoSourceTime,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "tickers.json", func(m map[string]map[string]any) { m[eth]["Timestamp"] = nil })
		},
	},
	{
		name: "unknown-funding-interval", wantKind: KindIntervalUnknown,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "funding_rates.json", func(m map[string]map[string]any) { m[btc]["Interval"] = nil })
		},
	},
	{
		name: "missing-contract-size", wantKind: KindContractSize,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "markets.json", func(m map[string]map[string]any) { m[eth]["ContractSize"] = nil })
		},
	},
}
