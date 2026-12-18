package arbitrage

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// mockStore is a minimal in-memory implementation of store.Store for testing
// the arbitrage calculator. Only the methods used by Calculator are implemented;
// the rest panic if called.
type mockStore struct {
	mu sync.Mutex

	fundingRates map[string][]domain.FundingRate // keyed by exchangeID
	tickers      map[string][]domain.Ticker      // keyed by exchangeID
	markets      map[string][]domain.Market      // keyed by exchangeID

	// arbitrage stores keyed by "symbol|sortedExA|sortedExB"
	arbitrages map[string]domain.Arbitrage
}

func newMockStore() *mockStore {
	return &mockStore{
		fundingRates: make(map[string][]domain.FundingRate),
		tickers:      make(map[string][]domain.Ticker),
		markets:      make(map[string][]domain.Market),
		arbitrages:   make(map[string]domain.Arbitrage),
	}
}

func (m *mockStore) ListFundingRates(_ context.Context, exchangeID string) ([]domain.FundingRate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fundingRates[exchangeID], nil
}

func (m *mockStore) ListTickers(_ context.Context, exchangeID string) ([]domain.Ticker, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tickers[exchangeID], nil
}

func (m *mockStore) ListMarkets(_ context.Context, exchangeID string) ([]domain.Market, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.markets[exchangeID], nil
}

func sortedKey(symbol, a, b string) string {
	if a <= b {
		return symbol + "|" + a + "|" + b
	}
	return symbol + "|" + b + "|" + a
}

func (m *mockStore) SetArbitrage(_ context.Context, a domain.Arbitrage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := sortedKey(a.Symbol, a.ExchangeA, a.ExchangeB)
	m.arbitrages[key] = a
	return nil
}

func (m *mockStore) WriteArbitrage(ctx context.Context, b store.ArbitrageBatch) error {
	return storetest.WriteArbitrage(ctx, m, b)
}

func (m *mockStore) ListArbitrage(_ context.Context, q store.ArbitrageQuery) (store.ArbitragePage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.Arbitrage, 0, len(m.arbitrages))
	for _, a := range m.arbitrages {
		out = append(out, a)
	}
	return storetest.SelectArbitrage(out, q), nil
}

func (m *mockStore) GetArbitrage(_ context.Context, _ domain.ArbitrageType, symbol, exchangeA, exchangeB string) (*domain.Arbitrage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := sortedKey(symbol, exchangeA, exchangeB)
	a, ok := m.arbitrages[key]
	if !ok {
		return nil, nil
	}
	return &a, nil
}

func (m *mockStore) RemoveArbitrage(_ context.Context, _ domain.ArbitrageType, symbol, exchangeA, exchangeB string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := sortedKey(symbol, exchangeA, exchangeB)
	delete(m.arbitrages, key)
	return nil
}

func (m *mockStore) SetMarket(context.Context, domain.Market) error { panic("not implemented") }
func (m *mockStore) GetMarket(context.Context, string, string) (*domain.Market, error) {
	panic("not implemented")
}
func (m *mockStore) SetTicker(context.Context, domain.Ticker) error { panic("not implemented") }
func (m *mockStore) SetTickers(context.Context, []domain.Ticker) error {
	panic("not implemented")
}
func (m *mockStore) GetTicker(context.Context, string, string) (*domain.Ticker, error) {
	panic("not implemented")
}
func (m *mockStore) SetFundingRate(context.Context, domain.FundingRate) error {
	panic("not implemented")
}
func (m *mockStore) SetFundingRates(context.Context, []domain.FundingRate) error {
	panic("not implemented")
}
func (m *mockStore) GetFundingRate(context.Context, string, string) (*domain.FundingRate, error) {
	panic("not implemented")
}
func (m *mockStore) SetBalance(context.Context, domain.Balance) error { panic("not implemented") }
func (m *mockStore) ListBalances(context.Context, string, string) ([]domain.Balance, error) {
	panic("not implemented")
}
func (m *mockStore) FlushAll(context.Context) (int64, error) { panic("not implemented") }

// --- helpers ---

func d(s string) decimal.Decimal {
	return decimal.RequireFromString(s)
}

