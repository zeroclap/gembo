package orderguard_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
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

const symbol = "BTC/USDT:USDT"

var now = time.Date(2026, 3, 5, 12, 0, 0, 0, time.UTC)

func d(v string) decimal.Decimal { return decimal.RequireFromString(v) }

type state struct {
	mu       sync.Mutex
	kill     domain.KillSwitch
	realized []domain.RealizedPnL
	err      error
	// paused holds the pause of each user who paused their trading.
	paused   map[string]time.Time
	pauseErr error
}

func (s *state) TradingPause(_ context.Context, userID string) (*time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pauseErr != nil {
		return nil, s.pauseErr
	}
	if at, ok := s.paused[userID]; ok {
		return &at, nil
	}
	return nil, nil
}

func (s *state) KillSwitch(context.Context) (domain.KillSwitch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kill, s.err
}

// HaltByGuard keeps what the guard found as the reason, so that a test reads it.
func (s *state) HaltByGuard(_ context.Context, detail string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kill = domain.KillSwitch{Halted: true, Reason: detail, Since: now}
	return nil
}

func (s *state) AddRealizedPnL(_ context.Context, r domain.RealizedPnL) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.realized = append(s.realized, r)
	return nil
}

func (s *state) RealizedPnLSince(_ context.Context, since time.Time) (decimal.Decimal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := decimal.Zero
	for _, r := range s.realized {
		if !r.At.Before(since) {
			sum = sum.Add(r.PnL)
		}
	}
	return sum, s.err
}

type positions []domain.Position

func (p positions) ListPositions(_ context.Context, f domain.PositionFilter) ([]domain.Position, error) {
	var out []domain.Position
	for _, pos := range p {
		if slices.Contains(f.Status, pos.Status) {
			out = append(out, pos)
		}
	}
	return out, nil
}

// unquotedPrices has no quote for one symbol.
type unquotedPrices struct {
	prices
	unquoted string
}

func (p unquotedPrices) GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error) {
	if symbol == p.unquoted {
		return nil, nil
	}
	return p.prices.GetTicker(ctx, exchangeID, symbol)
}

// prices holds one ticker per venue.
type prices map[string]domain.Ticker

func (p prices) GetTicker(_ context.Context, exchangeID, _ string) (*domain.Ticker, error) {
	t, ok := p[exchangeID]
	if !ok {
		return nil, nil
	}
	return &t, nil
}

// venue records every call that sends something.
type venue struct {
	base.PrivateExchange // the reads, which these tests do not make

	id    string
	calls []string
}

func (v *venue) ID() string { return v.id }

// testClientID stands in for the client order ID of an order; the guard does not read it.
const testClientID = "g00000000000000000000000000000000"

func (v *venue) CreateMarketOrder(_ context.Context, _ string, side domain.OrderSide, amount float64, _ string) (*domain.ExchangeOrder, error) {
	v.calls = append(v.calls, fmt.Sprintf("create %s %g", side, amount))
	return &domain.ExchangeOrder{}, nil
}

func (v *venue) CloseMarketOrder(_ context.Context, _ string, side domain.OrderSide, amount float64, _ string) (*domain.ExchangeOrder, error) {
	v.calls = append(v.calls, fmt.Sprintf("close %s %g", side, amount))
	return &domain.ExchangeOrder{}, nil
}

func (v *venue) SetMarginMode(_ context.Context, _, mode string, leverage int) error {
	v.calls = append(v.calls, fmt.Sprintf("margin mode %s %d", mode, leverage))
	return nil
}

func (v *venue) TransferIsolatedMargin(_ context.Context, _ string, side domain.PositionSide, amount float64) error {
	v.calls = append(v.calls, fmt.Sprintf("margin transfer %s %g", side, amount))
	return nil
}

// proposed are the values config.yaml proposes for ci: 20 USD an order, 50 a
// leg, 100 gross a venue, 2 positions, leverage 2, 10 USD of loss a day.
func proposed() orderguard.Settings {
	return orderguard.Settings{
		Env:  config.EnvCI,
		Mode: orderguard.ModeLive,
		Caps: config.OrderCaps{
			MaxOrderNotional: d("20"), MaxLegNotional: d("50"), MaxVenueGrossNotional: d("100"),
			MaxOpenPositions: 2, MaxLeverage: 2, MaxDailyRealizedLoss: d("10"),
		},
	}
}

