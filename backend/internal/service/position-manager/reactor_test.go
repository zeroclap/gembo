package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// ---------------------------------------------------------------------------
// Mock PositionStore
// ---------------------------------------------------------------------------

type mockPositionStore struct {
	mu        sync.Mutex
	positions map[string]*domain.Position
	orders    []domain.ExchangeOrder
	funding   map[string][]domain.FundingPayment
	// events is the deal timeline as it was written, and written the status of
	// each position as the store last had it, so that a change of status with no
	// event is noticed (see TestMain).
	events  []domain.DealEvent
	written map[string]domain.PositionStatus
	// held is the contracts of each leg as the store last had them, so that it
	// stamps a fill as the real one does.
	held map[string][2]decimal.Decimal
	// deals are the armed deals, and those that were (armed_test.go).
	deals []*domain.Deal
	// works are the work orders (work_store_test.go).
	works []*domain.WorkOrder
}

func newMockPositionStore() *mockPositionStore {
	return &mockPositionStore{
		positions: make(map[string]*domain.Position),
		orders:    nil,
		funding:   make(map[string][]domain.FundingPayment),
		written:   make(map[string]domain.PositionStatus),
		held:      make(map[string][2]decimal.Decimal),
	}
}

// see remembers the status a position was read with.
func (m *mockPositionStore) see(p *domain.Position) {
	if _, ok := m.written[p.ID]; !ok {
		m.written[p.ID] = p.Status
	}
	if _, ok := m.held[p.ID]; !ok {
		m.held[p.ID] = [2]decimal.Decimal{p.LongFilledQty, p.ShortFilledQty}
	}
}

// stampFill records on p that a leg grew, as the store's update does.
func (m *mockPositionStore) stampFill(p *domain.Position) {
	before, ok := m.held[p.ID]
	if ok && (p.LongFilledQty.GreaterThan(before[0]) || p.ShortFilledQty.GreaterThan(before[1])) {
		now := time.Now().UTC()
		p.LastFillAt = &now
	}
	m.held[p.ID] = [2]decimal.Decimal{p.LongFilledQty, p.ShortFilledQty}
}

func (m *mockPositionStore) record(events []domain.DealEvent) {
	for i := range events {
		events[i].ID = int64(len(m.events) + 1)
		m.events = append(m.events, events[i])
	}
}

// kinds is the event kinds the store holds, in the order they were written.
func (m *mockPositionStore) kinds() []domain.DealEventKind {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.DealEventKind, len(m.events))
	for i, e := range m.events {
		out[i] = e.Kind
	}
	return out
}

func (m *mockPositionStore) CreatePositionWithDeal(_ context.Context, d *domain.Deal, p *domain.Position, created domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.UserID == "" {
		p.UserID = "test-user-id"
	}
	d.ID, p.DealID = "deal-"+p.ID, "deal-"+p.ID
	m.positions[p.ID] = p
	m.written[p.ID] = p.Status
	m.record([]domain.DealEvent{created})
	return nil
}

func (m *mockPositionStore) GetPosition(_ context.Context, userID, id string) (*domain.Position, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.positions[id]
	if !ok {
		return nil, nil
	}
	if p.UserID != "" && p.UserID != userID {
		return nil, nil
	}
	m.see(p)
	return p, nil
}

func (m *mockPositionStore) ListPositions(_ context.Context, f domain.PositionFilter) ([]domain.Position, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Position
	for _, p := range m.positions {
		if f.UserID != "" && p.UserID != f.UserID {
			continue
		}
		if f.Symbol != "" && p.Symbol != f.Symbol {
			continue
		}
		if len(f.Status) > 0 {
			match := false
			for _, s := range f.Status {
				if p.Status == s {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		m.see(p)
		out = append(out, *p)
	}
	return out, nil
}

func (m *mockPositionStore) ChangePosition(ctx context.Context, userID, id string, change store.PositionChange) (*domain.Position, error) {
	p, err := m.GetPosition(ctx, userID, id)
	if err != nil || p == nil {
		return nil, err
	}
	row := *p
	events, err := change(&row)
	if err != nil {
		return p, err
	}
	*p = row // the tests hold the stored value
	if err := m.UpdatePosition(ctx, p, events...); err != nil {
		return nil, err
	}
	return p, nil
}

func (m *mockPositionStore) UpdatePosition(_ context.Context, p *domain.Position, events ...domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if before, ok := m.written[p.ID]; ok && before != p.Status && len(events) == 0 {
		noteUntraced(fmt.Sprintf("%s: %s -> %s", p.ID, before, p.Status))
	}
	m.written[p.ID] = p.Status
	m.stampFill(p)
	m.positions[p.ID] = p
	m.followWork(p)
	m.record(events)
	return nil
}

// RecordLiquidation behaves as the store does: an event for each venue order
// once, the legs merged, and "liquidated" for a closed position with a whole leg.
// An update of this mock takes the caller's position whole, which the store does
// not: TestRecordLiquidation in store/postgres checks that.
func (m *mockPositionStore) RecordLiquidation(_ context.Context, userID, positionID string,
	legs []domain.LegLiquidation, events ...domain.DealEvent) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.positions[positionID]
	if !ok || (p.UserID != "" && p.UserID != userID) {
		return false, nil
	}
	added := false
	for _, e := range events {
		if !slices.ContainsFunc(m.events, func(have domain.DealEvent) bool {
			return have.PositionID == e.PositionID && have.Kind == e.Kind && sameVenueOrder(have, e)
		}) {
			m.record([]domain.DealEvent{e})
			added = true
		}
	}
	merged := domain.MergeLiquidations(p.Liquidations, legs)
	changed := !slices.Equal(merged, p.Liquidations)
	p.Liquidations = merged
	if p.Status == domain.PositionStatusClosed && domain.LiquidatedWhole(merged) {
		p.CloseReason = domain.CloseReasonLiquidated
	}
	return added || changed, nil
}

func sameVenueOrder(a, b domain.DealEvent) bool {
	var x, y domain.LiquidationEvent
	if json.Unmarshal(a.Payload, &x) != nil || json.Unmarshal(b.Payload, &y) != nil {
		return false
	}
	return x.Leg == y.Leg && x.VenueOrderID == y.VenueOrderID
}

func (m *mockPositionStore) AppendDealEvents(_ context.Context, events ...domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record(events)
	return nil
}

func (m *mockPositionStore) DeletePosition(_ context.Context, userID, id string, events ...domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.positions[id]
	if ok && p.UserID != "" && p.UserID != userID {
		return nil
	}
	delete(m.positions, id)
	m.record(events)
	return nil
}

func (m *mockPositionStore) CreateOrder(_ context.Context, o *domain.ExchangeOrder) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o.UserID == "" {
		o.UserID = "test-user-id"
	}
	// As the database does: no two records with one client order ID on a venue.
	if o.ClientOrderID != "" {
		for _, e := range m.orders {
			if e.ExchangeID == o.ExchangeID && e.ClientOrderID == o.ClientOrderID {
				return fmt.Errorf("duplicate client order ID %s", o.ClientOrderID)
			}
		}
	}
	if o.ID == "" {
		o.ID = fmt.Sprintf("order-%d", len(m.orders)+1)
	}
	m.orders = append(m.orders, *o)
	return nil
}

func (m *mockPositionStore) UpdateOrder(_ context.Context, o *domain.ExchangeOrder) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.orders {
		if m.orders[i].ID == o.ID {
			unapplied := m.orders[i].Unapplied
			m.orders[i] = *o
			m.orders[i].Unapplied = unapplied
		}
	}
	return nil
}