func makeFundingRate(exchange, symbol string, rate string, intervalHours int) domain.FundingRate {
	return domain.FundingRate{
		ExchangeID:      exchange,
		Symbol:          symbol,
		Rate:            d(rate),
		IntervalHours:   intervalHours,
		NextFundingTime: time.Now().Add(time.Hour),
		MarkPrice:       d("50000"),
		IndexPrice:      d("50000"),
		SourceTime:      time.Now(),
		FetchedAt:       time.Now(),
	}
}

func makeTicker(exchange, symbol string) domain.Ticker {
	return domain.Ticker{
		ExchangeID: exchange,
		Symbol:     symbol,
		Price:      d("50000"),
		Bid:        d("49999"),
		Ask:        d("50001"),
		Volume24h:  d("1000000"),
		SourceTime: time.Now(),
		ReceivedAt: time.Now(),
	}
}

// makeMarket is an ordinary trading crypto perpetual: a verified instrument, so
// the tests that are not about identity or state pair it. Identity tests use
// makeMarketOf, state tests withStatus.
func makeMarket(exchange, symbol string) domain.Market {
	return makeMarketOf(exchange, symbol, exchange+"-"+symbol, domain.AssetClassCrypto)
}

// makeMarketOf is a perpetual with the identity a venue reported for it.
func makeMarketOf(exchange, symbol, nativeID string, class domain.AssetClass) domain.Market {
	return domain.Market{
		ExchangeID:    exchange,
		Symbol:        symbol,
		NativeID:      nativeID,
		AssetClass:    class,
		MarketType:    domain.MarketTypePerpetual,
		Active:        true,
		TradingStatus: domain.TradingStatusTrading,
		NativeStatus:  "trading",
		TakerFee:      d("0.00055"),
		MakerFee:      d("0.0002"),
	}
}

// withStatus is m in another state, as the venue reports it.
func withStatus(m domain.Market, status domain.TradingStatus, native string) domain.Market {
	m.TradingStatus, m.NativeStatus = status, native
	return m
}

// --- tests ---

