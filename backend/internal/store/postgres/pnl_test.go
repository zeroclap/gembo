package postgres_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestFillsAndPnL(t *testing.T) {
	ctx := context.Background()
	ps, err := pgstore.New(ctx, startuptest.Database(t))
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	if err := ps.RunMigrations(); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dec := decimal.RequireFromString

	user := &domain.User{Email: "fills@example.test", PasswordHash: "unused"}
	must(ps.CreateUser(ctx, user))
	other := &domain.User{Email: "other@example.test", PasswordHash: "unused"}
	must(ps.CreateUser(ctx, other))
	credential := func(venue string) string {
		t.Helper()
		c := &domain.ExchangeCredential{
			UserID: user.ID, ExchangeID: venue, Title: venue,
			APIKey: "test-key", APISecret: "test-secret",
		}
		must(ps.CreateExchangeCredential(ctx, c))
		return c.ID
	}
	p := &domain.Position{
		UserID: user.ID, Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusOpen,
		SizeType: domain.SizeTypeQuantity, RequestedSize: decimal.NewFromInt(1),
		ArbitrageType:  domain.ArbitrageTypeFunding,
		LongExchangeID: "bybit", LongCredentialID: credential("bybit"),
		ShortExchangeID: "okx", ShortCredentialID: credential("okx"),
		Snapshot: json.RawMessage(`{}`),
	}
	must(createPosition(ctx, ps, p))

	needing := func() []domain.PositionRef {
		t.Helper()
		refs, err := ps.PositionsNeedingPnL(ctx, time.Now().Add(-time.Hour))
		must(err)
		return refs
	}
	if got := needing(); len(got) != 0 {
		t.Fatalf("a position with no order needs P&L: %v", got)
	}
	o := &domain.ExchangeOrder{
		UserID: user.ID, PositionID: p.ID, ExchangeID: "bybit", ExchangeOrderID: "venue-order-1", Symbol: p.Symbol,
		Side: domain.OrderSideBuy, Leg: "long", Action: "open", Status: "closed",
	}
	must(ps.CreateOrder(ctx, o))
	ref := domain.PositionRef{UserID: user.ID, PositionID: p.ID}
	if got := needing(); !slices.Equal(got, []domain.PositionRef{ref}) {
		t.Fatalf("needing = %v, want %v", got, ref)
	}

	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	fill := domain.Fill{
		UserID: user.ID, PositionID: p.ID, OrderID: o.ID, ExchangeID: "bybit", ExchangeOrderID: "venue-order-1",
		TradeID: "trade-1", Symbol: p.Symbol, Side: domain.OrderSideBuy, Leg: "long", Action: "open",
		Price: dec("95000.5"), Qty: dec("0.001"), ContractSize: dec("1"),
		FeeCost: dec("0.00001234"), FeeCurrency: "BNB", Liquidity: "taker",
		FilledAt: at, Raw: json.RawMessage(`{"execId": "trade-1"}`),
	}
	must(ps.SaveFill(ctx, &fill))
	// Read again with other figures and a fee price: only the price is added.
	again := fill
	again.Price, again.FeePrice, again.FeePriceSource = dec("1"), dec("600.25"), "bybit BNB/USDT:USDT"
	must(ps.SaveFill(ctx, &again))
	again.FeePrice = dec("1")
	must(ps.SaveFill(ctx, &again))
	// A close made at the venue has no order of Gembo's.
	venueClose := fill
	venueClose.OrderID, venueClose.TradeID, venueClose.Action = "", "trade-2", "close"
	venueClose.FeeCost, venueClose.Raw, venueClose.FilledAt = dec("-0.5"), nil, at.Add(time.Minute)
	must(ps.SaveFill(ctx, &venueClose))

	fills, err := ps.ListFills(ctx, user.ID, p.ID)
	must(err)
	if len(fills) != 2 {
		t.Fatalf("stored %d fills, want 2", len(fills))
	}
	got := fills[0]
	if !got.Price.Equal(dec("95000.5")) || !got.Qty.Equal(dec("0.001")) || !got.FeeCost.Equal(dec("0.00001234")) ||
		!got.FeePrice.Equal(dec("600.25")) || got.OrderID != o.ID || got.Liquidity != "taker" ||
		!got.FilledAt.Equal(at) || len(got.Raw) == 0 || got.ID == "" {
		t.Errorf("first fill = %+v", got)
	}
	if fills[1].OrderID != "" || !fills[1].FeeCost.Equal(dec("-0.5")) || !fills[1].FeePrice.IsZero() {
		t.Errorf("venue close = %+v", fills[1])
	}
	if theirs, err := ps.ListFills(ctx, other.ID, p.ID); err != nil || len(theirs) != 0 {
		t.Errorf("another user reads %d fills, err %v", len(theirs), err)
	}

	orderIDs, tradeIDs, err := ps.ClaimedTrades(ctx, user.ID, "bybit", p.Symbol)
	must(err)
	if len(orderIDs) != 1 || !orderIDs["venue-order-1"] || len(tradeIDs) != 2 || !tradeIDs["trade-2"] {
		t.Errorf("claimed orders %v trades %v", orderIDs, tradeIDs)
	}

	report := domain.PositionPnL{
		PositionID: p.ID, Status: p.Status, Currency: "USDT", Net: dec("-1.5"), ComputedAt: at,
		Issues:  []string{"something is missing"},
		Entries: []domain.PnLEntry{{At: at, ExchangeID: "bybit", Leg: "long", Kind: domain.PnLKindFee, Amount: dec("-1.5")}},
	}
	must(ps.SavePositionPnL(ctx, user.ID, &report))
	if got := needing(); len(got) != 1 {
		t.Errorf("an incomplete P&L needs another look: %v", got)
	}
	report.Complete, report.Issues, report.Net, report.ComputedAt = true, nil, dec("2"), at.Add(time.Hour)
	must(ps.SavePositionPnL(ctx, user.ID, &report))
	if got := needing(); len(got) != 0 {
		t.Errorf("needing after a complete P&L = %v", got)
	}
	// One computed earlier, arriving late, does not replace it.
	stale := report
	stale.Net, stale.ComputedAt = dec("9"), at
	must(ps.SavePositionPnL(ctx, user.ID, &stale))

	reports, err := ps.ListPositionPnL(ctx, user.ID)
	must(err)
	if len(reports) != 1 || !reports[0].Net.Equal(dec("2")) || !reports[0].Complete || len(reports[0].Entries) != 1 {
		t.Errorf("reports = %+v", reports)
	}
	if theirs, err := ps.ListPositionPnL(ctx, other.ID); err != nil || len(theirs) != 0 {
		t.Errorf("another user reads %d reports, err %v", len(theirs), err)
	}

	// A position that moved on since its P&L was computed needs it again.
	p.Status = domain.PositionStatusClosed
	must(ps.UpdatePosition(ctx, p))
	if got := needing(); len(got) != 1 {
		t.Errorf("needing after the close = %v", got)
	}
}