// position holds longQty and shortQty of the base asset at a price of 100.
func position(id string, status domain.PositionStatus, longQty, shortQty string) domain.Position {
	return domain.Position{
		ID: id, Symbol: symbol, Status: status,
		LongExchangeID: "bybit", ShortExchangeID: "okx",
		LongFilledBaseQty: d(longQty), ShortFilledBaseQty: d(shortQty),
		LongContractSize: d("1"), ShortContractSize: d("1"),
		LongEntryPrice: d("100"), ShortEntryPrice: d("100"),
	}
}

type fixture struct {
	settings  orderguard.Settings
	state     *state
	positions positions
	prices    prices
	// unquoted is a symbol with no ticker on any venue, "" for none.
	unquoted string
}

// newFixture has one position being opened, "new", and a price of 100 on both
// venues, so that 0.1 of the base asset is 10 USD.
func newFixture() *fixture {
	return &fixture{
		settings:  proposed(),
		state:     &state{},
		positions: positions{position("new", domain.PositionStatusOpening, "0", "0")},
		prices: prices{
			"bybit": {Price: d("100"), SourceTime: now},
			"okx":   {Price: d("100"), SourceTime: now},
		},
	}
}

func (f *fixture) guard(opts ...orderguard.Option) *orderguard.Guard {
	opts = append([]orderguard.Option{
		orderguard.WithClock(func() time.Time { return now }),
		orderguard.WithLogger(slog.New(slog.DiscardHandler)),
	}, opts...)
	return orderguard.New(f.settings, f.state, f.positions, unquotedPrices{f.prices, f.unquoted}, opts...)
}

// request opens the position "new" with these orders on each leg.
func request(orders ...string) orderguard.Request {
	amounts := make([]decimal.Decimal, len(orders))
	for i, o := range orders {
		amounts[i] = d(o)
	}
	return orderguard.Request{
		UserID: "user-1", PositionID: "new", Symbol: symbol, Leverage: 2, NewPosition: true, Margin: true,
		Legs: []orderguard.Leg{
			{Name: "long", Venue: "bybit", Side: domain.OrderSideBuy, ContractSize: d("1"), Orders: amounts},
			{Name: "short", Venue: "okx", Side: domain.OrderSideSell, ContractSize: d("1"), Orders: amounts},
		},
	}
}

func operator() context.Context {
	return orderguard.WithPath(context.Background(), orderguard.PathOperator)
}

func wantRule(t *testing.T, err error, rule orderguard.Rule, mentions ...string) {
	t.Helper()
	refusal, ok := orderguard.AsRefusal(err)
	if !ok {
		t.Fatalf("got %v, want a refusal by %s", err, rule)
	}
	if refusal.Rule != rule {
		t.Fatalf("refused by %s (%s), want %s", refusal.Rule, refusal.Detail, rule)
	}
	if !strings.Contains(err.Error(), string(rule)) {
		t.Errorf("%q does not name the rule %s", err, rule)
	}
	for _, m := range mentions {
		if !strings.Contains(refusal.Detail, m) {
			t.Errorf("%q does not mention %q", refusal.Detail, m)
		}
	}
}

func TestApprovePassesWithinEveryCap(t *testing.T) {
	f := newFixture()
	// Exactly at the order, leverage and position caps.
	f.positions = append(f.positions, position("other", domain.PositionStatusOpen, "0.8", "0.8"))
	if _, err := f.guard().Approve(operator(), request("0.2")); err != nil {
		t.Fatalf("Approve: %v", err)
	}
}

