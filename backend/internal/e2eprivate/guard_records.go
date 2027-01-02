package e2eprivate

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// GuardRecords is the order guard's store of the browser replay harness (issue
// #396): the platform's halt, which the harness's admin API sets, and each
// user's pause, in memory. It holds two open positions of the operator, which
// are only counted. Nothing here sends an order, and nothing reads a venue.
type GuardRecords struct {
	// The halt of the platform, as the admin API changes it.
	*storetest.PlatformHalts
	// The rest of the position store is deliberately absent.
	store.PositionStore

	userID string

	mu     sync.Mutex
	kill   domain.KillSwitch
	paused map[string]time.Time
}

var (
	_ store.OrderGuardStore   = (*GuardRecords)(nil)
	_ store.PlatformHaltStore = (*GuardRecords)(nil)
)

// OperatorWaiting is what the guard says a pause keeps the operator from
// opening.
var OperatorWaiting = domain.WaitingOpens{Trades: 2, Entries: 1}

// NewGuardRecords returns the records of the operator with userID.
func NewGuardRecords(userID string) *GuardRecords {
	g := &GuardRecords{userID: userID, paused: map[string]time.Time{}}
	g.PlatformHalts = &storetest.PlatformHalts{OnSwitch: g.setKillSwitch, Waiting: OperatorWaiting}
	return g
}

// Reset ends any halt and every pause, so that a test leaves nothing for the
// next one.
func (g *GuardRecords) Reset(ctx context.Context) error {
	if _, err := g.EndHalt(ctx, ""); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	clear(g.paused)
	return nil
}

func (g *GuardRecords) setKillSwitch(ks domain.KillSwitch) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.kill = ks
}

// KillSwitch implements store.OrderGuardStore.
func (g *GuardRecords) KillSwitch(context.Context) (domain.KillSwitch, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.kill, nil
}

// HaltByGuard implements store.OrderGuardStore.
func (g *GuardRecords) HaltByGuard(ctx context.Context, detail string) error {
	_, _, err := g.StartHalt(ctx, domain.NewHalt{
		Kind: domain.HaltIncident, Source: domain.HaltByGuard, Message: domain.GuardHaltMessage, Note: detail,
	}, "")
	return err
}

// AddRealizedPnL implements store.OrderGuardStore.
func (g *GuardRecords) AddRealizedPnL(context.Context, domain.RealizedPnL) error { return nil }

// RealizedPnLSince implements store.OrderGuardStore.
func (g *GuardRecords) RealizedPnLSince(context.Context, time.Time) (decimal.Decimal, error) {
	return decimal.Zero, nil
}

// TradingPause implements store.OrderGuardStore.
func (g *GuardRecords) TradingPause(_ context.Context, userID string) (*time.Time, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if at, ok := g.paused[userID]; ok {
		return &at, nil
	}
	return nil, nil
}

// PauseTrading implements store.OrderGuardStore.
func (g *GuardRecords) PauseTrading(_ context.Context, userID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.paused[userID]; !ok {
		g.paused[userID] = time.Now().UTC().Truncate(time.Second)
	}
	return nil
}

// ResumeTrading implements store.OrderGuardStore.
func (g *GuardRecords) ResumeTrading(_ context.Context, userID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.paused, userID)
	return nil
}

// WaitingOpens implements store.OrderGuardStore.
func (g *GuardRecords) WaitingOpens(_ context.Context, userID string) (domain.WaitingOpens, error) {
	if userID != g.userID {
		return domain.WaitingOpens{}, nil
	}
	return OperatorWaiting, nil
}

// SaveOrderGuardSettings implements store.OrderGuardStore.
func (g *GuardRecords) SaveOrderGuardSettings(context.Context, json.RawMessage) error { return nil }

// OrderGuardSettings implements store.OrderGuardStore: position-manager never
// started here.
func (g *GuardRecords) OrderGuardSettings(context.Context) (json.RawMessage, time.Time, error) {
	return nil, time.Time{}, nil
}

// ListPositions is the operator's two open positions.
func (g *GuardRecords) ListPositions(_ context.Context, f domain.PositionFilter) ([]domain.Position, error) {
	if f.UserID != "" && f.UserID != g.userID {
		return nil, nil
	}
	var out []domain.Position
	for _, p := range []domain.Position{
		{ID: "0b5a2c7e-2a16-4c55-9b0e-6c0a1f1f9d01", UserID: g.userID, Symbol: "BTC/USDT:USDT",
			Status: domain.PositionStatusOpen, LongExchangeID: "bybit", ShortExchangeID: "okx"},
		{ID: "0b5a2c7e-2a16-4c55-9b0e-6c0a1f1f9d02", UserID: g.userID, Symbol: "ETH/USDT:USDT",
			Status: domain.PositionStatusOpen, LongExchangeID: "okx", ShortExchangeID: "bybit"},
	} {
		if len(f.Status) == 0 || slices.Contains(f.Status, p.Status) {
			out = append(out, p)
		}
	}
	return out, nil
}
