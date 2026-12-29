package e2epublic

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
	serviceapi "github.com/zeroclap/gembo/internal/service/api"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// baseFixtures is a frozen copy of a Bybit recording, for tests that depend on
// its exact timings. It is not one of the committedRecordings, which change with
// every `make test-integration`.
const baseFixtures = "../exchanges/replay/testdata/frozen"

// memStore is an in-memory store.Store for the market-data methods the API's
// read routes use. It also satisfies Reader. Calling any other Store method
// panics (nil embedded interface), which is what a test of read routes wants.
type memStore struct {
	store.Store
	mu      sync.RWMutex
	markets map[string]domain.Market
	tickers map[string]domain.Ticker
	funding map[string]domain.FundingRate

	history       map[string]StoredObs
	historyStatus *domain.FundingHistoryStatus

	// arbitrage holds what the calculators store, by pair (issue #238).
	arbitrage map[string]domain.Arbitrage
}

// memDenylist is a store.TokenDenylist in memory, for the real API handler the
// mini stack serves (issue #112): it refuses a token it was told to end, and one
// issued through a cutoff, and nothing else.
type memDenylist struct {
	mu      sync.Mutex
	revoked map[string]bool
	cutoffs map[string]time.Time
}

func (d *memDenylist) Revoke(_ context.Context, tokenID string, _ time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.revoked == nil {
		d.revoked = map[string]bool{}
	}
	d.revoked[tokenID] = true
	return nil
}

func (d *memDenylist) RevokeUser(_ context.Context, userID string, through time.Time, _ time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cutoffs == nil {
		d.cutoffs = map[string]time.Time{}
	}
	d.cutoffs[userID] = time.Unix(through.Unix(), 0)
	return nil
}

func (d *memDenylist) Lookup(_ context.Context, tokenID, userID string) (store.TokenStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return store.TokenStatus{Ended: d.revoked[tokenID], UserCutoff: d.cutoffs[userID]}, nil
}

func newMemStore() *memStore {
	return &memStore{
		markets:   map[string]domain.Market{},
		tickers:   map[string]domain.Ticker{},
		funding:   map[string]domain.FundingRate{},
		arbitrage: map[string]domain.Arbitrage{},
	}
}

func (s *memStore) SetArbitrage(_ context.Context, a domain.Arbitrage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.arbitrage[store.ArbitrageMember(a.Type, a.Symbol, a.ExchangeA, a.ExchangeB)] = a
	return nil
}

func (s *memStore) RemoveArbitrage(_ context.Context, arbType domain.ArbitrageType, symbol, exchangeA, exchangeB string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.arbitrage, store.ArbitrageMember(arbType, symbol, exchangeA, exchangeB))
	return nil
}

func (s *memStore) WriteArbitrage(ctx context.Context, b store.ArbitrageBatch) error {
	return storetest.WriteArbitrage(ctx, s, b)
}