func TestEachCapRefusesAndNamesItself(t *testing.T) {
	tests := []struct {
		rule     orderguard.Rule
		set      func(f *fixture, req *orderguard.Request)
		mentions []string
	}{
		{
			rule: orderguard.RuleOrderNotional,
			set: func(_ *fixture, req *orderguard.Request) {
				req.Legs[0].Orders = []decimal.Decimal{d("0.21")}
			},
			mentions: []string{"bybit", "21", "20"},
		},
		{
			// 0.2 + 0.2 + 0.2 is 60 USD in orders of 20, each within its cap.
			rule: orderguard.RuleLegNotional,
			set: func(_ *fixture, req *orderguard.Request) {
				req.Legs[0].Orders = []decimal.Decimal{d("0.2"), d("0.2"), d("0.2")}
			},
			mentions: []string{"long", "60", "50"},
		},
		{
			// The short leg already holds 40 USD, and 20 more would be 60.
			rule: orderguard.RuleLegNotional,
			set: func(f *fixture, req *orderguard.Request) {
				f.positions[0] = position("new", domain.PositionStatusOpen, "0.4", "0.4")
				req.NewPosition = false
				req.Legs = []orderguard.Leg{req.Legs[1]}
				req.Legs[0].Orders = []decimal.Decimal{d("0.2")}
			},
			mentions: []string{"short", "40 held", "20 added", "50"},
		},
		{
			// Another position holds 90 USD on each venue, and this adds 20.
			rule: orderguard.RuleVenueGross,
			set: func(f *fixture, req *orderguard.Request) {
				f.positions = append(f.positions, position("other", domain.PositionStatusOpen, "0.9", "0.9"))
				req.Legs[0].Orders = []decimal.Decimal{d("0.2")}
			},
			mentions: []string{"holds on bybit over its cap of 100"},
		},
		{
			rule: orderguard.RuleOpenPositions,
			set: func(f *fixture, _ *orderguard.Request) {
				f.positions = append(f.positions,
					position("one", domain.PositionStatusOpen, "0.1", "0.1"),
					position("two", domain.PositionStatusClosing, "0.1", "0.1"))
			},
			mentions: []string{"as many positions as its cap of 2 allows"},
		},
		{
			rule:     orderguard.RuleLeverage,
			set:      func(_ *fixture, req *orderguard.Request) { req.Leverage = 3 },
			mentions: []string{"leverage 3", "cap is 2"},
		},
		{
			// A leverage nobody said is not one the cap can pass.
			rule:     orderguard.RuleLeverage,
			set:      func(_ *fixture, req *orderguard.Request) { req.Leverage = 0 },
			mentions: []string{"leverage 0"},
		},
		{
			rule: orderguard.RuleDailyLoss,
			set: func(f *fixture, _ *orderguard.Request) {
				f.state.realized = []domain.RealizedPnL{{PnL: d("-10"), At: now.Add(-time.Hour)}}
			},
			mentions: []string{"daily loss cap of 10 is reached"},
		},
		{
			rule:     orderguard.RuleNoPrice,
			set:      func(f *fixture, _ *orderguard.Request) { delete(f.prices, "okx") },
			mentions: []string{"okx"},
		},
		{
			// Exposure that cannot be valued might be over the cap.
			rule: orderguard.RuleNoPrice,
			set: func(f *fixture, _ *orderguard.Request) {
				other := position("other", domain.PositionStatusOpen, "0.1", "0.1")
				other.Symbol, other.LongEntryPrice = "ETH/USDT:USDT", decimal.Zero
				f.positions = append(f.positions, other)
				f.prices = prices{} // nothing is quoted
			},
		},
		{
			rule: orderguard.RuleStateUnavailable,
			set: func(f *fixture, _ *orderguard.Request) {
				f.state.err = errors.New("database is down")
			},
			mentions: []string{"database is down"},
		},
		{
			rule:     orderguard.RuleStateUnavailable,
			set:      func(_ *fixture, req *orderguard.Request) { req.PositionID = "unknown" },
			mentions: []string{"unknown"},
		},
	}
	for _, tt := range tests {
		t.Run(string(tt.rule), func(t *testing.T) {
			f, req := newFixture(), request("0.1")
			tt.set(f, &req)
			_, err := f.guard().Approve(operator(), req)
			wantRule(t, err, tt.rule, tt.mentions...)
		})
	}
}

// A missing cap refuses; it does not mean there is no limit.
func TestAMissingCapRefuses(t *testing.T) {
	tests := map[orderguard.Rule]func(*config.OrderCaps){
		orderguard.RuleOrderNotional: func(c *config.OrderCaps) { c.MaxOrderNotional = decimal.Zero },
		orderguard.RuleLegNotional:   func(c *config.OrderCaps) { c.MaxLegNotional = decimal.Zero },
		orderguard.RuleVenueGross:    func(c *config.OrderCaps) { c.MaxVenueGrossNotional = decimal.Zero },
		orderguard.RuleOpenPositions: func(c *config.OrderCaps) { c.MaxOpenPositions = 0 },
		orderguard.RuleLeverage:      func(c *config.OrderCaps) { c.MaxLeverage = 0 },
		orderguard.RuleDailyLoss:     func(c *config.OrderCaps) { c.MaxDailyRealizedLoss = decimal.Zero },
	}
	for missing, unset := range tests {
		t.Run(string(missing), func(t *testing.T) {
			f := newFixture()
			unset(&f.settings.Caps)
			_, err := f.guard().Approve(operator(), request("0.1"))
			wantRule(t, err, orderguard.RuleCapNotSet, string(missing))
		})
	}
}