func (m *mockPositionStore) ListOrdersByPosition(_ context.Context, userID, positionID string) ([]domain.ExchangeOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.ExchangeOrder
	for _, o := range m.orders {
		if o.PositionID == positionID && (userID == "" || o.UserID == userID) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (m *mockPositionStore) ListUnappliedOrders(_ context.Context) ([]domain.ExchangeOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.ExchangeOrder
	for _, o := range m.orders {
		if o.Unapplied {
			out = append(out, o)
		}
	}
	return out, nil
}

// ApplyFills does both writes or neither, as the store's transaction does, and
// keeps a position that is closing so.
func (m *mockPositionStore) ApplyFills(ctx context.Context, _ string, p *domain.Position, orderIDs []string,
	events ...domain.DealEvent) error {
	if p != nil {
		m.mu.Lock()
		if m.written[p.ID] == domain.PositionStatusClosing &&
			(p.Status == domain.PositionStatusOpen || p.Status == domain.PositionStatusPartiallyOpen) {
			p.Status = domain.PositionStatusClosing
		}
		m.mu.Unlock()
		if err := m.UpdatePosition(ctx, p, events...); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.orders {
		if slices.Contains(orderIDs, m.orders[i].ID) {
			m.orders[i].Unapplied = false
		}
	}
	return nil
}

func (m *mockPositionStore) ListUnresolvedOrders(_ context.Context) ([]domain.ExchangeOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.ExchangeOrder
	for _, o := range m.orders {
		if o.ClientOrderID != "" && unresolved(o.Status) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (m *mockPositionStore) CreateFundingPayment(_ context.Context, fp *domain.FundingPayment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if fp.UserID == "" {
		fp.UserID = "test-user-id"
	}
	m.funding[fp.PositionID] = append(m.funding[fp.PositionID], *fp)
	return nil
}

func (m *mockPositionStore) CreateFundingPaymentIfNotExists(_ context.Context, fp *domain.FundingPayment) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, existing := range m.funding[fp.PositionID] {
		if fp.ExternalID != "" &&
			existing.ExternalID == fp.ExternalID &&
			existing.UserID == fp.UserID &&
			existing.ExchangeID == fp.ExchangeID {
			return false, nil
		}
	}

	if fp.UserID == "" {
		fp.UserID = "test-user-id"
	}
	m.funding[fp.PositionID] = append(m.funding[fp.PositionID], *fp)
	return true, nil
}

func (m *mockPositionStore) ListFundingPayments(_ context.Context, _, positionID string) ([]domain.FundingPayment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.funding[positionID], nil
}

func (m *mockPositionStore) SumFundingPnL(_ context.Context, userID, positionID string) (decimal.Decimal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	sum := decimal.Zero
	for _, fp := range m.funding[positionID] {
		if userID != "" && fp.UserID != userID {
			continue
		}
		sum = sum.Add(fp.Payment)
	}
	return sum, nil
}

func (m *mockPositionStore) LatestFundingPayment(_ context.Context, _ string, positionID, exchangeID string) (*domain.FundingPayment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var latest *domain.FundingPayment
	for i := range m.funding[positionID] {
		fp := m.funding[positionID][i]
		if exchangeID != "" && fp.ExchangeID != exchangeID {
			continue
		}
		if latest == nil || fp.FundedAt.After(latest.FundedAt) {
			copy := fp
			latest = &copy
		}
	}

	return latest, nil
}

var _ store.PositionStore = (*mockPositionStore)(nil)

// ---------------------------------------------------------------------------
// Mock UserStore
// ---------------------------------------------------------------------------

type mockUserStore struct{}

func newMockUserStore() *mockUserStore {
	return &mockUserStore{}
}

func (m *mockUserStore) GetUserByEmail(_ context.Context, _ string) (*domain.User, error) {
	return nil, nil
}

func (m *mockUserStore) GetUserByID(_ context.Context, _ string) (*domain.User, error) {
	return nil, nil
}

func (m *mockUserStore) CreateUser(_ context.Context, _ *domain.User) error {
	return nil
}

func (m *mockUserStore) ListExchangeCredentialsByUserID(_ context.Context, _ string) ([]domain.ExchangeCredential, error) {
	return nil, nil
}

func (m *mockUserStore) ListExchangeCredentials(_ context.Context) ([]domain.ExchangeCredential, error) {
	return nil, nil
}

func (m *mockUserStore) GetExchangeCredentialByID(_ context.Context, _, _ string) (*domain.ExchangeCredential, error) {
	return nil, nil
}

func (m *mockUserStore) CreateExchangeCredential(_ context.Context, _ *domain.ExchangeCredential) error {
	return nil
}

func (m *mockUserStore) UpdateExchangeCredential(_ context.Context, _ *domain.ExchangeCredential) (bool, error) {
	return false, nil
}

func (m *mockUserStore) DeleteExchangeCredential(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (m *mockUserStore) GetWorkspaces(_ context.Context, _ string) ([]domain.ArbitrageWorkspace, error) {
	return []domain.ArbitrageWorkspace{}, nil
}

func (m *mockUserStore) SaveWorkspaces(_ context.Context, _ string, _ []domain.ArbitrageWorkspace) error {
	return nil
}

var _ store.UserStore = (*mockUserStore)(nil)

// ---------------------------------------------------------------------------
// Mock TradingExchange
// ---------------------------------------------------------------------------

type mockTradingExchange struct {
	id              string
	createdOrders   []mockOrderCall
	marginCalls     []string // SetMarginMode and TransferIsolatedMargin
	fetchedPosition *base.ExchangePosition
	fundingHistory  []base.FundingHistoryEntry
	lastOrderAmount float64 // track last order amount for FetchOrder
	trades          []base.Trade
	tradesErr       error
	tradeQueries    []base.TradeQuery
	ledger          base.LedgerPage
	ledgerErr       error
	// ledgerFn, when set, answers a ledger request instead of ledger.
	ledgerFn      func(base.LedgerQuery) (base.LedgerPage, error)
	ledgerQueries []base.LedgerQuery
	balances      []base.Balance
	balanceErr    error
	// onTransfer, when set, answers a margin transfer instead of adding it.
	onTransfer func(amount float64) error
	mu         sync.Mutex
}

type mockOrderCall struct {
	symbol string
	side   domain.OrderSide
	amount float64
}

func (m *mockTradingExchange) ID() string { return m.id }
func (m *mockTradingExchange) Run(_ context.Context) error {
	return nil
}
func (m *mockTradingExchange) Markets(_ context.Context) ([]domain.Market, error) {
	return nil, nil
}
func (m *mockTradingExchange) Tickers(_ context.Context, _ []string) (<-chan domain.Ticker, error) {
	return nil, nil
}
func (m *mockTradingExchange) FundingRates(_ context.Context) (<-chan domain.FundingRate, error) {
	return nil, nil
}
func (m *mockTradingExchange) CreateMarketOrder(_ context.Context, symbol string, side domain.OrderSide, amount float64, _ string) (*domain.ExchangeOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createdOrders = append(m.createdOrders, mockOrderCall{symbol: symbol, side: side, amount: amount})
	m.lastOrderAmount = amount
	return &domain.ExchangeOrder{
		ExchangeOrderID: "mock-order-123",
		Status:          "closed", // CCXT uses "closed" for filled
		FilledQty:       decimal.NewFromFloat(amount),
		AveragePrice:    decimal.NewFromFloat(50000),
		Cost:            decimal.NewFromFloat(amount * 50000),
		FeeCost:         decimal.NewFromFloat(0.5),
	}, nil
}
func (m *mockTradingExchange) CloseMarketOrder(_ context.Context, symbol string, side domain.OrderSide, amount float64, _ string) (*domain.ExchangeOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createdOrders = append(m.createdOrders, mockOrderCall{symbol: symbol, side: side, amount: amount})
	m.lastOrderAmount = amount
	return &domain.ExchangeOrder{
		ExchangeOrderID: "mock-order-123",
		Status:          "closed",
		FilledQty:       decimal.NewFromFloat(amount),
		AveragePrice:    decimal.NewFromFloat(50000),
		Cost:            decimal.NewFromFloat(amount * 50000),
		FeeCost:         decimal.NewFromFloat(0.5),
	}, nil
}
func (m *mockTradingExchange) FetchOrder(_ context.Context, _, _ string) (*domain.ExchangeOrder, error) {
	m.mu.Lock()
	amount := m.lastOrderAmount
	m.mu.Unlock()
	return &domain.ExchangeOrder{
		ExchangeOrderID: "mock-order-123",
		Status:          "closed",
		FilledQty:       decimal.NewFromFloat(amount),
		AveragePrice:    decimal.NewFromFloat(50000),
		Cost:            decimal.NewFromFloat(amount * 50000),
		FeeCost:         decimal.NewFromFloat(0.5),
	}, nil
}

// FetchOrderByClientID: the mock has no order that was sent and failed. Tests of
// that use fakeVenue (orders_test.go).
func (m *mockTradingExchange) FetchOrderByClientID(_ context.Context, _, _ string) (*domain.ExchangeOrder, error) {
	return nil, base.ErrOrderNotFound
}
func (m *mockTradingExchange) FetchPosition(_ context.Context, _ string) (*base.ExchangePosition, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fetchedPosition, nil
}
func (m *mockTradingExchange) FetchPositions(_ context.Context) ([]base.ExchangePosition, error) {
	if m.fetchedPosition == nil {
		return nil, nil
	}
	return []base.ExchangePosition{*m.fetchedPosition}, nil
}
func (m *mockTradingExchange) FetchBalance(_ context.Context) ([]base.Balance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.balances, m.balanceErr
}

func (m *mockTradingExchange) FetchLedger(_ context.Context, q base.LedgerQuery) (base.LedgerPage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ledgerQueries = append(m.ledgerQueries, q)
	if m.ledgerFn != nil {
		return m.ledgerFn(q)
	}
	return m.ledger, m.ledgerErr
}

func (m *mockTradingExchange) Positions(_ context.Context) (<-chan []base.ExchangePosition, error) {
	return nil, nil
}
func (m *mockTradingExchange) Balances(_ context.Context) (<-chan []base.Balance, error) {
	return nil, nil
}
func (m *mockTradingExchange) FundingHistory(_ context.Context) (<-chan []base.FundingHistoryEntry, error) {
	ch := make(chan []base.FundingHistoryEntry, 1)
	m.mu.Lock()
	entries := make([]base.FundingHistoryEntry, len(m.fundingHistory))
	copy(entries, m.fundingHistory)
	m.mu.Unlock()
	ch <- entries
	close(ch)
	return ch, nil
}
func (m *mockTradingExchange) SetMarginMode(_ context.Context, _, mode string, leverage int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marginCalls = append(m.marginCalls, fmt.Sprintf("set %s %d", mode, leverage))
	return nil
}
func (m *mockTradingExchange) TransferIsolatedMargin(_ context.Context, _ string, side domain.PositionSide, amount float64) error {
	m.mu.Lock()
	m.marginCalls = append(m.marginCalls, fmt.Sprintf("transfer %s %g", side, amount))
	answer := m.onTransfer
	m.mu.Unlock()
	if answer != nil {
		return answer(amount)
	}
	m.addMargin(amount)
	return nil
}

// addMargin is the venue adding margin to the position it holds.
func (m *mockTradingExchange) addMargin(amount float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fetchedPosition != nil {
		p := *m.fetchedPosition
		p.Collateral = p.Collateral.Add(decimal.NewFromFloat(amount))
		m.fetchedPosition = &p
	}
}
func (m *mockTradingExchange) FetchTrades(_ context.Context, q base.TradeQuery) ([]base.Trade, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tradeQueries = append(m.tradeQueries, q)
	var out []base.Trade
	for _, tr := range m.trades {
		if q.OrderID == "" || q.OrderID == tr.OrderID {
			out = append(out, tr)
		}
	}
	return out, m.tradesErr
}
func (m *mockTradingExchange) HasCredentials() bool { return true }

var _ base.PrivateExchange = (*mockTradingExchange)(nil)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func newTestTrader(ps store.PositionStore, exchanges ...base.PrivateExchange) *Trader {
	reg := base.NewPrivateExchangeRegistry()
	for _, e := range exchanges {
		reg.Register(e)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	rc := goredis.NewClient(&goredis.Options{
		Addr:        "localhost:0", // stub, won't connect
		DialTimeout: time.Millisecond,
	})
	// Every market takes any order of a whole thousandth, so that tests that are
	// not about order limits are not tripped by them (issue #48). Tests that are
	// set their own markets.
	ms := newMockMarketStore()
	ms.fallback = &domain.Market{
		ContractSize: decimal.NewFromInt(1),
		MinAmount:    decimal.RequireFromString("0.001"),
		AmountStep:   decimal.RequireFromString("0.001"),
	}
	tr := &Trader{
		registry:    reg,
		store:       ps,
		userStore:   newMockUserStore(),
		marketStore: ms,
		redis:       rc,
		logger:      logger,
		cfg:         config.PositionManagerConfig{Leverage: 1},
		quality:     domain.DefaultQualityPolicy(),
		clients:     make(map[string]cachedClient),

		marginClients: make(map[string]cachedClient),
		margins:       marginStoreOf(ps),
		urgent:        make(chan urgentClose, urgentCloses),
		closeReaders:  make(map[string]cachedClient),
	}
	// Tests that are about the order guard set their own (issue #66).
	setGuard(tr, openSettings())
	// Every feed is current, unless a test is about one that is not (issue #68).
	tr.feeds = currentFeeds(tr.logger)
	return tr
}

// marginStoreOf keeps margin transfers beside the positions of ps, which takes
// their notes and events.
func marginStoreOf(ps store.PositionStore) *storetest.MarginTransfers {
	m := &storetest.MarginTransfers{Events: ps.AppendDealEvents}
	if mock, ok := ps.(*mockPositionStore); ok {
		m.Note = func(_, positionID string, change func(string) string) {
			mock.mu.Lock()
			defer mock.mu.Unlock()
			if p := mock.positions[positionID]; p != nil {
				p.ErrorMessage = change(p.ErrorMessage)
			}
		}
	}
	return m
}

func dec(v string) decimal.Decimal {
	d, _ := decimal.NewFromString(v)
	return d
}

func newOpenPosition() *domain.Position {
	return &domain.Position{
		ID:                "pos-1",
		UserID:            "test-user-id",
		Symbol:            "BTC/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
		LongFilledQty:     dec("0.1"),
		ShortFilledQty:    dec("0.1"),
		LongEntryPrice:    dec("50000"),
		ShortEntryPrice:   dec("50100"),
	}
}

// ---------------------------------------------------------------------------
// Tests: matchLeg
// ---------------------------------------------------------------------------

func TestMatchLeg_LongMatch(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideLong,
	}

	leg := tr.matchLeg(p, event)
	if leg != "long" {
		t.Errorf("expected long, got %q", leg)
	}
}

func TestMatchLeg_ShortMatch(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		ExchangeID: "okx",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideShort,
	}

	leg := tr.matchLeg(p, event)
	if leg != "short" {
		t.Errorf("expected short, got %q", leg)
	}
}

func TestMatchLeg_ExchangeIDDeterminesLeg(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	// Exchange matches long — even if side says "short", the exchange ID
	// determines the leg in the arbitrage system (each exchange holds one side).
	event := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideShort,
	}

	leg := tr.matchLeg(p, event)
	if leg != "long" {
		t.Errorf("expected long (exchange ID determines leg), got %q", leg)
	}
}

func TestMatchLeg_UnknownExchange(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		ExchangeID: "binance",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideLong,
	}

	leg := tr.matchLeg(p, event)
	if leg != "" {
		t.Errorf("expected empty, got %q", leg)
	}
}

// ---------------------------------------------------------------------------
// Tests: applyPositionEvent
// ---------------------------------------------------------------------------

func TestApplyPositionEvent_Long(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		MarkPrice:        dec("51000"),
		UnrealizedPnL:    dec("100"),
		LiquidationPrice: dec("40000"),
		Leverage:         dec("10"),
		MarginMode:       "cross",
		Notional:         dec("5100"),
	}

	tr.applyPositionEvent(p, event, "long")

	if !p.LongMarkPrice.Equal(dec("51000")) {
		t.Errorf("expected LongMarkPrice 51000, got %s", p.LongMarkPrice)
	}
	if !p.LongUnrealizedPnL.Equal(dec("100")) {
		t.Errorf("expected LongUnrealizedPnL 100, got %s", p.LongUnrealizedPnL)
	}
	if !p.LongLiquidationPrice.Equal(dec("40000")) {
		t.Errorf("expected LongLiquidationPrice 40000, got %s", p.LongLiquidationPrice)
	}
	if !p.LongLeverage.Equal(dec("10")) {
		t.Errorf("expected LongLeverage 10, got %s", p.LongLeverage)
	}
	if p.LongMarginMode != "cross" {
		t.Errorf("expected LongMarginMode cross, got %s", p.LongMarginMode)
	}
	if !p.LongNotional.Equal(dec("5100")) {
		t.Errorf("expected LongNotional 5100, got %s", p.LongNotional)
	}
	// Short fields should remain untouched.
	if !p.ShortMarkPrice.IsZero() {
		t.Errorf("expected ShortMarkPrice zero, got %s", p.ShortMarkPrice)
	}
}

func TestApplyPositionEvent_Short(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		MarkPrice:        dec("50200"),
		UnrealizedPnL:    dec("-50"),
		LiquidationPrice: dec("65000"),
		Leverage:         dec("5"),
		MarginMode:       "isolated",
		Notional:         dec("5020"),
	}

	tr.applyPositionEvent(p, event, "short")

	if !p.ShortMarkPrice.Equal(dec("50200")) {
		t.Errorf("expected ShortMarkPrice 50200, got %s", p.ShortMarkPrice)
	}
	if !p.ShortUnrealizedPnL.Equal(dec("-50")) {
		t.Errorf("expected ShortUnrealizedPnL -50, got %s", p.ShortUnrealizedPnL)
	}
	if !p.ShortLiquidationPrice.Equal(dec("65000")) {
		t.Errorf("expected ShortLiquidationPrice 65000, got %s", p.ShortLiquidationPrice)
	}
	if !p.ShortLeverage.Equal(dec("5")) {
		t.Errorf("expected ShortLeverage 5, got %s", p.ShortLeverage)
	}
	if p.ShortMarginMode != "isolated" {
		t.Errorf("expected ShortMarginMode isolated, got %s", p.ShortMarginMode)
	}
	if !p.ShortNotional.Equal(dec("5020")) {
		t.Errorf("expected ShortNotional 5020, got %s", p.ShortNotional)
	}
}

