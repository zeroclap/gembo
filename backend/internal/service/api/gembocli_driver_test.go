package api_test

// The private e2e drives the gembo binary and reads what it prints (issue #119,
// e2eprivate.GemboCLI). Its own tests use a fake gembo. These run it with the
// built binary against the real handlers, so that a flag, an exit status or a
// field the two disagree on fails here and not in a run with real orders.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/service/api"
)

func driver(a *api.DriverAPI) *e2eprivate.GemboCLI {
	return e2eprivate.NewGemboCLI(a.Binary, a.URL, a.ConfigDir)
}

// What a run does before it can send anything: the API answers, both clients
// sign in, and the keys are stored.
func TestGemboCLIDriverOfTheE2EOnSetUp(t *testing.T) {
	a := api.NewDriverSignInAPI(t)
	g, ctx := driver(a), context.Background()
	direct := e2eprivate.NewHTTPAPI(a.URL)
	creds := []domain.ExchangeCredential{
		{ExchangeID: "bybit", APIKey: "KEY-bybit-0123456789", APISecret: "secret-bybit"},
		{ExchangeID: "binance", APIKey: "KEY-binance-0123456789", APISecret: "secret-binance"},
		{ExchangeID: "okx", APIKey: "KEY-okx-0123456789", APISecret: "secret-okx", Passphrase: "phrase-okx"},
	}
	a.Do(func() {
		if err := g.Health(ctx); err != nil {
			t.Fatalf("health before any sign-in: %v", err)
		}
		var ae *e2eprivate.APIError
		if err := g.SignIn(ctx, api.DriverEmail, "wrong"); !errors.As(err, &ae) || ae.Status != 401 {
			t.Errorf("a wrong password: %v", err)
		}
		if err := e2eprivate.SetUp(ctx, g, direct, api.DriverEmail, api.DriverPassword, creds); err != nil {
			t.Fatalf("set up: %v", err)
		}
		if _, err := g.List(ctx); err != nil {
			t.Errorf("gembo is not signed in: %v", err)
		}
		if _, err := direct.Active(ctx); err != nil {
			t.Errorf("the direct client is not signed in: %v", err)
		}
	})
	stored := a.Credentials()
	if len(stored) != len(creds) {
		t.Fatalf("%d credentials stored, want %d", len(stored), len(creds))
	}
	for i, want := range creds {
		got := stored[i]
		if got.ExchangeID != want.ExchangeID || got.APIKey != want.APIKey || got.APISecret != want.APISecret ||
			got.Passphrase != want.Passphrase || !got.IsDefault {
			t.Errorf("%s was stored as %+v", want.ExchangeID, got)
		}
	}
}

// The markets are picked from what gembo prints.
func TestGemboCLIDriverOfTheE2EOnMarketData(t *testing.T) {
	a := api.NewDriverMarketAPI(t)
	data, ctx := e2eprivate.NewPublicData(driver(a), nil), context.Background()
	a.Do(func() {
		snap, err := data.Snapshot(ctx, []string{"bybit", "okx"})
		if err != nil {
			t.Fatal(err)
		}
		for _, venue := range []string{"bybit", "okx"} {
			v := snap.View(venue, api.DriverSymbol)
			if v == nil {
				t.Fatalf("%s has no %s", venue, api.DriverSymbol)
			}
			// Every field the selection reads.
			m := v.Market
			if m.ExchangeID != venue || m.MarketType != domain.MarketTypePerpetual || m.SettleAsset != "USDT" ||
				m.TradingStatus != domain.TradingStatusTrading || m.AssetClass != domain.AssetClassCrypto ||
				m.BaseAsset != "BTC" || m.BaseID != "BTC" || m.NativeID != "BTCUSDT" || m.ListedAt.IsZero() ||
				m.TakerFee.String() != "0.00055" || m.ContractSize.String() != "0.01" || m.MinAmount.String() != "1" ||
				m.AmountStep.String() != "1" || m.MinCost.String() != "5" || m.MinNotional.String() != "5" {
				t.Errorf("%s market: %+v", venue, m)
			}
			tk := v.Ticker
			if !tk.Usable || tk.Bid.String() != "61000.1" || tk.Ask.String() != "61000.5" || tk.Price.String() != "61000.3" ||
				tk.Volume24h.String() != "1234.5" {
				t.Errorf("%s ticker: %+v", venue, tk)
			}
			if v.Funding == nil || v.Funding.Rate.String() != "0.0001" || v.Funding.IntervalHours != 8 || v.Funding.NextFundingTime.IsZero() {
				t.Errorf("%s funding: %+v", venue, v.Funding)
			}
		}
		var ae *e2eprivate.APIError
		if _, err := data.Snapshot(ctx, []string{"kraken"}); !errors.As(err, &ae) || ae.Status != 404 {
			t.Errorf("a venue the API does not serve: %v", err)
		}
	})
}