func TestKillSwitchBlocksIncreasesAndLetsClosesThrough(t *testing.T) {
	f := newFixture()
	f.state.kill = domain.KillSwitch{Halted: true, Reason: "operator said so", Since: now}
	g := f.guard()
	v := &venue{id: "bybit"}
	c := orderguard.Wrap(v, g)

	_, err := g.Approve(operator(), request("0.1"))
	wantRule(t, err, orderguard.RuleKillSwitch, "operator said so")

	f.positions[0] = position("new", domain.PositionStatusOpen, "0.1", "0.1")
	increase := request("0.1")
	increase.NewPosition = false
	_, err = f.guard().Approve(operator(), increase)
	wantRule(t, err, orderguard.RuleKillSwitch)

	_, err = c.CreateMarketOrder(operator(), symbol, domain.OrderSideBuy, 0.1, testClientID)
	wantRule(t, err, orderguard.RuleNotApproved)

	if err := g.AllowReduce(operator()); err != nil {
		t.Errorf("AllowReduce under the kill switch: %v", err)
	}
	if _, err := c.CloseMarketOrder(operator(), symbol, domain.OrderSideSell, 0.1, testClientID); err != nil {
		t.Errorf("CloseMarketOrder under the kill switch: %v", err)
	}
	if err := c.TransferIsolatedMargin(operator(), symbol, domain.PositionSideLong, 5); err != nil {
		t.Errorf("adding margin under the kill switch: %v", err)
	}
	want := []string{"close sell 0.1", "margin transfer long 5"}
	if !slices.Equal(v.calls, want) {
		t.Errorf("venue calls %v, want %v", v.calls, want)
	}
}

// Closing is never blocked by a cap, whatever state the caps are in.
func TestClosesIgnoreTheCaps(t *testing.T) {
	f := newFixture()
	f.settings.Caps = config.OrderCaps{}
	f.state.err = errors.New("database is down")
	v := &venue{id: "bybit"}
	c := orderguard.Wrap(v, f.guard())

	if _, err := c.CloseMarketOrder(operator(), symbol, domain.OrderSideSell, 1000, testClientID); err != nil {
		t.Fatalf("CloseMarketOrder: %v", err)
	}
	if len(v.calls) != 1 {
		t.Errorf("venue calls %v, want the close", v.calls)
	}
}

// sendEverything makes each of the four calls that send something.
func sendEverything(ctx context.Context, c base.PrivateExchange) map[string]error {
	errs := make(map[string]error)
	_, errs["create"] = c.CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.1, testClientID)
	_, errs["close"] = c.CloseMarketOrder(ctx, symbol, domain.OrderSideSell, 0.1, testClientID)
	errs["margin mode"] = c.SetMarginMode(ctx, symbol, "isolated", 2)
	errs["margin transfer"] = c.TransferIsolatedMargin(ctx, symbol, domain.PositionSideLong, 5)
	return errs
}

func TestOffAndDryRunSendNothing(t *testing.T) {
	tests := []struct {
		mode orderguard.Mode
		rule orderguard.Rule
	}{
		{orderguard.ModeOff, orderguard.RuleModeOff},
		{"", orderguard.RuleModeOff}, // never configured
		{orderguard.ModeDryRun, orderguard.RuleDryRun},
	}
	for _, tt := range tests {
		t.Run(string(tt.mode), func(t *testing.T) {
			f := newFixture()
			f.settings.Mode = tt.mode
			g := f.guard()
			v := &venue{id: "bybit"}

			ctx, err := g.Approve(operator(), request("0.1"))
			wantRule(t, err, tt.rule)
			wantRule(t, g.AllowReduce(operator()), tt.rule)
			for call, err := range sendEverything(ctx, orderguard.Wrap(v, g)) {
				t.Run(call, func(t *testing.T) { wantRule(t, err, tt.rule) })
			}
			if len(v.calls) != 0 {
				t.Errorf("the venue received %v", v.calls)
			}
		})
	}
}