// ---------------------------------------------------------------------------
// Tests: detectAction
// ---------------------------------------------------------------------------

func TestDetectAction_NoneWhenContractsMatchFilled(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		Contracts: dec("0.1"), // matches LongFilledQty
	}

	action := tr.detectAction(p, event, "long")
	if action != reactorActionNone {
		t.Errorf("expected reactorActionNone, got %d", action)
	}
}

func TestDetectAction_NoneWhenFilledQtyZero(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	p.LongFilledQty = decimal.Zero // not yet filled
	event := &domain.ExchangePositionEvent{
		Contracts: dec("0.1"),
	}

	action := tr.detectAction(p, event, "long")
	if action != reactorActionNone {
		t.Errorf("expected reactorActionNone (filled is zero), got %d", action)
	}
}

func TestDetectAction_AutoCloseWhenContractsZero(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		Contracts: decimal.Zero, // fully closed
	}

	action := tr.detectAction(p, event, "long")
	if action != reactorActionAutoClose {
		t.Errorf("expected reactorActionAutoClose, got %d", action)
	}
}

func TestDetectAction_AutoCloseOnShortLeg(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		Contracts: decimal.Zero,
	}

	action := tr.detectAction(p, event, "short")
	if action != reactorActionAutoClose {
		t.Errorf("expected reactorActionAutoClose for short, got %d", action)
	}
}

func TestDetectAction_RebalanceOnPartialClose(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	p.LongFilledQty = dec("1.0")
	event := &domain.ExchangePositionEvent{
		Contracts: dec("0.5"), // reduced from 1.0 to 0.5 (50% reduction, well above 1%)
	}

	action := tr.detectAction(p, event, "long")
	if action != reactorActionRebalance {
		t.Errorf("expected reactorActionRebalance, got %d", action)
	}
}

func TestDetectAction_NoneWithinTolerance(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	p.LongFilledQty = dec("1.0")
	// Contracts differ by 0.005 — within 1% tolerance of 1.0 (threshold = 0.01)
	event := &domain.ExchangePositionEvent{
		Contracts: dec("0.995"),
	}

	action := tr.detectAction(p, event, "long")
	if action != reactorActionNone {
		t.Errorf("expected reactorActionNone (within tolerance), got %d", action)
	}
}

// ---------------------------------------------------------------------------
// Tests: otherLeg
// ---------------------------------------------------------------------------

func TestOtherLeg(t *testing.T) {
	if otherLeg("long") != "short" {
		t.Errorf("otherLeg(long) should be short")
	}
	if otherLeg("short") != "long" {
		t.Errorf("otherLeg(short) should be long")
	}
}

// ---------------------------------------------------------------------------
// Tests: handlePositionEvent (integration with mocks)
// ---------------------------------------------------------------------------

