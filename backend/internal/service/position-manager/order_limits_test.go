package positionmanager

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// These tests are for issue #48: position-manager checks every order against
// both venues' limits just before it is sent, and sends nothing that either
// would not take. An order is never rounded, except that a size in money is
// floored to a whole number of steps on both venues.

const limitsSymbol = "BTC/USDT:USDT"

// Bybit steps by 0.001 BTC and wants 5 USDT an order; OKX counts contracts of
// 0.01 BTC and steps by a hundredth of one, which is 0.0001 BTC.
func bybitMarket() domain.Market {
	return domain.Market{
		ExchangeID: "bybit", Symbol: limitsSymbol,
		ContractSize: dec("1"), MinAmount: dec("0.001"), AmountStep: dec("0.001"), MinCost: dec("5"),
	}
}

func okxMarket() domain.Market {
	return domain.Market{
		ExchangeID: "okx", Symbol: limitsSymbol,
		ContractSize: dec("0.01"), MinAmount: dec("0.01"), AmountStep: dec("0.01"),
	}
}

// limitsTrader is a trader whose market store holds exactly these markets, each
// quoted at price, and no fallback.
func limitsTrader(ps *mockPositionStore, price string, long, short base.PrivateExchange, markets ...domain.Market) (*Trader, *mockMarketStore) {
	tr := newTestTrader(ps, long, short)
	ms := newMockMarketStore()
	for _, m := range markets {
		ms.setMarket(m)
		ms.setPrice(m.ExchangeID, m.Symbol, dec(price))
	}
	tr.marketStore = ms
	return tr, ms
}

func pendingPosition(id string, sizeType domain.SizeType, size, portion string, steps int) *domain.Position {
	p := &domain.Position{
		ID:              id,
		UserID:          "test-user-id",
		Symbol:          limitsSymbol,
		Status:          domain.PositionStatusPending,
		SizeType:        sizeType,
		RequestedSize:   dec(size),
		Leverage:        3,
		LongExchangeID:  "bybit",
		ShortExchangeID: "okx",
	}
	if portion != "" {
		p.PortionSize = dec(portion)
		p.StepsTotal = steps
	}
	return p
}

func (m *mockTradingExchange) orderAmounts() []float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]float64, len(m.createdOrders))
	for i, o := range m.createdOrders {
		out[i] = o.amount
	}
	return out
}

func wantAmounts(t *testing.T, venue string, got []float64, want ...float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s orders = %v, want %v", venue, got, want)
		return
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s orders = %v, want %v", venue, got, want)
			return
		}
	}
}

// wantNoOrders checks that nothing reached either venue and no order record was
// written.
func wantNoOrders(t *testing.T, ps *mockPositionStore, long, short *mockTradingExchange) {
	t.Helper()
	wantAmounts(t, "bybit", long.orderAmounts())
	wantAmounts(t, "okx", short.orderAmounts())
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.orders) != 0 {
		t.Errorf("%d order records written, want none", len(ps.orders))
	}
}

func wantFailed(t *testing.T, ps *mockPositionStore, p *domain.Position, err error, mentions ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	ps.mu.Lock()
	got := ps.positions[p.ID]
	ps.mu.Unlock()
	if got.Status != domain.PositionStatusFailed {
		t.Errorf("status = %s, want failed", got.Status)
	}
	for _, want := range append([]string{"no order was sent"}, mentions...) {
		if !strings.Contains(got.ErrorMessage, want) {
			t.Errorf("error message %q does not mention %q", got.ErrorMessage, want)
		}
	}
}

// The evidence of issue #48: 0.0105 BTC is 0.01 on a venue that steps by 0.001
// and 1.05 contracts on one that steps by a hundredth of a contract, so the two
// legs would differ by 0.0005 BTC. Nothing is sent.
func TestExecuteOpen_RefusesASizeOffTheStepBeforeAnyOrder(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("off-step", domain.SizeTypeQuantity, "0.0105", "", 0)
	ps.positions[p.ID] = p
	bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
	tr, _ := limitsTrader(ps, "61000", bybit, okx, bybitMarket(), okxMarket())

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)

	wantFailed(t, ps, p, err, "bybit", "amount steps", "0.001")
	wantNoOrders(t, ps, bybit, okx)
}

