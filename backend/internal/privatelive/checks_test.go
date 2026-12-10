package privatelive

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const symbol = "DOGE/USDT:USDT"

var testMarket = Market{Symbol: symbol, Contracts: decimal.NewFromInt(50), ContractSize: decimal.NewFromInt(1)}

// venue is an exchange that behaves, except where a field breaks it. It embeds a
// nil adapter: a call the checks are not expected to make panics.
type venue struct {
	base.PrivateExchange

	// What is broken.
	free             int64 // free USDT
	leftover         bool  // a position is open before the run
	hidePosition     bool  // FetchPosition never shows what is held
	acceptsNoopClose bool  // a reduce-only close with nothing to close succeeds
	partialStream    bool  // the stream reports only part of a fill
	silentOnMargin   bool  // the stream says nothing about added margin
	statesNoSettings bool  // a position states no margin mode or leverage

	mu      sync.Mutex
	held    decimal.Decimal
	orders  map[string]*domain.ExchangeOrder // by client ID
	trades  []base.Trade
	updates chan []base.ExchangePosition
	sent    []string // every call that changes the account
}

func newVenue() *venue {
	return &venue{free: 100, orders: map[string]*domain.ExchangeOrder{}}
}

func (v *venue) ID() string { return "bybit" }

func (v *venue) position() base.ExchangePosition {
	p := base.ExchangePosition{
		Symbol: symbol, Side: domain.PositionSideLong, Contracts: v.held,
		EntryPrice: decimal.RequireFromString("0.12"), Leverage: decimal.NewFromInt(leverage), MarginMode: marginMode,
	}
	if v.statesNoSettings {
		p.Leverage, p.MarginMode = decimal.Zero, ""
	}
	return p
}

func (v *venue) FetchBalance(context.Context) ([]base.Balance, error) {
	f := decimal.NewFromInt(v.free)
	return []base.Balance{{Currency: "USDT", Free: f, Total: f}}, nil
}

func (v *venue) FetchPositions(context.Context) ([]base.ExchangePosition, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.leftover {
		return []base.ExchangePosition{{Symbol: "BTC/USDT:USDT", Side: domain.PositionSideLong, Contracts: decimal.NewFromInt(1)}}, nil
	}
	if v.held.IsZero() {
		return nil, nil
	}
	return []base.ExchangePosition{v.position()}, nil
}

func (v *venue) FetchPosition(context.Context, string) (*base.ExchangePosition, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.held.IsZero() || v.hidePosition {
		return nil, nil
	}
	p := v.position()
	return &p, nil
}

func (v *venue) Positions(context.Context) (<-chan []base.ExchangePosition, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.updates = make(chan []base.ExchangePosition, 16)
	return v.updates, nil
}

func (v *venue) SetMarginMode(context.Context, string, string, int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = append(v.sent, "margin_mode")
	return nil
}

func (v *venue) TransferIsolatedMargin(context.Context, string, domain.PositionSide, float64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = append(v.sent, "add_margin")
	if v.updates != nil && !v.silentOnMargin {
		v.updates <- []base.ExchangePosition{v.position()}
	}
	return nil
}

func (v *venue) fill(side domain.OrderSide, amount decimal.Decimal, clientID string) *domain.ExchangeOrder {
	id := "order-" + strconv.Itoa(len(v.orders)+1)
	o := &domain.ExchangeOrder{
		ExchangeOrderID: id, ClientOrderID: clientID, Symbol: symbol, Side: side,
		FilledQty: amount, AveragePrice: decimal.RequireFromString("0.12"), Status: "closed",
	}
	v.orders[clientID] = o
	v.trades = append(v.trades, base.Trade{
		ID: "t-" + id, OrderID: id, Symbol: symbol, Side: side, Price: o.AveragePrice, Amount: amount,
		FeeCost: decimal.RequireFromString("0.003"), FeeCurrency: "USDT", Timestamp: time.Now(),
	})
	if v.updates != nil {
		p := v.position()
		if v.partialStream {
			p.Contracts = p.Contracts.Div(decimal.NewFromInt(5))
		}
		v.updates <- []base.ExchangePosition{p}
	}
	return o
}