func TestHandlePositionEvent_UpdatesState(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	ps.positions[p.ID] = p

	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"})

	event := &domain.ExchangePositionEvent{
		ExchangeID:       "bybit",
		Symbol:           "BTC/USDT:USDT",
		Side:             domain.PositionSideLong,
		Contracts:        dec("0.1"),
		MarkPrice:        dec("51000"),
		UnrealizedPnL:    dec("100"),
		LiquidationPrice: dec("40000"),
		Leverage:         dec("10"),
		MarginMode:       "cross",
		Notional:         dec("5100"),
	}

	if err := tr.handlePositionEvent(context.Background(), event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()

	if !updated.LongMarkPrice.Equal(dec("51000")) {
		t.Errorf("expected LongMarkPrice 51000, got %s", updated.LongMarkPrice)
	}
	if !updated.LongLiquidationPrice.Equal(dec("40000")) {
		t.Errorf("expected LongLiquidationPrice 40000, got %s", updated.LongLiquidationPrice)
	}
}

func TestHandlePositionEvent_NoMatchForDifferentSymbol(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	ps.positions[p.ID] = p

	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"})

	event := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "ETH/USDT:USDT", // different symbol
		Side:       domain.PositionSideLong,
		Contracts:  dec("0.1"),
		MarkPrice:  dec("3000"),
	}

	if err := tr.handlePositionEvent(context.Background(), event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Position should be unchanged (mark price still zero).
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()

	if !updated.LongMarkPrice.IsZero() {
		t.Errorf("expected LongMarkPrice to be unchanged (zero), got %s", updated.LongMarkPrice)
	}
}

func TestHandlePositionEvent_IgnoresClosedPositions(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	p.Status = domain.PositionStatusClosed // closed
	ps.positions[p.ID] = p

	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"})

	event := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideLong,
		Contracts:  decimal.Zero,
		MarkPrice:  dec("51000"),
	}

	if err := tr.handlePositionEvent(context.Background(), event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Position should remain closed (the filter excludes closed positions).
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()

	if updated.Status != domain.PositionStatusClosed {
		t.Errorf("expected status to remain closed, got %s", updated.Status)
	}
	if !updated.LongMarkPrice.IsZero() {
		t.Errorf("expected LongMarkPrice unchanged, got %s", updated.LongMarkPrice)
	}
}

// ---------------------------------------------------------------------------
// Tests: autoCloseRemainingLeg
// ---------------------------------------------------------------------------

func TestAutoCloseRemainingLeg_ClosesShort(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, okxMock)

	// Long leg was closed externally — close the short.
	tr.autoCloseRemainingLeg(context.Background(), p, "long")

	// Verify market order was placed.
	okxMock.mu.Lock()
	defer okxMock.mu.Unlock()
	if len(okxMock.createdOrders) != 1 {
		t.Fatalf("expected 1 order on okx, got %d", len(okxMock.createdOrders))
	}
	order := okxMock.createdOrders[0]
	if order.side != "buy" {
		t.Errorf("expected buy order to close short, got %s", order.side)
	}
	if order.symbol != "BTC/USDT:USDT" {
		t.Errorf("expected symbol BTC/USDT:USDT, got %s", order.symbol)
	}

	// Verify position was closed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if updated.Status != domain.PositionStatusClosed {
		t.Errorf("expected status closed, got %s", updated.Status)
	}
	if updated.CloseReason != domain.CloseReasonAutoClose {
		t.Errorf("expected close reason auto_close, got %s", updated.CloseReason)
	}
	if updated.ClosedAt == nil {
		t.Error("expected ClosedAt to be set")
	}

	// Verify order was recorded.
	ps.mu.Lock()
	orders := ps.orders
	ps.mu.Unlock()
	if len(orders) != 1 {
		t.Fatalf("expected 1 order record, got %d", len(orders))
	}
	if orders[0].Leg != "short" {
		t.Errorf("expected order leg short, got %s", orders[0].Leg)
	}
	if orders[0].Action != "close" {
		t.Errorf("expected action close, got %s", orders[0].Action)
	}
}

func TestAutoCloseRemainingLeg_ClosesLong(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	ps.positions[p.ID] = p

	bybitMock := &mockTradingExchange{id: "bybit"}
	tr := newTestTrader(ps, bybitMock, &mockTradingExchange{id: "okx"})

	// Short leg was closed externally — close the long.
	tr.autoCloseRemainingLeg(context.Background(), p, "short")

	bybitMock.mu.Lock()
	defer bybitMock.mu.Unlock()
	if len(bybitMock.createdOrders) != 1 {
		t.Fatalf("expected 1 order on bybit, got %d", len(bybitMock.createdOrders))
	}
	order := bybitMock.createdOrders[0]
	if order.side != "sell" {
		t.Errorf("expected sell order to close long, got %s", order.side)
	}
}

func TestAutoCloseRemainingLeg_BothLegsAlreadyClosed(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	p.ShortFilledQty = decimal.Zero // short already has zero qty
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, okxMock)

	// Long was closed externally, short is already zero — should just update status.
	tr.autoCloseRemainingLeg(context.Background(), p, "long")

	// No market order should be placed.
	okxMock.mu.Lock()
	defer okxMock.mu.Unlock()
	if len(okxMock.createdOrders) != 0 {
		t.Errorf("expected no orders when remaining qty is zero, got %d", len(okxMock.createdOrders))
	}

	// Position should still be closed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if updated.Status != domain.PositionStatusClosed {
		t.Errorf("expected status closed, got %s", updated.Status)
	}
}

// ---------------------------------------------------------------------------
// Tests: rebalanceOtherLeg
// ---------------------------------------------------------------------------

func TestRebalanceOtherLeg_ReducesShort(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	p.LongFilledQty = dec("1.0")
	p.ShortFilledQty = dec("1.0")
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, okxMock)

	// Long was reduced to 0.6 — rebalance short by delta of 0.4.
	tr.rebalanceOtherLeg(context.Background(), p, "long", dec("0.6"))

	okxMock.mu.Lock()
	defer okxMock.mu.Unlock()
	if len(okxMock.createdOrders) != 1 {
		t.Fatalf("expected 1 order on okx, got %d", len(okxMock.createdOrders))
	}
	order := okxMock.createdOrders[0]
	if order.side != "buy" {
		t.Errorf("expected buy order to reduce short, got %s", order.side)
	}
	// Delta = 1.0 - 0.6 = 0.4
	expectedAmount := 0.4
	if order.amount != expectedAmount {
		t.Errorf("expected amount %f, got %f", expectedAmount, order.amount)
	}

	// Verify position was updated.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if updated.Status != domain.PositionStatusPartiallyOpen {
		t.Errorf("expected status partially_open, got %s", updated.Status)
	}
	if !updated.LongFilledQty.Equal(dec("0.6")) {
		t.Errorf("expected LongFilledQty 0.6, got %s", updated.LongFilledQty)
	}
	// ShortFilledQty = 1.0 - 0.4 (filled) = 0.6
	if !updated.ShortFilledQty.Equal(dec("0.6")) {
		t.Errorf("expected ShortFilledQty 0.6, got %s", updated.ShortFilledQty)
	}
}

// A read taken before a size increase shows the smaller size it had. It is not
// a partial close, and nothing is reduced for it; one taken afterwards is
// (issue #362).
func TestReactorIgnoresAReadOlderThanTheLastFill(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, okxMock)

	readAt := time.Now().UTC().Add(-2 * time.Second)
	// The increase: both legs now hold 0.2.
	grown, err := ps.GetPosition(context.Background(), p.UserID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	grown.LongFilledQty, grown.ShortFilledQty = dec("0.2"), dec("0.2")
	if err := ps.UpdatePosition(context.Background(), grown); err != nil {
		t.Fatal(err)
	}
	if grown.LastFillAt == nil {
		t.Fatal("the write that grew the legs stamped no fill")
	}

	long := &domain.ExchangePositionEvent{
		UserID: p.UserID, CredentialID: p.LongCredentialID, ExchangeID: "bybit", Symbol: p.Symbol,
		Side: domain.PositionSideLong, Contracts: dec("0.1"), Source: domain.PositionEventSourceStream,
	}
	for _, at := range []time.Time{readAt, *grown.LastFillAt, grown.LastFillAt.Add(fillSettle - time.Millisecond)} {
		old := *long
		old.Timestamp = at
		if err := tr.handlePositionEvent(context.Background(), &old); err != nil {
			t.Fatal(err)
		}
	}
	closed := *long
	closed.Contracts, closed.Timestamp = decimal.Zero, readAt
	if err := tr.handlePositionEvent(context.Background(), &closed); err != nil {
		t.Fatal(err)
	}
	if n := len(okxMock.createdOrders); n != 0 {
		t.Fatalf("%d orders sent on reads older than the fill, want none", n)
	}
	got, _ := ps.GetPosition(context.Background(), p.UserID, p.ID)
	if !got.LongFilledQty.Equal(dec("0.2")) || !got.ShortFilledQty.Equal(dec("0.2")) || got.Status != domain.PositionStatusOpen {
		t.Fatalf("position = %s/%s %s, want 0.2/0.2 open", got.LongFilledQty, got.ShortFilledQty, got.Status)
	}

	// A read taken once the fill has settled is a real partial close.
	later := *long
	later.Timestamp = grown.LastFillAt.Add(fillSettle)
	if err := tr.handlePositionEvent(context.Background(), &later); err != nil {
		t.Fatal(err)
	}
	if n := len(okxMock.createdOrders); n != 1 {
		t.Fatalf("%d orders sent on a later partial close, want 1", n)
	}
}

func TestReadBeforeFill(t *testing.T) {
	filled := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	p := &domain.Position{LastFillAt: &filled}
	before := filled.Add(-time.Second)
	cases := []struct {
		name  string
		p     *domain.Position
		event domain.ExchangePositionEvent
		want  bool
	}{
		{"older", p, domain.ExchangePositionEvent{Timestamp: before}, true},
		{"reconciliation", p, domain.ExchangePositionEvent{Timestamp: before, Source: domain.PositionEventSourceReconcile}, false},
		{"of unknown age", p, domain.ExchangePositionEvent{}, false},
		{"no fill recorded", &domain.Position{}, domain.ExchangePositionEvent{Timestamp: before}, false},
		{"later", p, domain.ExchangePositionEvent{Timestamp: filled.Add(fillSettle)}, false},
	}
	for _, c := range cases {
		if got := readBeforeFill(c.p, &c.event); got != c.want {
			t.Errorf("%s: readBeforeFill = %t, want %t", c.name, got, c.want)
		}
	}
}

