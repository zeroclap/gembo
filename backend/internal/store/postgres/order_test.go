package postgres_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestUpdateOrderStoresWhatTheVenueSaid(t *testing.T) {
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
	user := &domain.User{Email: "orders@example.test", PasswordHash: "unused"}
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
		UserID: user.ID, Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusClosing,
		SizeType: domain.SizeTypeQuantity, RequestedSize: decimal.NewFromInt(1),
		ArbitrageType:  domain.ArbitrageTypeFunding,
		LongExchangeID: "bybit", LongCredentialID: credential("bybit"),
		ShortExchangeID: "okx", ShortCredentialID: credential("okx"),
		Snapshot: json.RawMessage(`{}`),
	}
	must(ps.CreatePosition(ctx, p))
	o := &domain.ExchangeOrder{
		UserID: user.ID, PositionID: p.ID, ExchangeID: "bybit", Symbol: p.Symbol,
		Side: domain.OrderSideSell, Leg: "long", Action: "close", Status: "pending",
	}
	must(ps.CreateOrder(ctx, o))

	dec := decimal.RequireFromString
	o.ExchangeOrderID, o.Status = "venue-1", "closed"
	o.RequestedQty, o.RequestedBaseQty, o.ContractSize = dec("2"), dec("0.2"), dec("0.1")
	o.FilledQty, o.FilledBaseQty = dec("1.5"), dec("0.15")
	o.AveragePrice, o.Cost, o.FeeCost = dec("50000.5"), dec("7500.075"), dec("0.25")
	o.RawResponse = json.RawMessage(`{"id": "venue-1"}`)
	must(ps.UpdateOrder(ctx, o))

	// Another user's update of the same order changes nothing.
	theirs := *o
	theirs.UserID, theirs.Status = other.ID, "canceled"
	must(ps.UpdateOrder(ctx, &theirs))

	got, err := ps.ListOrdersByPosition(ctx, user.ID, p.ID)
	must(err)
	if len(got) != 1 {
		t.Fatalf("%d orders, want 1", len(got))
	}
	g := got[0]
	if g.ExchangeOrderID != "venue-1" || g.Status != "closed" || string(g.RawResponse) != `{"id": "venue-1"}` {
		t.Errorf("order id %q, status %q, raw %s", g.ExchangeOrderID, g.Status, g.RawResponse)
	}
	for name, v := range map[string][2]decimal.Decimal{
		"requested_qty": {g.RequestedQty, o.RequestedQty}, "requested_base_qty": {g.RequestedBaseQty, o.RequestedBaseQty},
		"contract_size": {g.ContractSize, o.ContractSize}, "filled_qty": {g.FilledQty, o.FilledQty},
		"filled_base_qty": {g.FilledBaseQty, o.FilledBaseQty}, "average_price": {g.AveragePrice, o.AveragePrice},
		"cost": {g.Cost, o.Cost}, "fee_cost": {g.FeeCost, o.FeeCost},
	} {
		if !v[0].Equal(v[1]) {
			t.Errorf("%s = %s, want %s", name, v[0], v[1])
		}
	}
}