// dry_run runs the same checks first, so that what it records would have gone.
func TestDryRunRunsTheChecksAndSaysWhatItWouldSend(t *testing.T) {
	f := newFixture()
	f.settings.Mode = orderguard.ModeDryRun

	_, err := f.guard().Approve(operator(), request("0.1"))
	if !orderguard.IsDryRun(err) {
		t.Fatalf("got %v, want dry_run", err)
	}
	wantRule(t, err, orderguard.RuleDryRun, "would buy 0.1 contracts", "on bybit", "on okx", "leverage 2")

	_, err = f.guard().Approve(operator(), request("0.3"))
	wantRule(t, err, orderguard.RuleOrderNotional)
}

func TestAClientWithoutAGuardOnlyReads(t *testing.T) {
	v := &venue{id: "bybit"}
	c := orderguard.Wrap(v, nil)
	for call, err := range sendEverything(operator(), c) {
		t.Run(call, func(t *testing.T) { wantRule(t, err, orderguard.RuleReadOnly) })
	}
	// Handing it to a guard does not give it one.
	again := orderguard.Wrap(c, newFixture().guard())
	_, err := again.CloseMarketOrder(operator(), symbol, domain.OrderSideSell, 0.1, testClientID)
	wantRule(t, err, orderguard.RuleReadOnly)
	if len(v.calls) != 0 {
		t.Errorf("the venue received %v", v.calls)
	}
}

func TestEachAutomaticPathHasItsOwnSwitch(t *testing.T) {
	switches := map[orderguard.Path]func(*config.AutomaticPaths){
		orderguard.PathAutoClose:     func(a *config.AutomaticPaths) { a.AutoClose = true },
		orderguard.PathRebalance:     func(a *config.AutomaticPaths) { a.Rebalance = true },
		orderguard.PathSpreadMonitor: func(a *config.AutomaticPaths) { a.SpreadMonitor = true },
		orderguard.PathReconcile:     func(a *config.AutomaticPaths) { a.Reconcile = true },
		orderguard.PathArmedEntry:    func(a *config.AutomaticPaths) { a.ArmedEntry = true },
	}
	for on, enable := range switches {
		t.Run(string(on), func(t *testing.T) {
			f := newFixture()
			enable(&f.settings.Automatic)
			g := f.guard()
			for path := range switches {
				v := &venue{id: "bybit"}
				c := orderguard.Wrap(v, g)
				ctx := orderguard.WithPath(context.Background(), path)
				_, err := c.CloseMarketOrder(ctx, symbol, domain.OrderSideSell, 0.1, testClientID)
				if path == on {
					if err != nil || len(v.calls) != 1 {
						t.Errorf("%s is on: err %v, venue calls %v", path, err, v.calls)
					}
					_, err = g.Approve(ctx, request("0.1"))
					if err != nil {
						t.Errorf("%s is on: Approve: %v", path, err)
					}
					continue
				}
				wantRule(t, err, orderguard.RulePathOff, string(path))
				_, err = g.Approve(ctx, request("0.1"))
				wantRule(t, err, orderguard.RulePathOff, string(path))
				if len(v.calls) != 0 {
					t.Errorf("%s is off: the venue received %v", path, v.calls)
				}
			}
		})
	}
}

// Precheck answers as Approve would for a position that is not stored yet, and
// approves nothing.
func TestPrecheckAsksWhatApproveAsksAndApprovesNothing(t *testing.T) {
	ctx := orderguard.WithPath(context.Background(), orderguard.PathArmedEntry)
	req := request("0.1")
	req.PositionID, req.NewPosition = "", false

	f := newFixture()
	f.settings.Automatic.ArmedEntry = true
	g := f.guard()
	if err := g.Precheck(ctx, req); err != nil {
		t.Fatalf("Precheck: %v", err)
	}
	// Nothing was approved: an order is still refused.
	v := &venue{id: "bybit"}
	_, err := orderguard.Wrap(v, g).CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.1, testClientID)
	wantRule(t, err, orderguard.RuleNotApproved)

	for _, tt := range []struct {
		name string
		set  func(*fixture)
		rule orderguard.Rule
	}{
		{"switch off", func(f *fixture) { f.settings.Automatic.ArmedEntry = false }, orderguard.RulePathOff},
		{"mode off", func(f *fixture) { f.settings.Mode = orderguard.ModeOff }, orderguard.RuleModeOff},
		{"dry run", func(f *fixture) { f.settings.Mode = orderguard.ModeDryRun }, orderguard.RuleDryRun},
		{"kill switch", func(f *fixture) {
			f.state.kill = domain.KillSwitch{Halted: true, Reason: "test", Since: time.Now()}
		}, orderguard.RuleKillSwitch},
		{"no cap", func(f *fixture) { f.settings.Caps.MaxOrderNotional = decimal.Zero }, orderguard.RuleCapNotSet},
		// The new position counts against their number.
		{"no room", func(f *fixture) {
			f.positions = append(f.positions, position("a", domain.PositionStatusOpen, "0.1", "0.1"),
				position("b", domain.PositionStatusOpen, "0.1", "0.1"))
		}, orderguard.RuleOpenPositions},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			f.settings.Automatic.ArmedEntry = true
			tt.set(f)
			wantRule(t, f.guard().Precheck(ctx, req), tt.rule)
		})
	}
}