func TestExecuteOpen_SendsAWholeNumberOfStepsAsItIs(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("on-step", domain.SizeTypeQuantity, "0.011", "", 0)
	ps.positions[p.ID] = p
	bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
	tr, _ := limitsTrader(ps, "61000", bybit, okx, bybitMarket(), okxMarket())

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 0.011 BTC is 0.011 contracts on Bybit and 1.1 of OKX's 0.01 BTC contracts.
	wantAmounts(t, "bybit", bybit.orderAmounts(), 0.011)
	wantAmounts(t, "okx", okx.orderAmounts(), 1.1)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if got := ps.positions[p.ID]; got.Status != domain.PositionStatusOpen || !got.RequestedBaseQty.Equal(dec("0.011")) {
		t.Errorf("status %s, requested base qty %s; want open and 0.011", got.Status, got.RequestedBaseQty)
	}
}

func TestExecuteOpen_RefusesASizeBelowTheMinimums(t *testing.T) {
	tests := []struct {
		name, price, size string
		mentions          []string
	}{
		{"minimum amount", "61000", "0.0005", []string{"bybit", "minimum amount"}},
		{"minimum cost", "1000", "0.001", []string{"bybit", "minimum cost of 5"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ps := newMockPositionStore()
			p := pendingPosition("below-min", domain.SizeTypeQuantity, tt.size, "", 0)
			ps.positions[p.ID] = p
			bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
			tr, _ := limitsTrader(ps, tt.price, bybit, okx, bybitMarket(), okxMarket())

			err := tr.executeOpen(context.Background(), p.UserID, p.ID)

			wantFailed(t, ps, p, err, tt.mentions...)
			wantNoOrders(t, ps, bybit, okx)
		})
	}
}

// A size in money has no quantity until it is converted at a price. It is
// floored to a whole number of steps on both venues, so the legs are opened for
// the same quantity and never for more than was asked for.
func TestExecuteOpen_PriceSizedIsFlooredToTheStepOnBothVenues(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("money", domain.SizeTypePrice, "1000", "", 0)
	ps.positions[p.ID] = p
	bybit := &mockTradingExchange{id: "bybit", fetchedPosition: &base.ExchangePosition{MarkPrice: dec("61000")}}
	okx := &mockTradingExchange{id: "okx"}
	tr, _ := limitsTrader(ps, "61000", bybit, okx, bybitMarket(), okxMarket())

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 1000 USDT is 0.016393 BTC: 0.016 on Bybit's step of 0.001, which is 1.6 of
	// OKX's contracts. Truncating each leg on its own would have given 0.016393
	// contracts on Bybit and 1.63 on OKX, different quantities.
	wantAmounts(t, "bybit", bybit.orderAmounts(), 0.016)
	wantAmounts(t, "okx", okx.orderAmounts(), 1.6)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if got := ps.positions[p.ID].RequestedBaseQty; !got.Equal(dec("0.016")) {
		t.Errorf("requested base qty = %s, want 0.016", got)
	}
}

func TestExecuteOpen_PriceSizedBelowOneStepIsRefused(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("money-small", domain.SizeTypePrice, "30", "", 0)
	ps.positions[p.ID] = p
	bybit := &mockTradingExchange{id: "bybit", fetchedPosition: &base.ExchangePosition{MarkPrice: dec("61000")}}
	okx := &mockTradingExchange{id: "okx"}
	tr, _ := limitsTrader(ps, "61000", bybit, okx, bybitMarket(), okxMarket())

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)

	// 30 USDT is 0.00049 BTC, which floors to nothing.
	wantFailed(t, ps, p, err, "bybit", "okx")
	wantNoOrders(t, ps, bybit, okx)
}

// Nothing is sent on a size that could not be checked.
func TestExecuteOpen_RefusesWhenTheLimitsCannotBeChecked(t *testing.T) {
	noStep := bybitMarket()
	noStep.AmountStep = decimal.Zero
	noPrice := bybitMarket() // has a minimum cost, and no ticker is set below

	tests := []struct {
		name     string
		setup    func(tr *Trader, ms *mockMarketStore)
		mentions string
	}{
		{"no market store", func(tr *Trader, _ *mockMarketStore) { tr.marketStore = nil }, "no market data store"},
		{"market not found", func(_ *Trader, ms *mockMarketStore) { delete(ms.markets, "okx:"+limitsSymbol) }, "okx/BTC/USDT:USDT not found"},
		{"no amount step", func(_ *Trader, ms *mockMarketStore) { ms.setMarket(noStep) }, "no amount step"},
		{"no price for a minimum cost", func(_ *Trader, ms *mockMarketStore) {
			ms.setMarket(noPrice)
			delete(ms.tickers, "bybit:"+limitsSymbol)
		}, "no price to check the minimum cost"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ps := newMockPositionStore()
			p := pendingPosition("unchecked", domain.SizeTypeQuantity, "0.011", "", 0)
			ps.positions[p.ID] = p
			bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
			tr, ms := limitsTrader(ps, "61000", bybit, okx, bybitMarket(), okxMarket())
			tt.setup(tr, ms)

			err := tr.executeOpen(context.Background(), p.UserID, p.ID)

			if err == nil || !strings.Contains(err.Error(), tt.mentions) {
				t.Fatalf("error = %v, want one mentioning %q", err, tt.mentions)
			}
			ps.mu.Lock()
			status := ps.positions[p.ID].Status
			ps.mu.Unlock()
			if status != domain.PositionStatusFailed {
				t.Errorf("status = %s, want failed", status)
			}
			wantNoOrders(t, ps, bybit, okx)
		})
	}
}

