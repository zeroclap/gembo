package api

// What gembocli_driver_test.go needs of this package. That test is in package
// api_test because the package it tests, internal/e2eprivate, imports this one.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// DriverSymbol is the market DriverAPI can open.
const DriverSymbol = sizedBTC

// The operator of NewDriverSignInAPI.
const (
	DriverEmail    = "operator@example.test"
	DriverPassword = "correct horse battery staple"
	driverUserID   = "operator-1"
)

// DriverAPI is the real handlers, served, with the built CLI to run against them.
type DriverAPI struct {
	Binary, URL string
	// AdminBinary is gembo-admin, and AdminURL the admin API served beside this
	// one, for a driver that halts.
	AdminBinary, AdminURL string
	// ConfigDir is the CLI's config directory, holding a session for the API
	// unless the API was made for signing in.
	ConfigDir string

	h      *Handler
	ps     *mockPositionStore
	pnls   *mockPnLStore
	ledger *mockLedgerStore
}

func serveDriverAPI(t *testing.T, d *DriverAPI) *DriverAPI {
	t.Helper()
	d.Binary, d.AdminBinary = gemboBinary(t), gemboAdminBinary(t)
	d.URL = gemboServer(t, d.h).URL
	d.ConfigDir = t.TempDir()
	// As "gembo auth login" would have left it.
	raw, err := json.Marshal(map[string]any{"version": 1, "sessions": map[string]any{d.URL: map[string]string{"token": testToken()}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.ConfigDir, "sessions.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return d
}

// NewDriverSignInAPI is an API with an operator who has stored no key and is not
// signed in.
func NewDriverSignInAPI(t *testing.T) *DriverAPI {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(DriverPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(newMockPositionStore(), &mockStore{})
	us := h.userStore.(*mockUserStore)
	user := &domain.User{ID: driverUserID, Email: DriverEmail, PasswordHash: string(hash), IsStaff: true}
	us.usersByID[user.ID], us.usersByEmail[user.Email] = user, user
	d := serveDriverAPI(t, &DriverAPI{h: h})
	d.AdminURL, _, _ = serveAdmin(t, h, &fakeGuardStore{})
	d.ConfigDir = t.TempDir()
	return d
}

// Credentials are the keys the operator has stored.
func (d *DriverAPI) Credentials() []domain.ExchangeCredential {
	us := d.h.userStore.(*mockUserStore)
	us.mu.Lock()
	defer us.mu.Unlock()
	return slices.Clone(us.credsByUser[driverUserID])
}

// NewDriverMarketAPI is an API with one contract on bybit and okx: its market, a
// quote made a second ago and its funding rate.
func NewDriverMarketAPI(t *testing.T) *DriverAPI {
	t.Helper()
	now := time.Now().UTC()
	st := &marketDataStore{mockStore: &mockStore{markets: map[string]domain.Market{}, tickers: map[string]domain.Ticker{}}}
	for _, exchange := range []string{"bybit", "okx"} {
		st.markets[marketKey(exchange, sizedBTC)] = domain.Market{
			ExchangeID: exchange, Symbol: sizedBTC, BaseAsset: "BTC", QuoteAsset: "USDT", SettleAsset: "USDT",
			MarketType: domain.MarketTypePerpetual, TradingStatus: domain.TradingStatusTrading,
			AssetClass: domain.AssetClassCrypto, NativeID: "BTCUSDT", BaseID: "BTC", ListedAt: now.AddDate(-1, 0, 0),
			TakerFee: dec("0.00055"), ContractSize: dec("0.01"), MinAmount: dec("1"), AmountStep: dec("1"),
			MinCost: dec("5"), MinNotional: dec("5"), UpdatedAt: now,
		}
		st.tickers[marketKey(exchange, sizedBTC)] = domain.Ticker{
			ExchangeID: exchange, Symbol: sizedBTC, Price: dec("61000.3"), Bid: dec("61000.1"), Ask: dec("61000.5"),
			Volume24h: dec("1234.5"), SourceTime: now.Add(-time.Second), QuoteReceivedAt: now.Add(-time.Second),
		}
		st.fundingRates = append(st.fundingRates, domain.FundingRate{
			ExchangeID: exchange, Symbol: sizedBTC, Rate: dec("0.0001"), IntervalHours: 8,
			NextFundingTime: now.Add(3 * time.Hour).Truncate(time.Second), UpdatedAt: now, FetchedAt: now,
		})
	}
	return serveDriverAPI(t, &DriverAPI{h: marketDataHandler(st)})
}

// PayFunding records a funding payment of a position.
func (d *DriverAPI) PayFunding(id, leg, amount string) {
	d.ps.mu.Lock()
	defer d.ps.mu.Unlock()
	d.ps.funding[id] = append(d.ps.funding[id], domain.FundingPayment{
		UserID: "test-user-id", PositionID: id, Leg: leg, Payment: dec(amount), FundedAt: time.Now().UTC(),
	})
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
		Automatic: config.AutomaticPaths{AutoClose: true, Rebalance: true, SpreadMonitor: true, Reconcile: true, ArmedEntry: true,
			ExitOrder: true},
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
	return serveDriverAPI(t, &DriverAPI{h: h, ps: ps}).addAdmin(t, gs)
}

// DriverTopUpPositionID is the open position of NewDriverTopUpAPI.
const DriverTopUpPositionID = "p1"

// NewDriverTopUpAPI is an API of automatic margin top-up (issue #377): its guard
// publishes the margin_topup path on with its caps, and it has an open position
// whose long leg is close to liquidation and one transfer made by itself.
func NewDriverTopUpAPI(t *testing.T) *DriverAPI {
	t.Helper()
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	raw, err := json.Marshal(orderguard.Settings{
		Env: "ci", Mode: orderguard.ModeLive,
		Automatic: config.AutomaticPaths{MarginTopUp: true},
		Caps: config.OrderCaps{MarginTopUp: config.MarginTopUpCaps{
			MaxTransfer: dec("1"), MaxLegDay: dec("2"), MaxAccountDay: dec("4"), Reserve: dec("2"),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.SaveOrderGuardSettings(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	p := openPositionFor(ps)
	now := time.Now().UTC()
	p.LongMarkPrice, p.LongLiquidationPrice, p.LongMarginReadAt = dec("61000"), dec("55000"), &now
	p.LongCollateral, p.LongMaintenanceMargin, p.LongNotional = dec("3000"), dec("150"), dec("30500")
	transfers := &storetest.MarginTransfers{}
	transfers.Add(domain.MarginTransfer{
		ID: "auto-1", UserID: "test-user-id", PositionID: p.ID, Leg: "long", ExchangeID: "bybit", Coin: "USDT",
		Amount: dec("1"), State: domain.MarginTransferDone, Source: domain.MarginByAutoTopUp, RequestedAt: now,
	})
	h.marginStore, h.marginTopUps = transfers, &storetest.MarginTopUps{Transfers: transfers}
	return serveDriverAPI(t, &DriverAPI{h: h, ps: ps})
}

// NewDriverMarginCloseAPI is an API of closing in time (issue #379): its guard
// publishes the margin_close path on, and it has the open position
// DriverTopUpPositionID whose long leg is close to liquidation.
func NewDriverMarginCloseAPI(t *testing.T) *DriverAPI {
	t.Helper()
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	raw, err := json.Marshal(orderguard.Settings{
		Env: "ci", Mode: orderguard.ModeLive, Automatic: config.AutomaticPaths{MarginClose: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.SaveOrderGuardSettings(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	p := openPositionFor(ps)
	now := time.Now().UTC()
	p.LongMarkPrice, p.LongLiquidationPrice, p.LongMarginReadAt = dec("61000"), dec("55000"), &now
	p.LongCollateral, p.LongMaintenanceMargin, p.LongNotional = dec("3000"), dec("150"), dec("30500")
	h.marginCloses = &storetest.MarginCloses{}
	return serveDriverAPI(t, &DriverAPI{h: h, ps: ps})
}

// DriverWorkPositionID is the open position of NewDriverRulesAPI.
const DriverWorkPositionID = workPositionID

// NewDriverRulesAPI is an API that keeps work orders (issue #362), with one open
// position that exit rules can be given to. Both books and funding rates are
// there, as an arm with rules reads them.
func NewDriverRulesAPI(t *testing.T) *DriverAPI {
	t.Helper()
	f := newWorkFixture(t)
	f.h.guardStore = &fakeGuardStore{}
	f.openWorkPosition(nil)
	return serveDriverAPI(t, &DriverAPI{h: f.h, ps: f.ps})
}

// ListFunding lists a funding opportunity of the pair, long bybit and short okx.
func (d *DriverAPI) ListFunding() {
	d.h.store.(*mockStore).arbitrages = []domain.Arbitrage{
		contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second),
	}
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

// ImpactBooks sets order books around 61000 in which 0.5 BTC fills at the best
// prices, 0.0016 % from the middle.
func (d *DriverAPI) ImpactBooks() {
	bybit, okx := impactBooks()
	WithDepthReaders(map[string]base.DepthReader{"bybit": bybit, "okx": okx})(d.h)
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