// What reconciliation auto-closes needs both switches.
func TestEveryPathACallCameFromHasToBeOn(t *testing.T) {
	ctx := orderguard.WithPath(orderguard.WithPath(context.Background(), orderguard.PathReconcile), orderguard.PathAutoClose)
	for _, automatic := range []config.AutomaticPaths{{Reconcile: true}, {AutoClose: true}} {
		f := newFixture()
		f.settings.Automatic = automatic
		wantRule(t, f.guard().AllowReduce(ctx), orderguard.RulePathOff)
	}
	f := newFixture()
	f.settings.Automatic = config.AutomaticPaths{Reconcile: true, AutoClose: true}
	if err := f.guard().AllowReduce(ctx); err != nil {
		t.Errorf("both on: %v", err)
	}
}

func TestACallThatDoesNotSayWhatSendsItIsRefused(t *testing.T) {
	g := newFixture().guard()
	wantRule(t, g.AllowReduce(context.Background()), orderguard.RulePathUnknown)
	wantRule(t, g.AllowReduce(orderguard.WithPath(context.Background(), "new_feature")), orderguard.RulePathOff)
}

func TestAnApprovalCoversEachCallOnce(t *testing.T) {
	g := newFixture().guard()
	bybit, okx, binance := &venue{id: "bybit"}, &venue{id: "okx"}, &venue{id: "binance"}
	long, short, third := orderguard.Wrap(bybit, g), orderguard.Wrap(okx, g), orderguard.Wrap(binance, g)

	// Without an approval, no call site can open anything.
	_, err := long.CreateMarketOrder(operator(), symbol, domain.OrderSideBuy, 0.1, testClientID)
	wantRule(t, err, orderguard.RuleNotApproved)
	wantRule(t, long.SetMarginMode(operator(), symbol, "isolated", 2), orderguard.RuleNotApproved)

	ctx, err := g.Approve(operator(), request("0.1"))
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	notCovered := map[string]func() error{
		"another venue": func() error {
			_, err := third.CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.1, testClientID)
			return err
		},
		"another symbol": func() error {
			_, err := long.CreateMarketOrder(ctx, "ETH/USDT:USDT", domain.OrderSideBuy, 0.1, testClientID)
			return err
		},
		"the other side": func() error {
			_, err := long.CreateMarketOrder(ctx, symbol, domain.OrderSideSell, 0.1, testClientID)
			return err
		},
		"more": func() error {
			_, err := long.CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.11, testClientID)
			return err
		},
		"nothing": func() error {
			_, err := long.CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, math.NaN(), testClientID)
			return err
		},
		"another leverage": func() error { return long.SetMarginMode(ctx, symbol, "isolated", 3) },
		"another guard": func() error {
			_, err := orderguard.Wrap(&venue{id: "bybit"}, newFixture().guard()).
				CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.1, testClientID)
			return err
		},
	}
	for name, call := range notCovered {
		t.Run(name, func(t *testing.T) { wantRule(t, call(), orderguard.RuleNotApproved) })
	}

	for _, c := range []base.PrivateExchange{long, short} {
		if err := c.SetMarginMode(ctx, symbol, "isolated", 2); err != nil {
			t.Fatalf("SetMarginMode on %s: %v", c.ID(), err)
		}
		wantRule(t, c.SetMarginMode(ctx, symbol, "isolated", 2), orderguard.RuleNotApproved)
	}
	if _, err := long.CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.1, testClientID); err != nil {
		t.Fatalf("long order: %v", err)
	}
	if _, err := short.CreateMarketOrder(ctx, symbol, domain.OrderSideSell, 0.1, testClientID); err != nil {
		t.Fatalf("short order: %v", err)
	}
	_, err = long.CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.1, testClientID)
	wantRule(t, err, orderguard.RuleNotApproved)

	want := []string{"margin mode isolated 2", "create buy 0.1"}
	if !slices.Equal(bybit.calls, want) {
		t.Errorf("bybit received %v, want %v", bybit.calls, want)
	}
}