func (v *venue) CreateMarketOrder(_ context.Context, _ string, side domain.OrderSide, amount float64, clientID string) (*domain.ExchangeOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = append(v.sent, "open")
	v.held = decimal.NewFromFloat(amount)
	return v.fill(side, v.held, clientID), nil
}

func (v *venue) CloseMarketOrder(_ context.Context, _ string, side domain.OrderSide, amount float64, clientID string) (*domain.ExchangeOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sent = append(v.sent, "close")
	if v.held.IsZero() && !v.acceptsNoopClose {
		return nil, base.ErrPositionAlreadyClosed
	}
	v.held = decimal.Zero
	return v.fill(side, decimal.NewFromFloat(amount), clientID), nil
}

func (v *venue) FetchOrder(_ context.Context, id, _ string) (*domain.ExchangeOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, o := range v.orders {
		if o.ExchangeOrderID == id {
			return o, nil
		}
	}
	return nil, base.ErrOrderNotFound
}

func (v *venue) FetchOrderByClientID(_ context.Context, clientID, _ string) (*domain.ExchangeOrder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if o, ok := v.orders[clientID]; ok {
		return o, nil
	}
	return nil, base.ErrOrderNotFound
}

func (v *venue) FetchTrades(_ context.Context, q base.TradeQuery) ([]base.Trade, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []base.Trade
	for _, t := range v.trades {
		if t.OrderID == q.OrderID {
			out = append(out, t)
		}
	}
	return out, nil
}

func (v *venue) FetchLedger(context.Context, base.LedgerQuery) (base.LedgerPage, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var page base.LedgerPage
	for _, t := range v.trades {
		page.Entries = append(page.Entries, base.LedgerEntry{
			Key: t.ID, Type: "TRADE", Symbol: symbol, Currency: "USDT",
			Fee: t.FeeCost.Neg(), Timestamp: t.Timestamp,
		})
	}
	return page, nil
}

