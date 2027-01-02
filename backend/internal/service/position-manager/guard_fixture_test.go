package positionmanager

import (
	"context"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// guardState is the guard's persisted state, in memory.
type guardState struct {
	mu       sync.Mutex
	kill     domain.KillSwitch
	realized []domain.RealizedPnL
	paused   map[string]time.Time
}

func (s *guardState) KillSwitch(context.Context) (domain.KillSwitch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kill, nil
}

func (s *guardState) TradingPause(_ context.Context, userID string) (*time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at, ok := s.paused[userID]; ok {
		return &at, nil
	}
	return nil, nil
}

// pause pauses the user's trading.
func (s *guardState) pause(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused == nil {
		s.paused = map[string]time.Time{}
	}
	s.paused[userID] = time.Date(2026, 3, 5, 12, 0, 0, 0, time.UTC)
}

// HaltByGuard keeps what the guard found as the reason, so that a test reads it.
func (s *guardState) HaltByGuard(ctx context.Context, detail string) error {
	return s.SetKillSwitch(ctx, true, detail)
}

// SetKillSwitch is how a test halts or resumes the platform.
func (s *guardState) SetKillSwitch(_ context.Context, halted bool, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kill = domain.KillSwitch{Halted: halted, Reason: reason, Since: time.Now()}
	return nil
}

func (s *guardState) AddRealizedPnL(_ context.Context, r domain.RealizedPnL) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.realized = append(s.realized, r)
	return nil
}

func (s *guardState) RealizedPnLSince(_ context.Context, since time.Time) (decimal.Decimal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sum := decimal.Zero
	for _, r := range s.realized {
		if !r.At.Before(since) {
			sum = sum.Add(r.PnL)
		}
	}
	return sum, nil
}

// guardPrices reads the trader's market store when it is asked, because some
// tests replace the store, and quotes 50000 for a symbol it does not hold.
type guardPrices struct{ tr *Trader }

func (g guardPrices) GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error) {
	if t, err := g.tr.marketStore.GetTicker(ctx, exchangeID, symbol); err == nil && t != nil {
		return t, nil
	}
	return &domain.Ticker{ExchangeID: exchangeID, Symbol: symbol, Price: decimal.NewFromInt(50000)}, nil
}

// guardSpend reads the trader's top-ups when it is asked, which a test about them
// sets after the guard.
type guardSpend struct{ tr *Trader }

func (g guardSpend) AutoMarginSince(ctx context.Context, positionID, leg, credentialID string,
	since time.Time) (decimal.Decimal, decimal.Decimal, error) {
	if g.tr.topUps == nil {
		return decimal.Zero, decimal.Zero, nil
	}
	return g.tr.topUps.AutoMarginSince(ctx, positionID, leg, credentialID, since)
}

// openSettings is a live guard with every automatic path on and caps that no
// test reaches, so that tests about something else are not refused.
func openSettings() orderguard.Settings {
	high := decimal.NewFromInt(1_000_000_000)
	return orderguard.Settings{
		Env:  config.EnvCI,
		Mode: orderguard.ModeLive,
		Automatic: config.AutomaticPaths{
			AutoClose: true, Rebalance: true, SpreadMonitor: true, Reconcile: true, ArmedEntry: true,
			ExitOrder: true, MarginTopUp: true, MarginClose: true,
		},
		Caps: config.OrderCaps{
			MaxOrderNotional: high, MaxLegNotional: high, MaxVenueGrossNotional: high,
			MaxDailyRealizedLoss: high, MaxOpenPositions: 1000, MaxLeverage: 125,
			MarginTopUp: config.MarginTopUpCaps{
				MaxTransfer: high, MaxLegDay: high, MaxAccountDay: high, Reserve: decimal.NewFromInt(1),
			},
		},
	}
}

// setGuard gives the trader a guard enforcing settings and returns its state.
func setGuard(tr *Trader, settings orderguard.Settings) *guardState {
	state := &guardState{}
	tr.guard = orderguard.New(settings, state, tr.store, guardPrices{tr}, orderguard.WithLogger(tr.logger),
		orderguard.WithTopUpSpend(guardSpend{tr}))
	return state
}

// operatorCtx is what executeOpen hands on to the flows that tests call
// directly: the guard refuses a call that does not say what sends it.
func operatorCtx() context.Context {
	return orderguard.WithPath(context.Background(), orderguard.PathOperator)
}