func (s *memStore) ListArbitrage(_ context.Context, q store.ArbitrageQuery) (store.ArbitragePage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows := make([]domain.Arbitrage, 0, len(s.arbitrage))
	for _, a := range s.arbitrage {
		rows = append(rows, a)
	}
	return storetest.SelectArbitrage(rows, q), nil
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

func (s *memStore) SetTickers(ctx context.Context, ts []domain.Ticker) error {
	for _, t := range ts {
		if err := s.SetTicker(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

func (s *memStore) SetFundingRate(_ context.Context, f domain.FundingRate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.funding[key(f.ExchangeID, f.Symbol)] = f
	return nil
}

func (s *memStore) SetFundingRates(ctx context.Context, frs []domain.FundingRate) error {
	for _, f := range frs {
		if err := s.SetFundingRate(ctx, f); err != nil {
			return err
		}
	}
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

// storeFundingHistory does what market-data-collector's history loop does with
// the replay of a recording, once for each market.
func (s *memStore) storeFundingHistory(ctx context.Context, exchange string, reader base.FundingHistoryReader, markets []domain.Market) {
	now := time.Now().UTC().Truncate(time.Second)
	from := now.Add(-historyWindow - 8*time.Hour)
	status := domain.FundingHistoryStatus{ExchangeID: exchange, Tracked: len(markets), UpdatedAt: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = map[string]StoredObs{}
	for _, m := range markets {
		obs := StoredObs{Coverage: domain.FundingCoverage{ExchangeID: exchange, Symbol: m.Symbol}}
		rows, err := reader.FundingSettlements(ctx, m.Symbol, from, now)
		if err != nil {
			obs.Coverage.LastError = err.Error()
			status.Errors++
		} else {
			obs.Coverage.From, obs.Coverage.Through, obs.Rows = from, now, rows
			status.Complete++
		}
		s.history[m.Symbol] = obs
	}
	s.historyStatus = &status
}

func (s *memStore) FundingCoverage(_ context.Context, _ string, symbols []string) (map[string]domain.FundingCoverage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string]domain.FundingCoverage{}
	for _, symbol := range symbols {
		if obs, ok := s.history[symbol]; ok {
			out[symbol] = obs.Coverage
		}
	}
	return out, nil
}

func (s *memStore) FundingSettlements(_ context.Context, _, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []domain.FundingSettlement
	for _, r := range s.history[symbol].Rows {
		if !r.SettledAt.Before(since) && !r.SettledAt.After(until) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *memStore) FundingHistoryStatus(context.Context, string) (*domain.FundingHistoryStatus, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.historyStatus, nil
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
	history  base.FundingHistoryReader // what Run would read the history from
	stopFeed context.CancelFunc        // freezes the stored data, as a dead exchange feed would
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

	st.storeFundingHistory(ctx, spec.Exchange, ex, markets)

	handler := serviceapi.NewHandler(reg, st,
		serviceapi.WithFundingHistoryStatus(st),
		serviceapi.WithJWTSecret(testSecret),
		serviceapi.WithTokenTTL(time.Hour),
		serviceapi.WithTokenDenylist(&memDenylist{}),
		serviceapi.WithQualityPolicy(spec.Policy()))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	token, err := MintToken(testSecret, time.Hour, time.Now())
	if err != nil {
		t.Fatalf("MintToken: %v", err)
	}
	history := historyReader(StackConfig{Exchange: spec.Exchange, Mode: ModeReplay, FixturesDir: dir})
	return &miniStack{api: NewAPIClient(srv.URL, token), store: st, secret: testSecret, url: srv.URL, history: history, stopFeed: stopFeed}
}

// ---- fixture doctoring ------------------------------------------------------

// fixtureFiles are the files of a recording; bids_asks.json exists only for a
// venue whose book stream is separate from its ticker stream.
var fixtureFiles = []string{"markets.json", "tickers.json", "bids_asks.json", "funding_rates.json", "funding_history.json"}

// copyFixtureDir copies the recording in src into a fresh temp dir that a test
// can doctor freely. Files the recording does not have are skipped.
func copyFixtureDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	copied := 0
	for _, name := range fixtureFiles {
		b, err := os.ReadFile(filepath.Join(src, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), b, 0o644); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
		copied++
	}
	if copied == 0 {
		t.Fatalf("no fixture files in %s", src)
	}
	return dst
}

// copyBaseFixtures copies the frozen recording, for the tests that depend on
// its exact timings.
func copyBaseFixtures(t *testing.T) string {
	t.Helper()
	dir := copyFixtureDir(t, baseFixtures)
	addAmountSteps(t, dir)
	addTradingState(t, dir)
	addHistory(t, dir)
	return dir
}

// addHistory gives a copy of the frozen recording, which predates it, eight days
// of 8 h settlements ending an hour before it was recorded. Each row states its
// rate the way every venue does, so that the copy can be served as any of them.
func addHistory(t *testing.T, dir string) {
	t.Helper()
	newest := recordedAt(t, dir).Add(-time.Hour)
	history := map[string][]ccxt.FundingRateHistory{}
	for _, symbol := range []string{btc, eth} {
		symbol := symbol
		for i := 24; i >= 0; i-- {
			at := newest.Add(-time.Duration(i) * 8 * time.Hour).UnixMilli()
			history[symbol] = append(history[symbol], ccxt.FundingRateHistory{
				Symbol:    &symbol,
				Timestamp: &at,
				Info:      map[string]any{"fundingRate": "0.0001", "realizedRate": "0.0001", "r": "0.0001"},
			})
		}
	}
	b, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "funding_history.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// addAmountSteps gives a copy of the frozen markets the amount steps that
// recording predates (the qtyStep of its raw Bybit info), without which every
// run on it would fail the market check.
func addAmountSteps(t *testing.T, dir string) {
	t.Helper()
	editFixture(t, dir, "markets.json", func(m map[string]map[string]any) {
		m[btc]["Precision"] = map[string]any{"Amount": 0.001}
		m[eth]["Precision"] = map[string]any{"Amount": 0.01}
	})
}

// addTradingState gives a copy of the frozen markets the status fields that
// recording predates: its Info is CCXT's parsed market, not the venue's own
// reply, so it has none, and a market with no state is not trading. The fields
// are those of Bybit (status, isPreListing) and of Gate (status, in_delisting,
// is_pre_market), the two venues the copy is served as; both read "trading".
func addTradingState(t *testing.T, dir string) {
	t.Helper()
	editFixture(t, dir, "markets.json", func(m map[string]map[string]any) {
		for _, symbol := range []string{btc, eth} {
			m[symbol]["Info"] = map[string]any{
				"status": "Trading", "isPreListing": false,
				"in_delisting": false, "is_pre_market": false,
			}
		}
	})
}

// recording is one source of replay data the doctored-fixture tests run on.
type recording struct {
	name     string // subtest name
	exchange string // the exchange id the stack serves it as; must be enabled in configs/config.yaml
	dir      string
}

// quoteFile is the file that holds the top of book: bids_asks.json for a venue
// with a separate book stream, tickers.json otherwise.
func quoteFile(dir string) string {
	if _, err := os.Stat(filepath.Join(dir, "bids_asks.json")); err == nil {
		return "bids_asks.json"
	}
	return "tickers.json"
}

// recordedAt is the time a recording was taken, as replay derives it.
func recordedAt(t *testing.T, dir string) time.Time {
	t.Helper()
	fx, err := replay.LoadFixtures(dir)
	if err != nil {
		t.Fatalf("load fixtures %s: %v", dir, err)
	}
	return fx.RecordedAt
}

// committedRecordings are the exchange recordings committed under
// internal/exchanges/*/testdata/fixtures, one per venue that has been recorded.
// A venue is picked up as soon as its recording lands, with no change here; an
// inactive one is left out.
func committedRecordings(t *testing.T) []recording {
	t.Helper()
	dirs, err := filepath.Glob("../exchanges/*/testdata/fixtures")
	if err != nil {
		t.Fatal(err)
	}
	var out []recording
	for _, dir := range dirs {
		name := filepath.Base(filepath.Dir(filepath.Dir(dir)))
		if _, off := config.InactiveReason(name); off {
			continue // the processes under test refuse it
		}
		out = append(out, recording{name: name, exchange: name, dir: dir})
	}
	if len(out) == 0 {
		t.Fatal("no committed recordings found under ../exchanges/*/testdata/fixtures")
	}
	return out
}

// syntheticTwoStream is NOT an exchange recording. It is a small hand-built
// input in the strictest two-stream shape, a price stream with neither a
// timestamp nor a book and a book stream with both, so that a quote's age can
// only come from the book. It exercises the replay's two-stream path and the
// doctored scenarios on it without depending on any real recording of such a
// venue. Markets and funding are copied from the frozen recording.
func syntheticTwoStream(t *testing.T) recording {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"markets.json", "funding_rates.json"} {
		b, err := os.ReadFile(filepath.Join(baseFixtures, name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	addAmountSteps(t, dir)
	addTradingState(t, dir)
	// Just after the frozen recording's funding timestamps, which makes the book
	// the newest thing in this input: it replays at age zero.
	const bookMillis = int64(1793896321000)
	price := map[string]map[string]any{
		btc: {"Symbol": btc, "Last": 76789.35, "Percentage": -4.8563},
		eth: {"Symbol": eth, "Last": 2431.85, "Percentage": -6.5076},
	}
	book := map[string]map[string]any{
		btc: {"Symbol": btc, "Timestamp": bookMillis, "Bid": 76789.3, "BidVolume": 2.3, "Ask": 76789.4, "AskVolume": 6.7},
		eth: {"Symbol": eth, "Timestamp": bookMillis - 300, "Bid": 2431.8, "BidVolume": 0.45, "Ask": 2431.9, "AskVolume": 115},
	}
	for name, v := range map[string]any{"tickers.json": price, "bids_asks.json": book} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	addHistory(t, dir)
	// "gate": the process-level tests serve it through the real collector, which
	// only starts exchanges enabled in configs/config.yaml.
	return recording{name: "synthetic-two-stream", exchange: "gate", dir: dir}
}

// allRecordings is every recording the scenario tests run on.
func allRecordings(t *testing.T) []recording {
	t.Helper()
	return append(committedRecordings(t), syntheticTwoStream(t))
}

// editFixture applies edit to the generic JSON object stored in dir/name.
func editFixture[V any](t *testing.T, dir, name string, edit func(m map[string]V)) {
	t.Helper()
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	m := map[string]V{}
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

// doctoring scenarios, shared by the in-process and the process-level tests.
// Each works on any recording: it edits the quote file the recording has.
type scenario struct {
	name string
	// wantKind is the violation kind the scenario must raise.
	wantKind string
	doctor   func(t *testing.T, dir string)
	// change24h marks a scenario that doctors the 24 h change, which only a
	// venue that serves one can fail on.
	change24h bool
}

// appliesTo reports whether a recording of the exchange can fail the scenario.
func (sc scenario) appliesTo(exchange string) bool {
	return !sc.change24h || ccxtutil.HasChange24h(exchange)
}

// perpIn is the key of base's perpetual in the recording at dir: CCXT's symbol
// of it, which is not Gembo's on every venue, and a recording does not say which
// venue it is.
func perpIn(t *testing.T, dir, base string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "markets.json"))
	if err != nil {
		t.Fatalf("read markets: %v", err)
	}
	var markets map[string]json.RawMessage
	if err := json.Unmarshal(b, &markets); err != nil {
		t.Fatalf("decode markets: %v", err)
	}
	for symbol := range markets {
		if strings.HasPrefix(symbol, base+"/") {
			return symbol
		}
	}
	t.Fatalf("the recording at %s has no %s market", dir, base)
	return ""
}

var scenarios = []scenario{
	{
		name: "stale-feed", wantKind: KindStale,
		// The snapshot was taken five minutes after the newest quote: every
		// ticker replays five minutes old.
		doctor: func(t *testing.T, dir string) {
			meta := map[string]string{"recorded_at": recordedAt(t, dir).Add(5 * time.Minute).UTC().Format(time.RFC3339Nano)}
			b, _ := json.Marshal(meta)
			if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	},
	{
		name: "zero-bid", wantKind: KindBidNotPositive,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, quoteFile(dir), func(m map[string]map[string]any) { m[perpIn(t, dir, "BTC")]["Bid"] = 0 })
		},
	},
	{
		name: "missing-btc", wantKind: KindMarketMissing,
		doctor: func(t *testing.T, dir string) {
			victim := perpIn(t, dir, "BTC") // before markets.json loses it
			for _, f := range fixtureFiles {
				if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
					continue
				}
				editFixture(t, dir, f, func(m map[string]any) { delete(m, victim) })
			}
		},
	},
	{
		name: "no-exchange-timestamp", wantKind: KindNoSourceTime,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, quoteFile(dir), func(m map[string]map[string]any) { m[perpIn(t, dir, "ETH")]["Timestamp"] = nil })
		},
	},
	{
		name: "unknown-funding-interval", wantKind: KindIntervalUnknown,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "funding_rates.json", func(m map[string]map[string]any) { m[perpIn(t, dir, "BTC")]["Interval"] = nil })
		},
	},
	{
		name: "missing-contract-size", wantKind: KindContractSize,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "markets.json", func(m map[string]map[string]any) { m[perpIn(t, dir, "ETH")]["ContractSize"] = nil })
		},
	},
	{
		name: "missing-amount-step", wantKind: KindAmountStep,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "markets.json", func(m map[string]map[string]any) {
				market := m[perpIn(t, dir, "ETH")]
				market["Precision"] = nil
				// Bitget's step is its own field (ccxtutil.amountStepOf).
				if info, ok := market["Info"].(map[string]any); ok {
					delete(info, "sizeMultiplier")
				}
			})
		},
	},
	{
		name: "missing-change-24h", wantKind: KindChangeMissing, change24h: true,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "tickers.json", func(m map[string]map[string]any) { m[perpIn(t, dir, "BTC")]["Percentage"] = nil })
		},
	},
	{
		// The value the baseline recorded for a venue whose unit was unknown.
		name: "mixed-unit-change-24h", wantKind: KindChangeBounds, change24h: true,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, "tickers.json", func(m map[string]map[string]any) { m[perpIn(t, dir, "ETH")]["Percentage"] = 370.1 })
		},
	},
	{
		name: "size-removed", wantKind: KindSizeMissing,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, quoteFile(dir), func(m map[string]map[string]any) { m[perpIn(t, dir, "ETH")]["BidVolume"] = nil })
		},
	},
	{
		// Far past what a missed contract size does, so that it shows on a
		// recording taken when little rested at the touch.
		name: "size-scaled", wantKind: KindSizeBounds,
		doctor: func(t *testing.T, dir string) {
			editFixture(t, dir, quoteFile(dir), func(m map[string]map[string]any) {
				m[perpIn(t, dir, "BTC")]["AskVolume"] = m[perpIn(t, dir, "BTC")]["AskVolume"].(float64) * 1e9
			})
		},
	},
	{
		// A history reply without the rate that was paid.
		name: "history-without-paid-rate", wantKind: KindHistoryError,
		doctor: func(t *testing.T, dir string) {
			editHistory(t, dir, func(rows []map[string]any) []map[string]any {
				for _, row := range rows {
					row["Info"] = map[string]any{}
				}
				return rows
			})
		},
	},
	{
		name: "history-with-a-hole", wantKind: KindHistoryGap,
		doctor: func(t *testing.T, dir string) {
			editHistory(t, dir, func(rows []map[string]any) []map[string]any {
				slices.SortFunc(rows, func(a, b map[string]any) int { return cmp.Compare(a["Timestamp"].(float64), b["Timestamp"].(float64)) })
				return slices.Delete(rows, len(rows)-5, len(rows)-2)
			})
		},
	},
	{
		name: "empty-history", wantKind: KindHistoryMissing,
		doctor: func(t *testing.T, dir string) {
			editHistory(t, dir, func([]map[string]any) []map[string]any { return []map[string]any{} })
		},
	},
}

// editHistory applies edit to BTC's recorded settlements.
func editHistory(t *testing.T, dir string, edit func([]map[string]any) []map[string]any) {
	t.Helper()
	editFixture(t, dir, "funding_history.json", func(m map[string][]map[string]any) { m[perpIn(t, dir, "BTC")] = edit(m[perpIn(t, dir, "BTC")]) })
}