func TestRebalanceOtherLeg_ReducesLong(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	p.LongFilledQty = dec("2.0")
	p.ShortFilledQty = dec("2.0")
	ps.positions[p.ID] = p

	bybitMock := &mockTradingExchange{id: "bybit"}
	tr := newTestTrader(ps, bybitMock, &mockTradingExchange{id: "okx"})

	// Short was reduced to 1.5 — rebalance long by delta of 0.5.
	tr.rebalanceOtherLeg(context.Background(), p, "short", dec("1.5"))

	bybitMock.mu.Lock()
	defer bybitMock.mu.Unlock()
	if len(bybitMock.createdOrders) != 1 {
		t.Fatalf("expected 1 order on bybit, got %d", len(bybitMock.createdOrders))
	}
	order := bybitMock.createdOrders[0]
	if order.side != "sell" {
		t.Errorf("expected sell order to reduce long, got %s", order.side)
	}
}

// The other leg is never taken below what the changed leg still holds, also
// when it was the smaller one before.
func TestRebalanceOtherLeg_StopsAtWhatTheChangedLegHolds(t *testing.T) {
	tests := []struct {
		name, short string
		want        []float64
		left        string
	}{
		// Long was reduced from 1.0 to 0.2, so 0.8 went, of which the short is
		// only 0.1 larger than what is left.
		{"the other leg is a little larger", "0.3", []float64{0.1}, "0.2"},
		{"the other leg is already smaller", "0.1", nil, "0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ps := newMockPositionStore()
			p := newOpenPosition()
			p.LongFilledQty = dec("1.0")
			p.ShortFilledQty = dec(tt.short)
			ps.positions[p.ID] = p

			okxMock := &mockTradingExchange{id: "okx"}
			tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, okxMock)

			tr.rebalanceOtherLeg(context.Background(), p, "long", dec("0.2"))

			wantAmounts(t, "okx", okxMock.orderAmounts(), tt.want...)
			got := ps.positions[p.ID]
			if !got.LongFilledQty.Equal(dec("0.2")) || !got.ShortFilledQty.Equal(dec(tt.left)) {
				t.Errorf("legs %s and %s, want 0.2 and %s", got.LongFilledQty, got.ShortFilledQty, tt.left)
			}
		})
	}
}

func TestRebalanceOtherLeg_NoDeltaNoOrder(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	p.LongFilledQty = dec("1.0")
	p.ShortFilledQty = dec("1.0")
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, okxMock)

	// Long remains at 1.0 — delta is 0, no rebalance needed.
	tr.rebalanceOtherLeg(context.Background(), p, "long", dec("1.0"))

	okxMock.mu.Lock()
	defer okxMock.mu.Unlock()
	if len(okxMock.createdOrders) != 0 {
		t.Errorf("expected no orders when delta is zero, got %d", len(okxMock.createdOrders))
	}
}

// ---------------------------------------------------------------------------
// Mock TradingExchange — zero-fill variant
// ---------------------------------------------------------------------------

// mockZeroFillExchange simulates an exchange where CreateMarketOrder returns
// FilledQty=0, which happens in production when the exchange acknowledges the
// order but CCXT's Filled field is nil (floatToDecimal(nil) → decimal.Zero).
type mockZeroFillExchange struct {
	id            string
	createdOrders []mockOrderCall
	mu            sync.Mutex
}

func (m *mockZeroFillExchange) ID() string { return m.id }
func (m *mockZeroFillExchange) Run(_ context.Context) error {
	return nil
}
func (m *mockZeroFillExchange) Markets(_ context.Context) ([]domain.Market, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) Tickers(_ context.Context, _ []string) (<-chan domain.Ticker, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) FundingRates(_ context.Context) (<-chan domain.FundingRate, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) CreateMarketOrder(_ context.Context, symbol string, side domain.OrderSide, amount float64, _ string) (*domain.ExchangeOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createdOrders = append(m.createdOrders, mockOrderCall{symbol: symbol, side: side, amount: amount})
	// Simulate exchange returning zero fill — order acknowledged but not yet confirmed.
	return &domain.ExchangeOrder{
		ExchangeOrderID: "mock-order-zerofill",
		Status:          "open",
		FilledQty:       decimal.Zero, // This is what floatToDecimal(nil) returns
		AveragePrice:    decimal.Zero,
		Cost:            decimal.Zero,
		FeeCost:         decimal.Zero,
	}, nil
}
func (m *mockZeroFillExchange) CloseMarketOrder(_ context.Context, symbol string, side domain.OrderSide, amount float64, _ string) (*domain.ExchangeOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createdOrders = append(m.createdOrders, mockOrderCall{symbol: symbol, side: side, amount: amount})
	return &domain.ExchangeOrder{
		ExchangeOrderID: "mock-order-zerofill",
		Status:          "open",
		FilledQty:       decimal.Zero,
		AveragePrice:    decimal.Zero,
		Cost:            decimal.Zero,
		FeeCost:         decimal.Zero,
	}, nil
}
func (m *mockZeroFillExchange) FetchOrderByClientID(_ context.Context, _, _ string) (*domain.ExchangeOrder, error) {
	return nil, base.ErrOrderNotFound
}
func (m *mockZeroFillExchange) FetchOrder(_ context.Context, _, _ string) (*domain.ExchangeOrder, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) FetchPosition(_ context.Context, _ string) (*base.ExchangePosition, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) FetchPositions(_ context.Context) ([]base.ExchangePosition, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) FetchBalance(_ context.Context) ([]base.Balance, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) Positions(_ context.Context) (<-chan []base.ExchangePosition, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) Balances(_ context.Context) (<-chan []base.Balance, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) FundingHistory(_ context.Context) (<-chan []base.FundingHistoryEntry, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) SetMarginMode(_ context.Context, _, _ string, _ int) error {
	return nil
}
func (m *mockZeroFillExchange) TransferIsolatedMargin(_ context.Context, _ string, _ domain.PositionSide, _ float64) error {
	return nil
}
func (m *mockZeroFillExchange) FetchTrades(_ context.Context, _ base.TradeQuery) ([]base.Trade, error) {
	return nil, nil
}
func (m *mockZeroFillExchange) FetchLedger(_ context.Context, _ base.LedgerQuery) (base.LedgerPage, error) {
	return base.LedgerPage{}, nil
}
func (m *mockZeroFillExchange) HasCredentials() bool { return true }

var _ base.PrivateExchange = (*mockZeroFillExchange)(nil)

// ---------------------------------------------------------------------------
// Tests: synchronous reactions prevent recursive cascading
// ---------------------------------------------------------------------------

// TestSynchronousReaction_NoCascadeOnRebalance reproduces the exact user scenario:
// 10/10 → user manually closes 1 on Bybit → reactor rebalances OKX (synchronously,
// DB updated to 9/9) → OKX event arrives with contracts=9 → detectAction sees
// filledQty=9 vs contracts=9 → no cascade.
func TestSynchronousReaction_NoCascadeOnRebalance(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-cascade",
		Symbol:            "BTC/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
		LongFilledQty:     dec("10"),
		ShortFilledQty:    dec("10"),
		LongEntryPrice:    dec("50000"),
		ShortEntryPrice:   dec("50100"),
	}
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	bybitMock := &mockTradingExchange{id: "bybit"}
	tr := newTestTrader(ps, bybitMock, okxMock)

	// Step 1: Bybit event — user manually closed 1 contract (10 → 9).
	// This triggers a synchronous rebalance that places an order on OKX and
	// updates the DB before handlePositionEvent returns.
	bybitEvent := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideLong,
		Contracts:  dec("9"),
		MarkPrice:  dec("51000"),
	}
	if err := tr.handlePositionEvent(context.Background(), bybitEvent); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify the rebalance order was placed on OKX.
	okxMock.mu.Lock()
	if len(okxMock.createdOrders) != 1 {
		t.Fatalf("expected 1 rebalance order on OKX, got %d", len(okxMock.createdOrders))
	}
	okxMock.mu.Unlock()

	// Verify the DB was updated to 9/9 BEFORE we process the next event.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if !updated.LongFilledQty.Equal(dec("9")) {
		t.Errorf("expected LongFilledQty=9 after rebalance, got %s", updated.LongFilledQty)
	}
	if !updated.ShortFilledQty.Equal(dec("9")) {
		t.Errorf("expected ShortFilledQty=9 after rebalance, got %s", updated.ShortFilledQty)
	}

	// Step 2: OKX event arrives — the rebalance order reduced short from 10 → 9.
	// Because rebalance was synchronous, the DB already has ShortFilledQty=9.
	// detectAction will see filledQty=9 vs contracts=9 → diff=0 → no action.
	okxEvent := &domain.ExchangePositionEvent{
		ExchangeID: "okx",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideShort,
		Contracts:  dec("9"),
		MarkPrice:  dec("50200"),
	}
	if err := tr.handlePositionEvent(context.Background(), okxEvent); err != nil {
		t.Fatalf("unexpected error on OKX event: %v", err)
	}

	// Verify: no cascade — no orders placed on Bybit.
	bybitMock.mu.Lock()
	bybitOrders := len(bybitMock.createdOrders)
	bybitMock.mu.Unlock()
	if bybitOrders != 0 {
		t.Errorf("expected 0 orders on Bybit (no cascade), got %d", bybitOrders)
	}

	// Verify: still only 1 order on OKX (the original rebalance).
	okxMock.mu.Lock()
	okxOrders := len(okxMock.createdOrders)
	okxMock.mu.Unlock()
	if okxOrders != 1 {
		t.Errorf("expected 1 total order on OKX, got %d", okxOrders)
	}

	// Verify: final state is 9/9.
	ps.mu.Lock()
	final := ps.positions[p.ID]
	ps.mu.Unlock()
	if !final.LongFilledQty.Equal(dec("9")) || !final.ShortFilledQty.Equal(dec("9")) {
		t.Errorf("expected final state 9/9, got %s/%s", final.LongFilledQty, final.ShortFilledQty)
	}
}

