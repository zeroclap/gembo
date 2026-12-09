package api

// What gembocli_driver_test.go needs of this package. That test is in package
// api_test because the package it tests, internal/e2eprivate, imports this one.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// DriverSymbol is the market DriverAPI can open.
const DriverSymbol = sizedBTC

// DriverAPI is the real handlers, served, with the built CLI to run against them.
type DriverAPI struct {
	Binary, URL, Token string

	h      *Handler
	ps     *mockPositionStore
	pnls   *mockPnLStore
	ledger *mockLedgerStore
}

func serveDriverAPI(t *testing.T, d *DriverAPI) *DriverAPI {
	t.Helper()
	d.Binary = gemboBinary(t)
	d.URL = gemboServer(t, d.h).URL
	d.Token = testToken()
	return d
}

// Do runs what runs the CLI, under gemboOrder, so that the race detector knows
// the handlers see what the test set up before it and the test what they wrote.
func (d *DriverAPI) Do(run func()) {
	gemboOrder.Add(1)
	run()
	gemboOrder.Load()
}

// NewDriverTradingAPI is an API that takes opens: a live order guard with every
// automatic path on, and position-manager listening.
func NewDriverTradingAPI(t *testing.T) *DriverAPI {
	t.Helper()
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	h.signals = &fakeSignaler{listeners: 1}
	raw, err := json.Marshal(orderguard.Settings{
		Env: "ci", Mode: orderguard.ModeLive,
		Automatic: config.AutomaticPaths{AutoClose: true, Rebalance: true, SpreadMonitor: true, Reconcile: true},
		Caps: config.OrderCaps{
			MaxOrderNotional: dec("100000"), MaxLegNotional: dec("100000"), MaxVenueGrossNotional: dec("100000"),
			MaxOpenPositions: 5, MaxLeverage: 2, MaxDailyRealizedLoss: dec("10"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.SaveOrderGuardSettings(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	return serveDriverAPI(t, &DriverAPI{h: h, ps: ps})
}

// Stored returns how many positions there are, and the one with this ID.
func (d *DriverAPI) Stored(id string) (int, domain.Position) {
	n := storedPositions(d.ps)
	d.ps.mu.Lock()
	defer d.ps.mu.Unlock()
	if p := d.ps.positions[id]; p != nil {
		return n, *p
	}
	return n, domain.Position{}
}

// Change does what position-manager would to a position.
func (d *DriverAPI) Change(id string, change func(*domain.Position)) {
	d.ps.mu.Lock()
	defer d.ps.mu.Unlock()
	change(d.ps.positions[id])
}

// SpreadBooks puts quotes in the store at which the exit spread is 0.50%.
func (d *DriverAPI) SpreadBooks() { spreadBooks(d.h.store.(*mockStore), 0) }

// NewDriverPnLAPI is an API with the closed position "pos-1", its fills and the
// venues' ledger rows, which agree.
func NewDriverPnLAPI(t *testing.T) *DriverAPI {
	t.Helper()
	h, ledger := ledgerHandler(t)
	_, _, pnls := pnlHandler(t)
	WithPnLStore(pnls)(h)
	return serveDriverAPI(t, &DriverAPI{h: h, pnls: pnls, ledger: ledger})
}

// LoseAFill makes the P&L incomplete.
func (d *DriverAPI) LoseAFill() { d.pnls.fills = d.pnls.fills[:len(d.pnls.fills)-1] }

// ChargeMore makes the ledger differ from the P&L.
func (d *DriverAPI) ChargeMore() {
	d.ledger.entries[1].Fee, d.ledger.entries[1].Change = dec("-0.9"), dec("-0.9")
}

// MoveEquity gives an account a change of equity yesterday that nothing in the
// ledger explains.
func (d *DriverAPI) MoveEquity() {
	yesterday := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	snapshot := func(at time.Time, total string) domain.EquitySnapshot {
		return domain.EquitySnapshot{
			UserID: "test-user-id", CredentialID: "cred-long", ExchangeID: "bybit", TakenAt: at, Currency: "USDT",
			Total: dec(total), Reason: domain.EquityReasonPeriodic,
		}
	}
	d.ledger.snapshots = []domain.EquitySnapshot{
		snapshot(yesterday.Add(time.Hour), "5000"), snapshot(yesterday.Add(23*time.Hour), "5100"),
	}
	d.ledger.coverage = append(d.ledger.coverage, domain.LedgerCoverage{
		UserID: "test-user-id", CredentialID: "cred-long", ExchangeID: "bybit",
		From: yesterday, To: yesterday.Add(48 * time.Hour),
	})
}