// ---------------------------------------------------------------------------
// Stepped opens
// ---------------------------------------------------------------------------

// A portion below a minimum is found before the first order, not after earlier
// portions have filled and there is a position to unwind.
func TestExecuteSteppedOpen_RefusesALastPortionBelowTheMinimumBeforeTheFirstOrder(t *testing.T) {
	fine := bybitMarket()
	fine.AmountStep = dec("0.0001")
	ps := newMockPositionStore()
	// Three portions of 0.01 and a last of 0.0005: on the step, below the minimum.
	p := pendingPosition("last-small", domain.SizeTypeQuantity, "0.0305", "0.01", 4)
	p.Status = domain.PositionStatusOpening
	ps.positions[p.ID] = p
	bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
	tr, _ := limitsTrader(ps, "61000", bybit, okx, fine, okxMarket())

	err := tr.executeSteppedOpen(operatorCtx(), p, nil)

	wantFailed(t, ps, p, err, "bybit", "0.0005")
	wantNoOrders(t, ps, bybit, okx)
}

func TestExecuteSteppedOpen_RefusesAPortionOffTheStepBeforeTheFirstOrder(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("portion-off", domain.SizeTypeQuantity, "0.03", "0.0105", 3)
	p.Status = domain.PositionStatusOpening
	ps.positions[p.ID] = p
	bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
	tr, _ := limitsTrader(ps, "61000", bybit, okx, bybitMarket(), okxMarket())

	err := tr.executeSteppedOpen(operatorCtx(), p, nil)

	wantFailed(t, ps, p, err, "bybit", "0.0105")
	wantNoOrders(t, ps, bybit, okx)
}