// TestSynchronousReaction_PriceUpdateAfterRebalance ensures that a price-only
// event (no contract change) from the counter-exchange after a rebalance is
// processed normally (state updates applied, no false rebalance triggered).
func TestSynchronousReaction_PriceUpdateAfterRebalance(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-price",
		Symbol:            "BTC/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
		LongFilledQty:     dec("10"),
		ShortFilledQty:    dec("10"),
		LongEntryPrice:    dec("50000"),
		ShortEntryPrice:   dec("50100"),
	}
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	bybitMock := &mockTradingExchange{id: "bybit"}
	tr := newTestTrader(ps, bybitMock, okxMock)

	// Step 1: Trigger rebalance (Bybit 10 → 9).
	bybitEvent := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideLong,
		Contracts:  dec("9"),
		MarkPrice:  dec("51000"),
	}
	if err := tr.handlePositionEvent(context.Background(), bybitEvent); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Step 2: OKX sends a price-only update (contracts still 9, just PnL changed).
	okxEvent := &domain.ExchangePositionEvent{
		ExchangeID:    "okx",
		Symbol:        "BTC/USDT:USDT",
		Side:          domain.PositionSideShort,
		Contracts:     dec("9"),
		MarkPrice:     dec("50300"),
		UnrealizedPnL: dec("-20"),
	}
	if err := tr.handlePositionEvent(context.Background(), okxEvent); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// No additional orders should be placed.
	bybitMock.mu.Lock()
	bybitOrders := len(bybitMock.createdOrders)
	bybitMock.mu.Unlock()
	if bybitOrders != 0 {
		t.Errorf("expected 0 orders on Bybit, got %d", bybitOrders)
	}

	// The price update should have been applied to the DB.
	ps.mu.Lock()
	final := ps.positions[p.ID]
	ps.mu.Unlock()
	if !final.ShortMarkPrice.Equal(dec("50300")) {
		t.Errorf("expected ShortMarkPrice=50300, got %s", final.ShortMarkPrice)
	}
	if !final.ShortUnrealizedPnL.Equal(dec("-20")) {
		t.Errorf("expected ShortUnrealizedPnL=-20, got %s", final.ShortUnrealizedPnL)
	}
}

// TestSynchronousReaction_NoCascadeOnAutoClose verifies that when one leg is
// fully closed and the reactor auto-closes the other, the resulting counter-
// exchange event does not trigger another auto-close.
func TestSynchronousReaction_NoCascadeOnAutoClose(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-autoclose",
		Symbol:            "BTC/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
		LongFilledQty:     dec("5"),
		ShortFilledQty:    dec("5"),
		LongEntryPrice:    dec("50000"),
		ShortEntryPrice:   dec("50100"),
	}
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	bybitMock := &mockTradingExchange{id: "bybit"}
	tr := newTestTrader(ps, bybitMock, okxMock)

	// Bybit long fully closed (contracts = 0). Reactor auto-closes OKX short
	// synchronously and marks position as closed.
	bybitEvent := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideLong,
		Contracts:  decimal.Zero,
	}
	if err := tr.handlePositionEvent(context.Background(), bybitEvent); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Position should be closed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if updated.Status != domain.PositionStatusClosed {
		t.Errorf("expected position closed, got %s", updated.Status)
	}

	// OKX event arrives showing contracts=0 (from the auto-close order).
	// Position is already closed, so ListPositions won't return it.
	okxEvent := &domain.ExchangePositionEvent{
		ExchangeID: "okx",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideShort,
		Contracts:  decimal.Zero,
	}
	if err := tr.handlePositionEvent(context.Background(), okxEvent); err != nil {
		t.Fatalf("unexpected error on OKX event: %v", err)
	}

	// No additional orders should have been placed on Bybit.
	bybitMock.mu.Lock()
	bybitOrders := len(bybitMock.createdOrders)
	bybitMock.mu.Unlock()
	if bybitOrders != 0 {
		t.Errorf("expected 0 orders on Bybit (no cascade), got %d", bybitOrders)
	}

	// Exactly 1 auto-close order on OKX.
	okxMock.mu.Lock()
	okxOrders := len(okxMock.createdOrders)
	okxMock.mu.Unlock()
	if okxOrders != 1 {
		t.Errorf("expected 1 auto-close order on OKX, got %d", okxOrders)
	}
}

// ---------------------------------------------------------------------------
// Tests: zero-fill exchange does not cause cascading
// ---------------------------------------------------------------------------

// TestZeroFillExchange_NoCascadeOnRebalance proves the delta-based fix prevents
// cascading when CreateMarketOrder returns FilledQty=0 (exchange acknowledged
// but not yet confirmed).
//
// Without the fix (using order.FilledQty):
//
//	Bybit event 10→9: rebalance OKX, DB updates ShortFilledQty = 10 - 0 = 10 (WRONG!)
//	OKX event contracts=9: detectAction sees filledQty=10 vs 9 → rebalance again → cascade
//
// With the fix (using delta):
//
//	Bybit event 10→9: rebalance OKX, DB updates ShortFilledQty = 10 - 1 = 9 (correct)
//	OKX event contracts=9: detectAction sees filledQty=9 vs 9 → no action → no cascade
func TestZeroFillExchange_NoCascadeOnRebalance(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-zerofill",
		Symbol:            "BTC/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
		LongFilledQty:     dec("10"),
		ShortFilledQty:    dec("10"),
		LongEntryPrice:    dec("50000"),
		ShortEntryPrice:   dec("50100"),
	}
	ps.positions[p.ID] = p

	// OKX returns FilledQty=0 on CreateMarketOrder (simulates the production bug).
	okxMock := &mockZeroFillExchange{id: "okx"}
	bybitMock := &mockTradingExchange{id: "bybit"}
	tr := newTestTrader(ps, bybitMock, okxMock)

	// Step 1: Bybit event — user manually closed 1 contract (10 → 9).
	bybitEvent := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideLong,
		Contracts:  dec("9"),
		MarkPrice:  dec("51000"),
	}
	if err := tr.handlePositionEvent(context.Background(), bybitEvent); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify: rebalance order was placed on OKX.
	okxMock.mu.Lock()
	if len(okxMock.createdOrders) != 1 {
		t.Fatalf("expected 1 rebalance order on OKX, got %d", len(okxMock.createdOrders))
	}
	okxMock.mu.Unlock()

	// CRITICAL: even though OKX returned FilledQty=0, the DB should show 9/9
	// because we use delta (=1) instead of order.FilledQty (=0).
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if !updated.LongFilledQty.Equal(dec("9")) {
		t.Errorf("expected LongFilledQty=9, got %s", updated.LongFilledQty)
	}
	if !updated.ShortFilledQty.Equal(dec("9")) {
		t.Errorf("expected ShortFilledQty=9 (delta-based), got %s — this means order.FilledQty was used instead of delta!", updated.ShortFilledQty)
	}

	// Step 2: OKX event arrives with contracts=9 (the actual fill from the rebalance).
	okxEvent := &domain.ExchangePositionEvent{
		ExchangeID: "okx",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideShort,
		Contracts:  dec("9"),
		MarkPrice:  dec("50200"),
	}
	if err := tr.handlePositionEvent(context.Background(), okxEvent); err != nil {
		t.Fatalf("unexpected error on OKX event: %v", err)
	}

	// Verify: NO cascade — no orders placed on Bybit.
	bybitMock.mu.Lock()
	bybitOrders := len(bybitMock.createdOrders)
	bybitMock.mu.Unlock()
	if bybitOrders != 0 {
		t.Errorf("expected 0 orders on Bybit (no cascade), got %d", bybitOrders)
	}

	// Verify: still only 1 order on OKX.
	okxMock.mu.Lock()
	okxOrders := len(okxMock.createdOrders)
	okxMock.mu.Unlock()
	if okxOrders != 1 {
		t.Errorf("expected 1 total order on OKX, got %d", okxOrders)
	}

	// Verify: final state is 9/9.
	ps.mu.Lock()
	final := ps.positions[p.ID]
	ps.mu.Unlock()
	if !final.LongFilledQty.Equal(dec("9")) || !final.ShortFilledQty.Equal(dec("9")) {
		t.Errorf("expected final state 9/9, got %s/%s", final.LongFilledQty, final.ShortFilledQty)
	}
}

// TestZeroFillExchange_MultiStepNoCascade verifies that even with 3 sequential
// manual partial closes (each triggering a rebalance with zero-fill response),
// the system stabilizes at the correct state without cascading.
func TestZeroFillExchange_MultiStepNoCascade(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-multi-zerofill",
		Symbol:            "BTC/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
		LongFilledQty:     dec("10"),
		ShortFilledQty:    dec("10"),
		LongEntryPrice:    dec("50000"),
		ShortEntryPrice:   dec("50100"),
	}
	ps.positions[p.ID] = p

	okxMock := &mockZeroFillExchange{id: "okx"}
	bybitMock := &mockTradingExchange{id: "bybit"} // Bybit has normal fills
	tr := newTestTrader(ps, bybitMock, okxMock)

	// Simulate 3 sequential manual closes on Bybit with OKX zero-fill responses.
	steps := []struct {
		bybitContracts string // what Bybit reports after user close
		okxContracts   string // what OKX reports after rebalance
	}{
		{"9", "9"}, // 10→9
		{"7", "7"}, // 9→7
		{"4", "4"}, // 7→4
	}

	for i, step := range steps {
		// Bybit event: user closed some contracts.
		bybitEvent := &domain.ExchangePositionEvent{
			ExchangeID: "bybit",
			Symbol:     "BTC/USDT:USDT",
			Side:       domain.PositionSideLong,
			Contracts:  dec(step.bybitContracts),
			MarkPrice:  dec("51000"),
		}
		if err := tr.handlePositionEvent(context.Background(), bybitEvent); err != nil {
			t.Fatalf("step %d bybit event: unexpected error: %v", i+1, err)
		}

		// OKX event: reports new contract count after rebalance.
		okxEvent := &domain.ExchangePositionEvent{
			ExchangeID: "okx",
			Symbol:     "BTC/USDT:USDT",
			Side:       domain.PositionSideShort,
			Contracts:  dec("9"),
			MarkPrice:  dec("50200"),
		}
		if err := tr.handlePositionEvent(context.Background(), okxEvent); err != nil {
			t.Fatalf("step %d okx event: unexpected error: %v", i+1, err)
		}
	}

	// Verify: exactly 3 rebalance orders on OKX (one per step, no cascades).
	okxMock.mu.Lock()
	okxOrders := len(okxMock.createdOrders)
	okxMock.mu.Unlock()
	if okxOrders != 3 {
		t.Errorf("expected 3 rebalance orders on OKX (one per step), got %d", okxOrders)
	}

	// Verify: NO orders on Bybit (no cascades from OKX events).
	bybitMock.mu.Lock()
	bybitOrders := len(bybitMock.createdOrders)
	bybitMock.mu.Unlock()
	if bybitOrders != 0 {
		t.Errorf("expected 0 orders on Bybit (no cascade), got %d", bybitOrders)
	}

	// Verify: final state is 4/4.
	ps.mu.Lock()
	final := ps.positions[p.ID]
	ps.mu.Unlock()
	if !final.LongFilledQty.Equal(dec("4")) || !final.ShortFilledQty.Equal(dec("4")) {
		t.Errorf("expected final state 4/4, got %s/%s", final.LongFilledQty, final.ShortFilledQty)
	}
}