func TestGemboCLIDriverOfTheE2EOnPositions(t *testing.T) {
	a := api.NewDriverTradingAPI(t)
	g, ctx := driver(a), context.Background()
	req := e2eprivate.OpenRequest{
		Symbol: api.DriverSymbol, Long: "bybit", Short: "okx",
		Quantity: decimal.RequireFromString("0.5"), Leverage: 2,
	}

	a.Do(func() {
		pf, err := g.Preflight(ctx, req)
		if err != nil || !pf.CanOpen {
			t.Fatalf("preflight: %+v, %v", pf, err)
		}
		// A size under the venue's minimum is an answer, not a failure.
		small := req
		small.Quantity = decimal.RequireFromString("0.0001")
		pf, err = g.Preflight(ctx, small)
		if err != nil || pf.CanOpen || len(pf.Problems) == 0 {
			t.Fatalf("preflight of a size no venue takes: %+v, %v", pf, err)
		}
		_, err = g.Open(ctx, small)
		if err == nil || !strings.Contains(err.Error(), "the preflight refuses it") {
			t.Fatalf("open of a size no venue takes: %v", err)
		}
	})

	var id string
	a.Do(func() {
		p, err := g.Open(ctx, req)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		id = p.ID
		got, err := g.Deal(ctx, p.DealID)
		if err != nil || got.Deal.PositionID != p.ID || len(got.Events) != 1 || got.Events[0].Kind != domain.EventCreated {
			t.Errorf("deal of the open: %+v, %v", got, err)
		}
		if p.Status != domain.PositionStatusPending || p.LongExchangeID != "bybit" || p.ShortExchangeID != "okx" {
			t.Errorf("opened %+v", p)
		}
	})
	if n, p := a.Stored(id); n != 1 || p.LongCredentialID != "cred-long" || p.ShortCredentialID != "cred-short" ||
		!p.RequestedSize.Equal(req.Quantity) || p.Leverage != 2 {
		t.Fatalf("%d stored, %+v", n, p)
	}

	a.Do(func() {
		for _, tc := range []struct {
			statuses []domain.PositionStatus
			want     int
		}{
			{nil, 1},
			{[]domain.PositionStatus{domain.PositionStatusPending, domain.PositionStatusOpen}, 1},
			{[]domain.PositionStatus{domain.PositionStatusOpen}, 0},
		} {
			list, err := g.List(ctx, tc.statuses...)
			if err != nil || len(list) != tc.want {
				t.Errorf("list %v: %d positions, %v; want %d", tc.statuses, len(list), err, tc.want)
			}
		}
		p, orders, err := g.Show(ctx, id)
		if err != nil || p.ID != id || len(orders) != 0 {
			t.Errorf("show: %+v, %v, %v", p, orders, err)
		}
		var ae *e2eprivate.APIError
		if _, _, err := g.Show(ctx, "missing"); !errors.As(err, &ae) || ae.Status != 404 || ae.Code != "not_found" {
			t.Errorf("show a position that does not exist: %v", err)
		}
	})

	a.Change(id, func(p *domain.Position) { p.Status = domain.PositionStatusOpen })
	a.Do(func() {
		if p, err := g.Wait(ctx, id, domain.PositionStatusOpen, time.Minute); err != nil || p.Status != domain.PositionStatusOpen {
			t.Errorf("wait for open: %+v, %v", p, err)
		}
		if err := g.Close(ctx, id); err != nil {
			t.Errorf("close: %v", err)
		}
		// Nothing closes it, so the wait runs out.
		if _, err := g.Wait(ctx, id, domain.PositionStatusClosed, time.Second); err == nil || !strings.Contains(err.Error(), "still closing") {
			t.Errorf("a wait that ran out: %v", err)
		}
	})
	if _, p := a.Stored(id); p.Status != domain.PositionStatusClosing {
		t.Fatalf("status after close = %s", p.Status)
	}

	a.Change(id, func(p *domain.Position) {
		p.Status, p.CloseReason = domain.PositionStatusClosed, domain.CloseReasonNormal
	})
	a.Do(func() {
		p, err := g.Wait(ctx, id, domain.PositionStatusClosed, time.Minute)
		if err != nil || p.CloseReason != domain.CloseReasonNormal {
			t.Errorf("wait for closed: %+v, %v", p, err)
		}
	})

	// A position that is closed will not fail, and the run is told at once.
	a.Do(func() {
		if _, err := g.Wait(ctx, id, domain.PositionStatusFailed, time.Minute); err == nil || !strings.Contains(err.Error(), "will not fail") {
			t.Errorf("wait for a closed position to fail: %v", err)
		}
	})

	a.Change(id, func(p *domain.Position) {
		p.Status, p.ErrorMessage = domain.PositionStatusFailed, "order guard refused (dry_run)"
	})
	a.Do(func() {
		_, err := g.Wait(ctx, id, domain.PositionStatusOpen, time.Minute)
		if err == nil || !strings.Contains(err.Error(), "is not open") || !strings.Contains(err.Error(), "dry_run") {
			t.Errorf("wait for a position that failed: %v", err)
		}
		p, err := g.Wait(ctx, id, domain.PositionStatusFailed, time.Minute)
		if err != nil || p.Status != domain.PositionStatusFailed || !strings.Contains(p.ErrorMessage, "dry_run") {
			t.Errorf("wait for a refusal: %+v, %v", p, err)
		}
		if paid, err := g.Funding(ctx, id); err != nil || len(paid) != 0 {
			t.Errorf("funding with none paid: %v, %v", paid, err)
		}
	})

	a.PayFunding(id, "long", "-0.1")
	a.PayFunding(id, "short", "0.25")
	a.Do(func() {
		paid, err := g.Funding(ctx, id)
		if err != nil || len(paid) != 2 || paid[0].Leg != "long" || paid[0].Payment.String() != "-0.1" || paid[1].Payment.String() != "0.25" {
			t.Errorf("funding: %+v, %v", paid, err)
		}
		// An ID that is no position is an error, not a position with no payments.
		var ae *e2eprivate.APIError
		if _, err := g.Funding(ctx, "missing"); !errors.As(err, &ae) || ae.Status != 404 {
			t.Errorf("the funding of a position that does not exist: %v", err)
		}
	})
}