// testConfig is the configuration the job runs with, so that the caps are the
// real ones.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("../../configs/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// runChecks runs the checks on v behind a real guard, and returns each check's
// outcome by name.
func runChecks(t *testing.T, v *venue, with ...func(*Account)) map[string]error {
	t.Helper()
	price := decimal.RequireFromString("0.12")
	guard, approve, err := newGuard(testConfig(t), "bybit", func(context.Context, string) (*domain.Ticker, error) {
		return &domain.Ticker{Symbol: symbol, Bid: price, Ask: price, Price: price}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	results := map[string]error{}
	account := Account{
		Client:         orderguard.Wrap(v, guard),
		Approve:        approve,
		FundingHistory: func(context.Context) ([]base.FundingHistoryEntry, error) { return nil, nil },
		Pick:           func(context.Context) (Market, error) { return testMarket, nil },
	}
	for _, set := range with {
		set(&account)
	}
	Run(context.Background(), account, Timing{
		Poll: time.Millisecond, Venue: 20 * time.Millisecond, Stream: 200 * time.Millisecond,
		Ledger: 20 * time.Millisecond,
	}, func(name string, check func() error) {
		results[name] = check()
	})
	return results
}

func failed(results map[string]error) []string {
	var out []string
	for name, err := range results {
		if err != nil && !errors.Is(err, ErrNotRun) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func TestRunPassesOnAVenueThatBehaves(t *testing.T) {
	v := newVenue()
	results := runChecks(t, v)
	for name, err := range results {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// One check for each call issue #73 lists.
	for _, name := range []string{
		"FetchBalance", "FetchPosition_open", "FetchPositions_open", "SetMarginMode", "TransferIsolatedMargin_add",
		"CreateOrder_market", "FetchOrder_by_id", "FetchOrderByClientID", "CloseOrder_reduce_only",
		"WatchPositions", "FetchFundingHistory", "FetchTrades", "FetchLedger", "flat_at_end",
	} {
		if _, ran := results[name]; !ran {
			t.Errorf("no check named %s", name)
		}
	}
	if !v.held.IsZero() {
		t.Error("the account is not flat")
	}
}

func TestRunSendsNothingToAnAccountThatIsNotReady(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(*venue)
		check  string
	}{
		"a position is already open": {func(v *venue) { v.leftover = true }, "FetchPositions_flat_at_start"},
		"too little money":           {func(v *venue) { v.free = 9 }, "FetchBalance"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVenue()
			tc.breaks(v)
			results := runChecks(t, v)
			if got := failed(results); !slices.Equal(got, []string{tc.check}) {
				t.Errorf("failed checks %v, want %s", got, tc.check)
			}
			if len(v.sent) != 0 {
				t.Errorf("sent %v, want nothing", v.sent)
			}
		})
	}
}

func TestRunEndsFlatWhenACheckFails(t *testing.T) {
	v := newVenue()
	v.hidePosition = true
	results := runChecks(t, v)
	if results["FetchPosition_open"] == nil {
		t.Error("FetchPosition_open passed with no position shown")
	}
	if !errors.Is(results["TransferIsolatedMargin_add"], ErrNotRun) {
		t.Errorf("TransferIsolatedMargin_add = %v, want not run", results["TransferIsolatedMargin_add"])
	}
	if !v.held.IsZero() {
		t.Error("the account is not flat")
	}
}

func TestRunFailsAVenueThatTakesACloseWithNothingToClose(t *testing.T) {
	v := newVenue()
	v.acceptsNoopClose = true
	if got := failed(runChecks(t, v)); !slices.Contains(got, "CloseOrder_nothing_to_close") {
		t.Errorf("failed checks %v, want CloseOrder_nothing_to_close among them", got)
	}
}

// The updates of an order filled in parts arrive together and only the first is
// delivered, so the stream has until the margin is added to show the position.
func TestWatchPositionsTakesTheReportOfTheAddedMargin(t *testing.T) {
	v := newVenue()
	v.partialStream = true
	if err := runChecks(t, v)["WatchPositions"]; err != nil {
		t.Errorf("WatchPositions: %v", err)
	}
}

func TestWatchPositionsFailsOnAStreamThatNeverShowsThePosition(t *testing.T) {
	v := newVenue()
	v.partialStream, v.silentOnMargin = true, true
	err := runChecks(t, v)["WatchPositions"]
	if err == nil || !strings.Contains(err.Error(), "10 contracts, want 50") {
		t.Errorf("WatchPositions = %v, want a failure that says what was reported", err)
	}
}

// A venue whose position does not state them has them read elsewhere.
func TestSettingsInForceAreReadFromTheVenue(t *testing.T) {
	for name, tc := range map[string]struct {
		leverage int64
		passes   bool
	}{
		"as set":          {leverage, true},
		"never took hold": {10, false},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVenue()
			v.statesNoSettings = true
			results := runChecks(t, v, func(a *Account) {
				a.Settings = func(context.Context, base.ExchangePosition) (string, decimal.Decimal, error) {
					return marginMode, decimal.NewFromInt(tc.leverage), nil
				}
			})
			if err := results["SetMarginMode_in_force"]; (err == nil) != tc.passes {
				t.Errorf("SetMarginMode_in_force = %v, want a pass: %v", err, tc.passes)
			}
		})
	}
	v := newVenue()
	v.statesNoSettings = true
	if runChecks(t, v)["SetMarginMode_in_force"] == nil {
		t.Error("SetMarginMode_in_force passed on a position that states nothing")
	}
}

func TestGuardHoldsTheCICaps(t *testing.T) {
	price := decimal.NewFromInt(1)
	_, approve, err := newGuard(testConfig(t), "bybit", func(context.Context, string) (*domain.Ticker, error) {
		return &domain.Ticker{Symbol: symbol, Bid: price, Ask: price, Price: price}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := orderguard.WithPath(context.Background(), orderguard.PathOperator)
	if _, err := approve(ctx, testMarket, decimal.NewFromInt(10)); err != nil {
		t.Errorf("an order of 10 USDT was refused: %v", err)
	}
	if _, err := approve(ctx, testMarket, decimal.NewFromInt(11)); err == nil {
		t.Error("an order of 11 USDT was approved, above the ci cap of 10")
	}
}