// ---------------------------------------------------------------------------
// Tests: isPositionAlreadyClosed
// ---------------------------------------------------------------------------

func TestIsPositionAlreadyClosed(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "non-domain error",
			err:  errors.New("connection refused"),
			want: false,
		},
		{
			name: "domain ErrPositionAlreadyClosed — direct",
			err:  base.ErrPositionAlreadyClosed,
			want: true,
		},
		{
			name: "domain ErrPositionAlreadyClosed — wrapped by bybit adapter",
			err:  fmt.Errorf("bybit create market order sell BTC/USDT:USDT: %w: current position is zero", base.ErrPositionAlreadyClosed),
			want: true,
		},
		{
			name: "domain ErrPositionAlreadyClosed — wrapped by okx adapter",
			err:  fmt.Errorf("okx create market order buy BTC/USDT:USDT: %w: sCode 51169", base.ErrPositionAlreadyClosed),
			want: true,
		},
		{
			name: "domain ErrPositionAlreadyClosed — deeply wrapped",
			err:  fmt.Errorf("create market order: %w", fmt.Errorf("bybit: %w", base.ErrPositionAlreadyClosed)),
			want: true,
		},
		{
			name: "generic exchange error — not position closed",
			err:  fmt.Errorf("bybit create market order: insufficient balance"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isPositionAlreadyClosed(tt.err)
			if got != tt.want {
				t.Errorf("isPositionAlreadyClosed() = %v, want %v", got, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Tests: matchLeg with empty side
// ---------------------------------------------------------------------------

func TestMatchLeg_EmptySideLongExchange(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		ExchangeID: "bybit", // long exchange
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideNone, // empty — position closed on exchange
	}

	leg := tr.matchLeg(p, event)
	if leg != "long" {
		t.Errorf("expected long (inferred from exchange ID), got %q", leg)
	}
}

func TestMatchLeg_EmptySideShortExchange(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		ExchangeID: "okx", // short exchange
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideNone,
	}

	leg := tr.matchLeg(p, event)
	if leg != "short" {
		t.Errorf("expected short (inferred from exchange ID), got %q", leg)
	}
}

func TestMatchLeg_EmptySideUnknownExchange(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	event := &domain.ExchangePositionEvent{
		ExchangeID: "binance", // not in the position
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideNone,
	}

	leg := tr.matchLeg(p, event)
	if leg != "" {
		t.Errorf("expected empty for unknown exchange, got %q", leg)
	}
}

// TestHandlePositionEvent_EmptySideAutoClose verifies that a Bybit event with
// side="" and contracts=0 (the format Bybit uses when a position is fully closed)
// is correctly matched to the long leg and triggers auto-close of the other leg.
func TestHandlePositionEvent_EmptySideAutoClose(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	ps.positions[p.ID] = p

	okxMock := &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, okxMock)

	// Bybit sends event with empty side and zero contracts — position fully closed.
	event := &domain.ExchangePositionEvent{
		ExchangeID: "bybit",
		Symbol:     "BTC/USDT:USDT",
		Side:       domain.PositionSideNone,
		Contracts:  decimal.Zero,
		MarkPrice:  dec("50000"),
	}

	if err := tr.handlePositionEvent(context.Background(), event); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify auto-close order was placed on OKX (the short leg).
	okxMock.mu.Lock()
	defer okxMock.mu.Unlock()
	if len(okxMock.createdOrders) != 1 {
		t.Fatalf("expected 1 auto-close order on OKX, got %d", len(okxMock.createdOrders))
	}
	order := okxMock.createdOrders[0]
	if order.side != "buy" {
		t.Errorf("expected buy order to close short, got %s", order.side)
	}

	// Verify position was closed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if updated.Status != domain.PositionStatusClosed {
		t.Errorf("expected status closed, got %s", updated.Status)
	}
}

// ---------------------------------------------------------------------------
// Mock TradingExchange — already-closed variant
// ---------------------------------------------------------------------------

// mockAlreadyClosedExchange simulates an exchange where CreateMarketOrder
// returns a reduce-only rejection because the position is already at zero.
// The error wraps base.ErrPositionAlreadyClosed, matching the contract
// that real adapters (bybit, okx) provide.
type mockAlreadyClosedExchange struct {
	id  string
	err error
	mu  sync.Mutex
}

func (m *mockAlreadyClosedExchange) ID() string { return m.id }
func (m *mockAlreadyClosedExchange) Run(_ context.Context) error {
	return nil
}
func (m *mockAlreadyClosedExchange) Markets(_ context.Context) ([]domain.Market, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) Tickers(_ context.Context, _ []string) (<-chan domain.Ticker, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) FundingRates(_ context.Context) (<-chan domain.FundingRate, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) CreateMarketOrder(_ context.Context, _ string, _ domain.OrderSide, _ float64, _ string) (*domain.ExchangeOrder, error) {
	return nil, m.err
}
func (m *mockAlreadyClosedExchange) CloseMarketOrder(_ context.Context, _ string, _ domain.OrderSide, _ float64, _ string) (*domain.ExchangeOrder, error) {
	return nil, m.err
}
func (m *mockAlreadyClosedExchange) FetchOrderByClientID(_ context.Context, _, _ string) (*domain.ExchangeOrder, error) {
	return nil, base.ErrOrderNotFound
}
func (m *mockAlreadyClosedExchange) FetchOrder(_ context.Context, _, _ string) (*domain.ExchangeOrder, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) FetchPosition(_ context.Context, _ string) (*base.ExchangePosition, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) FetchPositions(_ context.Context) ([]base.ExchangePosition, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) FetchBalance(_ context.Context) ([]base.Balance, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) Positions(_ context.Context) (<-chan []base.ExchangePosition, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) Balances(_ context.Context) (<-chan []base.Balance, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) FundingHistory(_ context.Context) (<-chan []base.FundingHistoryEntry, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) SetMarginMode(_ context.Context, _, _ string, _ int) error {
	return nil
}
func (m *mockAlreadyClosedExchange) TransferIsolatedMargin(_ context.Context, _ string, _ domain.PositionSide, _ float64) error {
	return nil
}
func (m *mockAlreadyClosedExchange) FetchTrades(_ context.Context, _ base.TradeQuery) ([]base.Trade, error) {
	return nil, nil
}
func (m *mockAlreadyClosedExchange) FetchLedger(_ context.Context, _ base.LedgerQuery) (base.LedgerPage, error) {
	return base.LedgerPage{}, nil
}
func (m *mockAlreadyClosedExchange) HasCredentials() bool { return true }

var _ base.PrivateExchange = (*mockAlreadyClosedExchange)(nil)

// ---------------------------------------------------------------------------
// Tests: executeClose with already-closed legs
// ---------------------------------------------------------------------------

func TestExecuteClose_BothLegsAlreadyClosed(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	p.Status = domain.PositionStatusClosing
	ps.positions[p.ID] = p

	// Both exchanges reject reduce-only orders because positions are gone.
	bybitMock := &mockAlreadyClosedExchange{
		id:  "bybit",
		err: fmt.Errorf("bybit create market order sell BTC/USDT:USDT: %w: current position is zero", base.ErrPositionAlreadyClosed),
	}
	okxMock := &mockAlreadyClosedExchange{
		id:  "okx",
		err: fmt.Errorf("okx create market order buy BTC/USDT:USDT: %w: sCode 51169", base.ErrPositionAlreadyClosed),
	}
	tr := newTestTrader(ps, bybitMock, okxMock)

	err := tr.executeClose(context.Background(), p.UserID, p.ID)
	if err != nil {
		t.Fatalf("expected no error (both legs already closed), got: %v", err)
	}

	// Position should be closed, not failed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if updated.Status != domain.PositionStatusClosed {
		t.Errorf("expected status closed, got %s", updated.Status)
	}
	if updated.CloseReason != domain.CloseReasonNormal {
		t.Errorf("expected close reason normal, got %s", updated.CloseReason)
	}
	if updated.ClosedAt == nil {
		t.Error("expected ClosedAt to be set")
	}
}