func TestRecompute_DirectionSwap_OverwritesSameKey(t *testing.T) {
	// Scenario: BTC/USDT:USDT on binance and bybit.
	// Round 1: binance has lower rate -> binance=long, bybit=short.
	// Round 2: rates flip -> bybit=long, binance=short.
	// After round 2, there must be exactly ONE arbitrage entry, not two.

	st := newMockStore()
	calc := NewCalculator(st, slog.Default())
	ctx := context.Background()
	sym := "BTC/USDT:USDT"
	exchanges := []string{"binance", "bybit"}

	// Round 1: binance rate=0.0001 (lower), bybit rate=0.0005 (higher).
	// Expected: long=binance, short=bybit.
	st.mu.Lock()
	st.fundingRates["binance"] = []domain.FundingRate{makeFundingRate("binance", sym, "0.0001", 8)}
	st.fundingRates["bybit"] = []domain.FundingRate{makeFundingRate("bybit", sym, "0.0005", 8)}
	st.tickers["binance"] = []domain.Ticker{makeTicker("binance", sym)}
	st.tickers["bybit"] = []domain.Ticker{makeTicker("bybit", sym)}
	st.markets["binance"] = []domain.Market{makeMarket("binance", sym)}
	st.markets["bybit"] = []domain.Market{makeMarket("bybit", sym)}
	st.mu.Unlock()

	if err := calc.Recompute(ctx, exchanges); err != nil {
		t.Fatalf("round 1 recompute: %v", err)
	}

	st.mu.Lock()
	if len(st.arbitrages) != 1 {
		t.Fatalf("round 1: expected 1 arbitrage, got %d", len(st.arbitrages))
	}
	for _, arb := range st.arbitrages {
		if arb.Funding.Long.ExchangeID != "binance" {
			t.Errorf("round 1: expected long=binance, got %s", arb.Funding.Long.ExchangeID)
		}
		if arb.Funding.Short.ExchangeID != "bybit" {
			t.Errorf("round 1: expected short=bybit, got %s", arb.Funding.Short.ExchangeID)
		}
	}
	st.mu.Unlock()

	// Round 2: flip the rates. bybit rate=0.0001 (lower), binance rate=0.0005 (higher).
	// Expected: long=bybit, short=binance.
	st.mu.Lock()
	st.fundingRates["binance"] = []domain.FundingRate{makeFundingRate("binance", sym, "0.0005", 8)}
	st.fundingRates["bybit"] = []domain.FundingRate{makeFundingRate("bybit", sym, "0.0001", 8)}
	st.mu.Unlock()

	if err := calc.Recompute(ctx, exchanges); err != nil {
		t.Fatalf("round 2 recompute: %v", err)
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	// Key assertion: exactly ONE arbitrage entry, not two.
	if len(st.arbitrages) != 1 {
		t.Fatalf("round 2: expected 1 arbitrage, got %d", len(st.arbitrages))
	}
	for _, arb := range st.arbitrages {
		if arb.Funding.Long.ExchangeID != "bybit" {
			t.Errorf("round 2: expected long=bybit, got %s", arb.Funding.Long.ExchangeID)
		}
		if arb.Funding.Short.ExchangeID != "binance" {
			t.Errorf("round 2: expected short=binance, got %s", arb.Funding.Short.ExchangeID)
		}
	}
}

func TestRecompute_ThreeExchanges_DirectionSwap(t *testing.T) {
	// Three exchanges: binance, bybit, okx.
	// This produces 3 pairs. When one pair flips direction, the other two
	// should be unaffected. Total should remain 3.

	st := newMockStore()
	calc := NewCalculator(st, slog.Default())
	ctx := context.Background()
	sym := "ETH/USDT:USDT"
	exchanges := []string{"binance", "bybit", "okx"}

	// Round 1 rates: binance=0.0001, bybit=0.0003, okx=0.0005.
	st.mu.Lock()
	for _, ex := range exchanges {
		st.tickers[ex] = []domain.Ticker{makeTicker(ex, sym)}
		st.markets[ex] = []domain.Market{makeMarket(ex, sym)}
	}
	st.fundingRates["binance"] = []domain.FundingRate{makeFundingRate("binance", sym, "0.0001", 8)}
	st.fundingRates["bybit"] = []domain.FundingRate{makeFundingRate("bybit", sym, "0.0003", 8)}
	st.fundingRates["okx"] = []domain.FundingRate{makeFundingRate("okx", sym, "0.0005", 8)}
	st.mu.Unlock()

	if err := calc.Recompute(ctx, exchanges); err != nil {
		t.Fatalf("round 1 recompute: %v", err)
	}

	st.mu.Lock()
	if len(st.arbitrages) != 3 {
		t.Fatalf("round 1: expected 3 arbitrages, got %d", len(st.arbitrages))
	}
	st.mu.Unlock()

	// Round 2: flip binance and bybit rates.
	// binance=0.0003, bybit=0.0001. okx stays at 0.0005.
	st.mu.Lock()
	st.fundingRates["binance"] = []domain.FundingRate{makeFundingRate("binance", sym, "0.0003", 8)}
	st.fundingRates["bybit"] = []domain.FundingRate{makeFundingRate("bybit", sym, "0.0001", 8)}
	st.mu.Unlock()

	if err := calc.Recompute(ctx, exchanges); err != nil {
		t.Fatalf("round 2 recompute: %v", err)
	}

	st.mu.Lock()
	defer st.mu.Unlock()

	// Still exactly 3 arbitrages — no duplicates from direction change.
	if len(st.arbitrages) != 3 {
		t.Fatalf("round 2: expected 3 arbitrages, got %d", len(st.arbitrages))
	}

	// Verify the binance-bybit pair flipped direction.
	key := sortedKey(sym, "binance", "bybit")
	arb, ok := st.arbitrages[key]
	if !ok {
		t.Fatal("round 2: binance-bybit arbitrage not found")
	}
	if arb.Funding.Long.ExchangeID != "bybit" {
		t.Errorf("round 2: binance-bybit pair expected long=bybit, got %s", arb.Funding.Long.ExchangeID)
	}
	if arb.Funding.Short.ExchangeID != "binance" {
		t.Errorf("round 2: binance-bybit pair expected short=binance, got %s", arb.Funding.Short.ExchangeID)
	}
}

func TestComputePair_LongShortAssignment(t *testing.T) {
	// Verify that long is always assigned to the exchange with the lower 8h rate.
	calc := NewCalculator(nil, slog.Default())
	sym := "BTC/USDT:USDT"
	now := time.Now().UTC()

	dataA := &exchangeData{
		funding: map[string]domain.FundingRate{
			sym: makeFundingRate("binance", sym, "0.0005", 8),
		},
		tickers: map[string]domain.Ticker{
			sym: makeTicker("binance", sym),
		},
		markets: map[string]domain.Market{
			sym: makeMarket("binance", sym),
		},
	}
	dataB := &exchangeData{
		funding: map[string]domain.FundingRate{
			sym: makeFundingRate("bybit", sym, "0.0001", 8),
		},
		tickers: map[string]domain.Ticker{
			sym: makeTicker("bybit", sym),
		},
		markets: map[string]domain.Market{
			sym: makeMarket("bybit", sym),
		},
	}

	arb := calc.computePair(sym, "binance", "bybit", dataA, dataB, now)
	if arb == nil {
		t.Fatal("computePair returned nil")
	}

	// bybit has lower rate (0.0001) so it should be long.
	if arb.Funding.Long.ExchangeID != "bybit" {
		t.Errorf("expected long=bybit, got %s", arb.Funding.Long.ExchangeID)
	}
	if arb.Funding.Short.ExchangeID != "binance" {
		t.Errorf("expected short=binance, got %s", arb.Funding.Short.ExchangeID)
	}

	// NetRate8h should be positive (short_rate - long_rate).
	if !arb.Funding.NetRate8h.IsPositive() {
		t.Errorf("expected positive NetRate8h, got %s", arb.Funding.NetRate8h)
	}
}

func TestComputeNextPayment_Simultaneous(t *testing.T) {
	// Both legs fire at the same time: next payment should be the combined net.
	// Long rate = -0.0043 (long holder receives: +0.0043)
	// Short rate = -0.00274305 (short holder pays: -0.00274305)
	// Expected combined = +0.0043 - 0.00274305 = +0.00155695
	now := time.Now().UTC()
	at := now.Add(2 * time.Hour)

	long := domain.ArbitrageLeg{
		ExchangeID:    "okx",
		FundingRate:   d("-0.0043154208523262"),
		IntervalHours: 4,
		NextFundingAt: at,
	}
	short := domain.ArbitrageLeg{
		ExchangeID:    "bybit",
		FundingRate:   d("-0.00274305"),
		IntervalHours: 4,
		NextFundingAt: at,
	}

	info := computeNextPayment(long, short, now)

	// Combined: long receives +0.0043154208523262, short pays -0.00274305
	// net = 0.0043154208523262 - 0.00274305 = 0.0015723708523262
	expected := d("0.0015723708523262")
	if !info.PaymentPct.Equal(expected) {
		t.Errorf("expected PaymentPct %s, got %s", expected, info.PaymentPct)
	}
	if info.ExchangeID != "both" {
		t.Errorf("expected exchange_id 'both', got %s", info.ExchangeID)
	}
	if !info.At.Equal(at) {
		t.Errorf("expected At %v, got %v", at, info.At)
	}
}

func TestComputeNextPayment_Simultaneous_WithinTolerance(t *testing.T) {
	// Legs fire 30s apart — still within the 1-minute tolerance.
	now := time.Now().UTC()
	longAt := now.Add(2 * time.Hour)
	shortAt := longAt.Add(30 * time.Second)

	long := domain.ArbitrageLeg{
		ExchangeID:    "okx",
		FundingRate:   d("-0.004"),
		IntervalHours: 4,
		NextFundingAt: longAt,
	}
	short := domain.ArbitrageLeg{
		ExchangeID:    "bybit",
		FundingRate:   d("0.002"),
		IntervalHours: 4,
		NextFundingAt: shortAt,
	}

	info := computeNextPayment(long, short, now)

	// Long receives +0.004, short receives +0.002 → combined = +0.006
	expected := d("0.006")
	if !info.PaymentPct.Equal(expected) {
		t.Errorf("expected PaymentPct %s, got %s", expected, info.PaymentPct)
	}
	if info.ExchangeID != "both" {
		t.Errorf("expected exchange_id 'both', got %s", info.ExchangeID)
	}
}

func TestComputeNextPayment_LongFirst(t *testing.T) {
	// Long fires 2 hours before short — only long's contribution.
	now := time.Now().UTC()
	longAt := now.Add(1 * time.Hour)
	shortAt := now.Add(3 * time.Hour)

	long := domain.ArbitrageLeg{
		ExchangeID:    "okx",
		FundingRate:   d("-0.004"),
		IntervalHours: 4,
		NextFundingAt: longAt,
	}
	short := domain.ArbitrageLeg{
		ExchangeID:    "bybit",
		FundingRate:   d("0.002"),
		IntervalHours: 8,
		NextFundingAt: shortAt,
	}

	info := computeNextPayment(long, short, now)

	// Only long fires: long holder receives +0.004
	expected := d("0.004")
	if !info.PaymentPct.Equal(expected) {
		t.Errorf("expected PaymentPct %s, got %s", expected, info.PaymentPct)
	}
	if info.ExchangeID != "okx" {
		t.Errorf("expected exchange_id 'okx', got %s", info.ExchangeID)
	}
	if info.Side != domain.PositionSideLong {
		t.Errorf("expected side Long, got %s", info.Side)
	}
}

func TestComputeNextPayment_ShortFirst(t *testing.T) {
	// Short fires before long — only short's contribution.
	now := time.Now().UTC()
	longAt := now.Add(3 * time.Hour)
	shortAt := now.Add(1 * time.Hour)

	long := domain.ArbitrageLeg{
		ExchangeID:    "okx",
		FundingRate:   d("-0.004"),
		IntervalHours: 8,
		NextFundingAt: longAt,
	}
	short := domain.ArbitrageLeg{
		ExchangeID:    "bybit",
		FundingRate:   d("-0.002"),
		IntervalHours: 4,
		NextFundingAt: shortAt,
	}

	info := computeNextPayment(long, short, now)

	// Only short fires: short holder pays -0.002
	expected := d("-0.002")
	if !info.PaymentPct.Equal(expected) {
		t.Errorf("expected PaymentPct %s, got %s", expected, info.PaymentPct)
	}
	if info.ExchangeID != "bybit" {
		t.Errorf("expected exchange_id 'bybit', got %s", info.ExchangeID)
	}
	if info.Side != domain.PositionSideShort {
		t.Errorf("expected side Short, got %s", info.Side)
	}
}

func TestRecompute_ExcludesStaleAndInvalidQuotes(t *testing.T) {
	sym := "BTC/USDT:USDT"
	exchanges := []string{"binance", "bybit"}
	staleTime := time.Now().Add(-time.Hour)

	tests := []struct {
		name   string
		mutate func(st *mockStore)
	}{
		{"stale ticker", func(st *mockStore) {
			tk := makeTicker("bybit", sym)
			tk.SourceTime = staleTime
			st.tickers["bybit"] = []domain.Ticker{tk}
		}},
		{"crossed ticker", func(st *mockStore) {
			tk := makeTicker("bybit", sym)
			tk.Bid, tk.Ask = d("50002"), d("50001")
			st.tickers["bybit"] = []domain.Ticker{tk}
		}},
		{"missing source time", func(st *mockStore) {
			tk := makeTicker("bybit", sym)
			tk.SourceTime = time.Time{}
			st.tickers["bybit"] = []domain.Ticker{tk}
		}},
		{"stale funding", func(st *mockStore) {
			fr := makeFundingRate("bybit", sym, "0.0005", 8)
			fr.FetchedAt = staleTime
			st.fundingRates["bybit"] = []domain.FundingRate{fr}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newMockStore()
			calc := NewCalculator(st, slog.Default())
			st.mu.Lock()
			st.fundingRates["binance"] = []domain.FundingRate{makeFundingRate("binance", sym, "0.0001", 8)}
			st.fundingRates["bybit"] = []domain.FundingRate{makeFundingRate("bybit", sym, "0.0005", 8)}
			st.tickers["binance"] = []domain.Ticker{makeTicker("binance", sym)}
			st.tickers["bybit"] = []domain.Ticker{makeTicker("bybit", sym)}
			st.markets["binance"] = []domain.Market{makeMarket("binance", sym)}
			st.markets["bybit"] = []domain.Market{makeMarket("bybit", sym)}
			tc.mutate(st)
			st.mu.Unlock()

			if err := calc.Recompute(context.Background(), exchanges); err != nil {
				t.Fatalf("recompute: %v", err)
			}
			st.mu.Lock()
			defer st.mu.Unlock()
			if len(st.arbitrages) != 0 {
				t.Fatalf("expected no arbitrage, got %d", len(st.arbitrages))
			}
		})
	}
}

func TestNormalizeRate8h(t *testing.T) {
	tests := []struct {
		name     string
		rate     string
		interval int
		want     string
		wantOK   bool
	}{
		{"8h is unchanged", "0.0001", 8, "0.0001", true},
		{"4h covers half the period", "0.0001", 4, "0.0002", true},
		{"1h covers an eighth of the period", "0.0001", 1, "0.0008", true},
		{"unknown interval is not normalized", "0.0001", 0, "0", false},
		{"negative interval is not normalized", "0.0001", -4, "0", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := normalizeRate8h(d(tc.rate), tc.interval)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !got.Equal(d(tc.want)) {
				t.Errorf("rate8h = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestComputePair_UnknownIntervalProducesNoOpportunity(t *testing.T) {
	sym := "BTC/USDT:USDT"
	build := func(exchange, rate string, interval int) *exchangeData {
		return &exchangeData{
			funding: map[string]domain.FundingRate{sym: makeFundingRate(exchange, sym, rate, interval)},
			tickers: map[string]domain.Ticker{sym: makeTicker(exchange, sym)},
			markets: map[string]domain.Market{sym: makeMarket(exchange, sym)},
		}
	}
	calc := NewCalculator(nil, slog.Default())
	now := time.Now().UTC()

	tests := []struct {
		name         string
		intA, intB   int
		wantProduced bool
	}{
		{"both known", 8, 4, true},
		{"first unknown", 0, 8, false},
		{"second unknown", 8, 0, false},
		{"both unknown", 0, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// A large rate on the unknown side is what produced the baseline's
			// bogus "apr 604.87"; it must never turn into an opportunity.
			arb := calc.computePair(sym, "binance", "htx", build("binance", "0.0001", tc.intA), build("htx", "0.0100", tc.intB), now)
			if (arb != nil) != tc.wantProduced {
				t.Fatalf("produced = %v, want %v", arb != nil, tc.wantProduced)
			}
		})
	}
}

func TestRecompute_ExcludesUnknownFundingInterval(t *testing.T) {
	sym := "BTC/USDT:USDT"
	exchanges := []string{"binance", "htx"}

	run := func(t *testing.T, htxInterval int) *mockStore {
		t.Helper()
		st := newMockStore()
		calc := NewCalculator(st, slog.Default())
		st.mu.Lock()
		st.fundingRates["binance"] = []domain.FundingRate{makeFundingRate("binance", sym, "0.0001", 8)}
		st.fundingRates["htx"] = []domain.FundingRate{makeFundingRate("htx", sym, "0.0100", htxInterval)}
		st.tickers["binance"] = []domain.Ticker{makeTicker("binance", sym)}
		st.tickers["htx"] = []domain.Ticker{makeTicker("htx", sym)}
		st.markets["binance"] = []domain.Market{makeMarket("binance", sym)}
		st.markets["htx"] = []domain.Market{makeMarket("htx", sym)}
		st.mu.Unlock()

		if err := calc.Recompute(context.Background(), exchanges); err != nil {
			t.Fatalf("recompute: %v", err)
		}
		return st
	}

	t.Run("unknown interval", func(t *testing.T) {
		st := run(t, 0)
		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.arbitrages) != 0 {
			t.Fatalf("expected no arbitrage from an unknown interval, got %d", len(st.arbitrages))
		}
	})

	t.Run("known interval is still produced", func(t *testing.T) {
		st := run(t, 8)
		st.mu.Lock()
		defer st.mu.Unlock()
		if len(st.arbitrages) != 1 {
			t.Fatalf("expected 1 arbitrage, got %d", len(st.arbitrages))
		}
	})
}

func TestComputeFullLoop_UnknownIntervalIsEmptyAndTerminates(t *testing.T) {
	long := domain.ArbitrageLeg{ExchangeID: "binance", IntervalHours: 0, FundingRate: d("0.0001")}
	short := domain.ArbitrageLeg{ExchangeID: "bybit", IntervalHours: 8, FundingRate: d("0.0005")}

	done := make(chan domain.FullLoopInfo, 1)
	go func() { done <- computeFullLoop(long, short) }()

	select {
	case got := <-done:
		if got.DurationHours != 0 || len(got.Payments) != 0 || !got.NetPctPerLoop.IsZero() {
			t.Errorf("expected an empty loop, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("computeFullLoop did not return for an unknown interval")
	}
}