// An open sends what was asked for, and no more, whatever the step count says: a
// position stored with more steps than its size needs does not order a portion
// after everything has been sent.
func TestExecuteSteppedOpen_StopsOnceTheWholeSizeHasBeenSent(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("too-many-steps", domain.SizeTypeQuantity, "1", "0.5", 4)
	p.Status = domain.PositionStatusOpening
	ps.positions[p.ID] = p
	bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
	tr, _ := limitsTrader(ps, "61000", bybit, okx, bybitMarket(), okxMarket())

	if err := tr.executeSteppedOpen(operatorCtx(), p, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantAmounts(t, "bybit", bybit.orderAmounts(), 0.5, 0.5)
	wantAmounts(t, "okx", okx.orderAmounts(), 50, 50)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	got := ps.positions[p.ID]
	if got.StepsCompleted != 2 || !got.LongFilledBaseQty.Equal(dec("1")) {
		t.Errorf("steps completed %d, long filled %s; want 2 and 1", got.StepsCompleted, got.LongFilledBaseQty)
	}
	// It finished: nothing stopped it, and nothing was left to refuse.
	if got.StopReason != domain.StopReasonNone {
		t.Errorf("stop reason = %q, want none", got.StopReason)
	}
}

// In money, each portion is floored on its own, and both legs get the same
// quantity every time.
func TestExecuteSteppedOpen_PriceSizedPortionsAreFlooredOnBothVenues(t *testing.T) {
	ps := newMockPositionStore()
	p := pendingPosition("money-steps", domain.SizeTypePrice, "2000", "1000", 2)
	p.Status = domain.PositionStatusOpening
	ps.positions[p.ID] = p
	bybit := &mockTradingExchange{id: "bybit", fetchedPosition: &base.ExchangePosition{MarkPrice: dec("61000")}}
	okx := &mockTradingExchange{id: "okx"}
	tr, _ := limitsTrader(ps, "61000", bybit, okx, bybitMarket(), okxMarket())

	if err := tr.executeSteppedOpen(operatorCtx(), p, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 1000 USDT is 0.016393 BTC, floored to 0.016: 1.6 of OKX's contracts.
	wantAmounts(t, "bybit", bybit.orderAmounts(), 0.016, 0.016)
	wantAmounts(t, "okx", okx.orderAmounts(), 1.6, 1.6)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	got := ps.positions[p.ID]
	if !got.LongFilledBaseQty.Equal(got.ShortFilledBaseQty) {
		t.Errorf("long filled %s but short filled %s: the legs differ", got.LongFilledBaseQty, got.ShortFilledBaseQty)
	}
}

// hookedExchange runs afterCreate once an order has been placed on it, so that a
// test can move the market between two portions.
type hookedExchange struct {
	mockTradingExchange
	afterCreate func()
}

func (h *hookedExchange) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	order, err := h.mockTradingExchange.CreateMarketOrder(ctx, symbol, side, amount, clientOrderID)
	if h.afterCreate != nil {
		h.afterCreate()
	}
	return order, err
}

var _ base.PrivateExchange = (*hookedExchange)(nil)

// The portions are checked again, one by one, against the market as it is then:
// a price that falls takes a portion below the minimum cost. The open stops there
// with what has filled, and the portion that would not be taken is not sent.
func TestExecuteSteppedOpen_ChecksEachPortionAgainstThePriceOfTheMoment(t *testing.T) {
	costly := bybitMarket()
	costly.MinCost = dec("50")
	ps := newMockPositionStore()
	// Three portions of 0.001 BTC: 61 USDT at 61000, 40 at 40000.
	p := pendingPosition("price-falls", domain.SizeTypeQuantity, "0.003", "0.001", 3)
	p.Status = domain.PositionStatusOpening
	ps.positions[p.ID] = p

	var ms *mockMarketStore
	bybit := &hookedExchange{mockTradingExchange: mockTradingExchange{id: "bybit"}}
	bybit.afterCreate = func() { ms.setPrice("bybit", limitsSymbol, dec("40000")) }
	okx := &mockTradingExchange{id: "okx"}
	tr, store := limitsTrader(ps, "61000", bybit, okx, costly, okxMarket())
	ms = store

	if err := tr.executeSteppedOpen(operatorCtx(), p, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantAmounts(t, "bybit", bybit.orderAmounts(), 0.001)
	wantAmounts(t, "okx", okx.orderAmounts(), 0.1)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	got := ps.positions[p.ID]
	if got.StopReason != domain.StopReasonOrderLimits {
		t.Errorf("stop reason = %q, want %q", got.StopReason, domain.StopReasonOrderLimits)
	}
	if got.StepsCompleted != 1 || got.Status != domain.PositionStatusOpen {
		t.Errorf("steps completed %d, status %s; want 1 and open", got.StepsCompleted, got.Status)
	}
	if !got.LongFilledBaseQty.Equal(got.ShortFilledBaseQty) {
		t.Errorf("long filled %s but short filled %s: the legs differ", got.LongFilledBaseQty, got.ShortFilledBaseQty)
	}
}

// flippingStore quotes one price for its first few ticker reads and another after.
type flippingStore struct {
	*mockMarketStore
	mu      sync.Mutex
	reads   int
	flipAt  int
	flipped decimal.Decimal
}

func (f *flippingStore) GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error) {
	tk, err := f.mockMarketStore.GetTicker(ctx, exchangeID, symbol)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.reads > f.flipAt && tk != nil {
		moved := *tk
		moved.Price = f.flipped
		return &moved, err
	}
	return tk, err
}

// If the very first portion no longer fits when it is about to be sent, the
// position fails with what was wrong rather than with a bare step count.
func TestExecuteSteppedOpen_AFirstPortionThatNoLongerFitsFailsThePosition(t *testing.T) {
	costly := bybitMarket()
	costly.MinCost = dec("50")
	ps := newMockPositionStore()
	p := pendingPosition("first-moves", domain.SizeTypeQuantity, "0.002", "0.001", 2)
	p.Status = domain.PositionStatusOpening
	ps.positions[p.ID] = p
	bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
	tr, ms := limitsTrader(ps, "61000", bybit, okx, costly, okxMarket())
	// The plan is checked with two ticker reads (one per venue) at 61000; every read
	// after that, for the first portion, sees 40000.
	tr.marketStore = &flippingStore{mockMarketStore: ms, flipAt: 2, flipped: dec("40000")}

	err := tr.executeSteppedOpen(operatorCtx(), p, nil)

	wantFailed(t, ps, p, err, "bybit", "minimum cost of 50")
	wantNoOrders(t, ps, bybit, okx)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if got := ps.positions[p.ID].StopReason; got != domain.StopReasonOrderLimits {
		t.Errorf("stop reason = %q, want %q", got, domain.StopReasonOrderLimits)
	}
}