func TestGemboCLIDriverOfTheE2EOnTheOrderGuard(t *testing.T) {
	a := api.NewDriverTradingAPI(t)
	g, ctx := driver(a), context.Background()
	req := e2eprivate.OpenRequest{
		Symbol: api.DriverSymbol, Long: "bybit", Short: "okx",
		Quantity: decimal.RequireFromString("0.5"), Leverage: 2,
	}
	a.Do(func() {
		v, err := g.Guard(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !v.Published || !v.Listening || v.Mode != "live" || v.Halted || !v.AutoClose || !v.Rebalance ||
			!v.SpreadMonitor || !v.Reconcile || !v.ArmedEntry || !v.MaxOrderNotional.Equal(decimal.NewFromInt(100000)) {
			t.Errorf("guard: %+v", v)
		}
		if err := g.Halt(ctx, "e2e-private"); err != nil {
			t.Fatalf("halt: %v", err)
		}
		if v, err := g.Guard(ctx); err != nil || !v.Halted {
			t.Errorf("guard after halt: %+v, %v", v, err)
		}
		// The negative suite looks for these words.
		if _, err := g.Open(ctx, req); err == nil || !strings.Contains(err.Error(), "kill switch is ON") {
			t.Errorf("open under the kill switch: %v", err)
		}
	})
	if n, _ := a.Stored(""); n != 0 {
		t.Fatalf("%d positions stored under the kill switch", n)
	}
	a.Do(func() {
		if err := g.Resume(ctx); err != nil {
			t.Fatalf("resume: %v", err)
		}
		if v, err := g.Guard(ctx); err != nil || v.Halted {
			t.Errorf("guard after resume: %+v, %v", v, err)
		}
	})
}

// What the armed suite does: reads the direction of the opportunity, arms, reads
// the deal and cancels it (issue #216).
func TestGemboCLIDriverOfTheE2EOnArmedDeals(t *testing.T) {
	a := api.NewDriverTradingAPI(t)
	a.ListFunding()
	g, ctx := driver(a), context.Background()
	req := e2eprivate.ArmRequest{
		OpenRequest: e2eprivate.OpenRequest{
			Symbol: api.DriverSymbol, Long: "bybit", Short: "okx",
			Quantity: decimal.RequireFromString("0.5"), Leverage: 2, MaxImpact: decimal.RequireFromString("1"),
		},
		MinNetAPR: decimal.RequireFromString("-1000000"), ExpiresIn: 5 * time.Minute,
	}
	a.Do(func() {
		rows, err := g.FundingOpportunities(ctx)
		if err != nil || len(rows) != 1 {
			t.Fatalf("opportunities: %+v, %v", rows, err)
		}
		if long, short := rows[0].Direction(); long != "bybit" || short != "okx" || rows[0].Symbol != api.DriverSymbol {
			t.Errorf("listed %s long %s short %s", rows[0].Symbol, long, short)
		}

		d, err := g.Arm(ctx, req)
		if err != nil || d.State != domain.DealStateArmed || d.ExpiresAt == nil {
			t.Fatalf("arm: %+v, %v", d, err)
		}
		got, err := g.Deal(ctx, d.ID)
		if err != nil || got.Deal.State != domain.DealStateArmed || got.Deal.PositionID != "" ||
			len(got.Events) != 1 || got.Events[0].Kind != domain.EventArmed {
			t.Errorf("armed deal: %+v, %v", got, err)
		}
		if err := g.CancelDeal(ctx, d.ID); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		var ae *e2eprivate.APIError
		if err := g.CancelDeal(ctx, d.ID); !errors.As(err, &ae) || ae.Code != "invalid_status" {
			t.Errorf("a second cancel: %v", err)
		}
	})
	if n, _ := a.Stored(""); n != 0 {
		t.Errorf("%d positions stored", n)
	}
}

func TestGemboCLIDriverOfTheE2EOnSpreadLimits(t *testing.T) {
	a := api.NewDriverTradingAPI(t)
	a.SpreadBooks() // the exit spread is 0.50%
	g, ctx := driver(a), context.Background()
	req := e2eprivate.OpenRequest{
		Symbol: api.DriverSymbol, Long: "bybit", Short: "okx",
		Quantity: decimal.RequireFromString("0.5"), Leverage: 2,
		Target: decimal.RequireFromString("0.6"),
	}
	a.Do(func() {
		// The run asks again with new limits when the API says this.
		var ae *e2eprivate.APIError
		if _, err := g.Open(ctx, req); !errors.As(err, &ae) || ae.Code != "spread_threshold_met" || ae.Status != 400 {
			t.Fatalf("a target already met: %v", err)
		}
	})
	req.Target, req.StopLoss, req.MaxHold = decimal.RequireFromString("0.1"), decimal.RequireFromString("2"), 45*time.Second
	var id string
	a.Do(func() {
		p, err := g.Open(ctx, req)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		id = p.ID
	})
	if _, p := a.Stored(id); !p.TargetSpreadPct.Equal(req.Target) || !p.StopLossSpreadPct.Equal(req.StopLoss) || p.MaxHoldDuration != 45 {
		t.Errorf("stored %+v, want the limits", p)
	}
}

// pnl exits 1 for an answer that is not a good one, and the driver takes it as
// the answer.
func TestGemboCLIDriverOfTheE2EOnPnL(t *testing.T) {
	ctx := context.Background()
	t.Run("complete and matching", func(t *testing.T) {
		a := api.NewDriverPnLAPI(t)
		g := driver(a)
		a.Do(func() {
			p, err := g.PnL(ctx, "pos-1")
			if err != nil || !p.Complete || p.Net.String() != "4.6" || p.Long.ExchangeID != "bybit" || !p.Long.Fees.IsPositive() {
				t.Errorf("P&L: %+v, %v", p, err)
			}
			rec, err := g.Reconciliation(ctx, "pos-1")
			if err != nil || rec.Status != domain.ReconcileMatches {
				t.Errorf("reconciliation: %+v, %v", rec, err)
			}
			if _, err := g.Equity(ctx); err != nil {
				t.Errorf("equity: %v", err)
			}
		})
	})
	t.Run("incomplete", func(t *testing.T) {
		a := api.NewDriverPnLAPI(t)
		a.LoseAFill()
		g := driver(a)
		a.Do(func() {
			p, err := g.PnL(ctx, "pos-1")
			if err != nil || p.Complete || len(p.Issues) == 0 {
				t.Errorf("P&L: %+v, %v", p, err)
			}
		})
	})
	t.Run("a ledger that differs", func(t *testing.T) {
		a := api.NewDriverPnLAPI(t)
		a.ChargeMore()
		g := driver(a)
		a.Do(func() {
			rec, err := g.Reconciliation(ctx, "pos-1")
			if err != nil || rec.Status != domain.ReconcileDiffers {
				t.Errorf("reconciliation: %+v, %v", rec, err)
			}
		})
	})
	t.Run("an account that does not add up", func(t *testing.T) {
		a := api.NewDriverPnLAPI(t)
		a.MoveEquity()
		g := driver(a)
		a.Do(func() {
			rec, err := g.Equity(ctx)
			if err != nil || len(rec.Accounts) == 0 || rec.Accounts[0].Status == domain.ReconcileMatches {
				t.Errorf("equity: %+v, %v", rec, err)
			}
		})
	})
}

// The run opens with a max impact and expects one over its limit to be refused
// by gembo, in these words, with nothing stored (issue #177).
func TestGemboCLIDriverOfTheE2EOnMaxImpact(t *testing.T) {
	a := api.NewDriverTradingAPI(t)
	a.ImpactBooks()
	g, ctx := driver(a), context.Background()
	req := e2eprivate.OpenRequest{
		Symbol: api.DriverSymbol, Long: "bybit", Short: "okx",
		Quantity: decimal.RequireFromString("0.5"), Leverage: 2,
		MaxImpact: decimal.RequireFromString("0.0000001"),
	}
	a.Do(func() {
		pf, err := g.Preflight(ctx, req)
		if err != nil || pf.CanOpen || len(pf.Problems) == 0 || !strings.HasPrefix(pf.Problems[0], "depth_limit: ") {
			t.Fatalf("preflight over the limit: %+v, %v", pf, err)
		}
		if _, err := g.Open(ctx, req); err == nil || !strings.Contains(err.Error(), "depth_limit") {
			t.Fatalf("open over the limit: %v", err)
		}
	})
	if n, _ := a.Stored(""); n != 0 {
		t.Fatalf("%d positions stored over the limit", n)
	}

	req.MaxImpact = decimal.RequireFromString("1")
	var id string
	a.Do(func() {
		p, err := g.Open(ctx, req)
		if err != nil {
			t.Fatalf("open within the limit: %v", err)
		}
		id = p.ID
	})
	if _, p := a.Stored(id); !p.MaxImpactPct.Equal(req.MaxImpact) {
		t.Errorf("stored max impact %s, want %s", p.MaxImpactPct, req.MaxImpact)
	}
}