// One leg over a cap refuses both: the other has no approval either.
func TestAPairIsApprovedWholeOrNotAtAll(t *testing.T) {
	f := newFixture()
	f.prices["okx"] = domain.Ticker{Price: d("300"), SourceTime: now} // 0.1 is 30 USD there
	g := f.guard()
	bybit := &venue{id: "bybit"}

	ctx, err := g.Approve(operator(), request("0.1"))
	wantRule(t, err, orderguard.RuleOrderNotional, "okx")

	_, err = orderguard.Wrap(bybit, g).CreateMarketOrder(ctx, symbol, domain.OrderSideBuy, 0.1, testClientID)
	wantRule(t, err, orderguard.RuleNotApproved)
	if len(bybit.calls) != 0 {
		t.Errorf("the venue within the cap received %v", bybit.calls)
	}
}

func TestMarginIsNeverRemoved(t *testing.T) {
	v := &venue{id: "bybit"}
	c := orderguard.Wrap(v, newFixture().guard())
	for _, amount := range []float64{-5, 0, math.NaN()} {
		wantRule(t, c.TransferIsolatedMargin(operator(), symbol, domain.PositionSideLong, amount),
			orderguard.RuleMarginRemoval)
	}
	if len(v.calls) != 0 {
		t.Errorf("the venue received %v", v.calls)
	}
}

func TestAStalePriceRefuses(t *testing.T) {
	tests := map[string]time.Time{
		"older than the limit": now.Add(-11 * time.Second),
		"quoted at no time":    {},
	}
	for name, quoted := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			f.prices["okx"] = domain.Ticker{Price: d("100"), SourceTime: quoted}
			_, err := f.guard(orderguard.WithMaxPriceAge(10*time.Second)).Approve(operator(), request("0.1"))
			wantRule(t, err, orderguard.RuleNoPrice, "okx")
		})
	}
	f := newFixture()
	if _, err := f.guard(orderguard.WithMaxPriceAge(10*time.Second)).Approve(operator(), request("0.1")); err != nil {
		t.Errorf("fresh prices: %v", err)
	}
}

// A position being opened counts for what it asked for: it may have filled more
// than is recorded.
func TestAnOpeningPositionCountsInFull(t *testing.T) {
	f := newFixture()
	other := position("other", domain.PositionStatusOpening, "0", "0")
	other.RequestedBaseQty = d("0.9")
	f.positions = append(f.positions, other)

	// The total is in the log and not in the refusal (issue #398): 90 USD of the
	// position being opened and 20 asked for.
	var log bytes.Buffer
	_, err := f.guard(orderguard.WithLogger(slog.New(slog.NewTextHandler(&log, nil)))).Approve(operator(), request("0.2"))
	wantRule(t, err, orderguard.RuleVenueGross)
	if !strings.Contains(log.String(), "would_hold=110") {
		t.Errorf("the log does not hold what the venue would hold:\n%s", log.String())
	}
}

func TestRealizedLossSetsTheKillSwitch(t *testing.T) {
	f := newFixture()
	g := f.guard()
	record := func(pnl string, at time.Time) {
		t.Helper()
		if err := g.RecordRealized(context.Background(), domain.RealizedPnL{PnL: d(pnl), At: at}); err != nil {
			t.Fatalf("RecordRealized: %v", err)
		}
	}

	record("-9", now.Add(-24*time.Hour)) // yesterday's does not count today
	record("-6", now)
	record("2", now) // gains are netted
	record("-5", now)
	if f.state.kill.Halted {
		t.Fatalf("halted at a net loss of 9: %s", f.state.kill.Reason)
	}
	record("-1", time.Time{}) // now, by the guard's clock
	if !f.state.kill.Halted || !strings.Contains(f.state.kill.Reason, string(orderguard.RuleDailyLoss)) {
		t.Fatalf("kill switch %+v, want halted naming the daily loss cap", f.state.kill)
	}

	// It stays set when the day is won back.
	record("100", now)
	_, err := g.Approve(operator(), request("0.1"))
	wantRule(t, err, orderguard.RuleKillSwitch)
}