func TestExecuteClose_OneLegAlreadyClosed(t *testing.T) {
	ps := newMockPositionStore()
	p := newOpenPosition()
	p.Status = domain.PositionStatusClosing
	ps.positions[p.ID] = p

	// OKX rejects (already closed), Bybit succeeds.
	bybitMock := &mockTradingExchange{id: "bybit"}
	okxMock := &mockAlreadyClosedExchange{
		id:  "okx",
		err: fmt.Errorf("okx create market order buy BTC/USDT:USDT: %w: sCode 51169", base.ErrPositionAlreadyClosed),
	}
	tr := newTestTrader(ps, bybitMock, okxMock)

	err := tr.executeClose(context.Background(), p.UserID, p.ID)
	if err != nil {
		t.Fatalf("expected no error (OKX already closed, Bybit succeeded), got: %v", err)
	}

	// Position should be closed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()
	if updated.Status != domain.PositionStatusClosed {
		t.Errorf("expected status closed, got %s", updated.Status)
	}

	// Bybit should have placed one close order.
	bybitMock.mu.Lock()
	defer bybitMock.mu.Unlock()
	if len(bybitMock.createdOrders) != 1 {
		t.Errorf("expected 1 close order on Bybit, got %d", len(bybitMock.createdOrders))
	}
}

// ---------------------------------------------------------------------------
// Mock TradingExchange — fails on CreateMarketOrder
// ---------------------------------------------------------------------------

// mockFailingCreateExchange simulates an exchange where CreateMarketOrder fails
// immediately (e.g. InvalidOrder, amount below minimum precision). All other
// methods behave like a normal mock exchange.
type mockFailingCreateExchange struct {
	mockTradingExchange
	createErr error
}

func (m *mockFailingCreateExchange) CreateMarketOrder(_ context.Context, _ string, _ domain.OrderSide, _ float64, _ string) (*domain.ExchangeOrder, error) {
	return nil, m.createErr
}

var _ base.PrivateExchange = (*mockFailingCreateExchange)(nil)

// ---------------------------------------------------------------------------
// Tests: executeOpen rollback scenarios
// ---------------------------------------------------------------------------

// TestExecuteOpen_LongFailsShortSucceeds_RollsBackShort verifies that when the
// long leg fails immediately (e.g. InvalidOrder) but the short leg succeeds,
// the short leg is rolled back. This is the exact scenario from the production
// logs: bybit rejects with "amount must be greater than minimum amount precision
// of 10" while OKX's sell order fills.
func TestExecuteOpen_LongFailsShortSucceeds_RollsBackShort(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-open-rollback",
		Symbol:            "SOPH/USDT:USDT",
		Status:            domain.PositionStatusPending,
		SizeType:          domain.SizeTypeQuantity,
		RequestedSize:     dec("5"),
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
	}
	ps.positions[p.ID] = p

	bybitMock := &mockFailingCreateExchange{
		mockTradingExchange: mockTradingExchange{id: "bybit"},
		createErr:           fmt.Errorf("bybit create market order buy SOPH/USDT:USDT: InvalidOrder: amount must be greater than minimum amount precision of 10"),
	}
	okxMock := &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, bybitMock, okxMock)

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)
	if err == nil {
		t.Fatal("expected error from executeOpen, got nil")
	}

	// Position should be failed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()

	if updated.Status != domain.PositionStatusFailed {
		t.Errorf("expected status failed, got %s", updated.Status)
	}

	// OKX should have 2 orders: the initial sell (open) + the rollback buy (close).
	okxMock.mu.Lock()
	defer okxMock.mu.Unlock()
	if len(okxMock.createdOrders) != 2 {
		t.Fatalf("expected 2 orders on OKX (open + rollback), got %d", len(okxMock.createdOrders))
	}
	if okxMock.createdOrders[0].side != domain.OrderSideSell {
		t.Errorf("expected first OKX order to be sell (open short), got %s", okxMock.createdOrders[0].side)
	}
	if okxMock.createdOrders[1].side != domain.OrderSideBuy {
		t.Errorf("expected second OKX order to be buy (rollback short), got %s", okxMock.createdOrders[1].side)
	}
}

// TestExecuteOpen_ShortFailsLongSucceeds_RollsBackLong verifies the mirror case:
// the short leg fails but the long leg succeeds, so the long is rolled back.
func TestExecuteOpen_ShortFailsLongSucceeds_RollsBackLong(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-open-rollback-2",
		Symbol:            "SOPH/USDT:USDT",
		Status:            domain.PositionStatusPending,
		SizeType:          domain.SizeTypeQuantity,
		RequestedSize:     dec("5"),
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
	}
	ps.positions[p.ID] = p

	bybitMock := &mockTradingExchange{id: "bybit"}
	okxMock := &mockFailingCreateExchange{
		mockTradingExchange: mockTradingExchange{id: "okx"},
		createErr:           fmt.Errorf("okx create market order sell: InvalidOrder: insufficient margin"),
	}
	tr := newTestTrader(ps, bybitMock, okxMock)

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)
	if err == nil {
		t.Fatal("expected error from executeOpen, got nil")
	}

	// Position should be failed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()

	if updated.Status != domain.PositionStatusFailed {
		t.Errorf("expected status failed, got %s", updated.Status)
	}

	// Bybit should have 2 orders: the initial buy (open) + the rollback sell (close).
	bybitMock.mu.Lock()
	defer bybitMock.mu.Unlock()
	if len(bybitMock.createdOrders) != 2 {
		t.Fatalf("expected 2 orders on Bybit (open + rollback), got %d", len(bybitMock.createdOrders))
	}
	if bybitMock.createdOrders[0].side != domain.OrderSideBuy {
		t.Errorf("expected first Bybit order to be buy (open long), got %s", bybitMock.createdOrders[0].side)
	}
	if bybitMock.createdOrders[1].side != domain.OrderSideSell {
		t.Errorf("expected second Bybit order to be sell (rollback long), got %s", bybitMock.createdOrders[1].side)
	}
}

// TestExecuteOpen_BothFail_NoRollback verifies that when both legs fail,
// no rollback orders are placed (nothing to roll back).
func TestExecuteOpen_BothFail_NoRollback(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-open-both-fail",
		Symbol:            "SOPH/USDT:USDT",
		Status:            domain.PositionStatusPending,
		SizeType:          domain.SizeTypeQuantity,
		RequestedSize:     dec("5"),
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
	}
	ps.positions[p.ID] = p

	bybitMock := &mockFailingCreateExchange{
		mockTradingExchange: mockTradingExchange{id: "bybit"},
		createErr:           fmt.Errorf("bybit: InvalidOrder"),
	}
	okxMock := &mockFailingCreateExchange{
		mockTradingExchange: mockTradingExchange{id: "okx"},
		createErr:           fmt.Errorf("okx: InvalidOrder"),
	}
	tr := newTestTrader(ps, bybitMock, okxMock)

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)
	if err == nil {
		t.Fatal("expected error from executeOpen, got nil")
	}

	// Position should be failed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()

	if updated.Status != domain.PositionStatusFailed {
		t.Errorf("expected status failed, got %s", updated.Status)
	}

	// Neither exchange should have any close/rollback orders.
	// bybitMock inherits from mockTradingExchange so CreateMarketOrder is overridden,
	// but CloseMarketOrder still works. Check no CloseMarketOrder was called.
	bybitMock.mu.Lock()
	defer bybitMock.mu.Unlock()
	if len(bybitMock.createdOrders) != 0 {
		t.Errorf("expected 0 orders on Bybit, got %d", len(bybitMock.createdOrders))
	}

	okxMock.mu.Lock()
	defer okxMock.mu.Unlock()
	if len(okxMock.createdOrders) != 0 {
		t.Errorf("expected 0 orders on OKX, got %d", len(okxMock.createdOrders))
	}
}

// TestExecuteOpen_OrphanedLegDetectedViaFetchPosition verifies that when
// a leg's CreateMarketOrder returns an error but the exchange actually has an
// open position (order was submitted but polling failed), the rollback fallback
// detects it via FetchPosition and closes it.
func TestExecuteOpen_OrphanedLegDetectedViaFetchPosition(t *testing.T) {
	ps := newMockPositionStore()
	p := &domain.Position{
		UserID:            "test-user-id",
		ID:                "pos-open-orphan",
		Symbol:            "SOPH/USDT:USDT",
		Status:            domain.PositionStatusPending,
		SizeType:          domain.SizeTypeQuantity,
		RequestedSize:     dec("5"),
		LongExchangeID:    "bybit",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "okx",
		ShortCredentialID: "cred-short",
	}
	ps.positions[p.ID] = p

	// Bybit fails on create — order never submitted.
	bybitMock := &mockFailingCreateExchange{
		mockTradingExchange: mockTradingExchange{id: "bybit"},
		createErr:           fmt.Errorf("bybit: InvalidOrder"),
	}
	// OKX also "fails" (e.g. timeout after order was submitted to exchange).
	// But FetchPosition reveals an open short position.
	okxMock := &mockFailingCreateExchange{
		mockTradingExchange: mockTradingExchange{
			id: "okx",
			fetchedPosition: &base.ExchangePosition{
				Symbol:    "SOPH/USDT:USDT",
				Side:      domain.PositionSideShort,
				Contracts: dec("5"),
			},
		},
		createErr: fmt.Errorf("okx: timeout waiting for order response"),
	}
	tr := newTestTrader(ps, bybitMock, okxMock)

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)
	if err == nil {
		t.Fatal("expected error from executeOpen, got nil")
	}

	// Position should be failed.
	ps.mu.Lock()
	updated := ps.positions[p.ID]
	ps.mu.Unlock()

	if updated.Status != domain.PositionStatusFailed {
		t.Errorf("expected status failed, got %s", updated.Status)
	}

	// OKX should have 1 CloseMarketOrder (rollback of orphaned short).
	// CreateMarketOrder failed so createdOrders only has the close call.
	okxMock.mu.Lock()
	defer okxMock.mu.Unlock()
	if len(okxMock.createdOrders) != 1 {
		t.Fatalf("expected 1 rollback order on OKX, got %d", len(okxMock.createdOrders))
	}
	if okxMock.createdOrders[0].side != domain.OrderSideBuy {
		t.Errorf("expected OKX rollback to be buy (close short), got %s", okxMock.createdOrders[0].side)
	}
}
