package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// ordersFixture is a store with a user and a position to hang orders on.
func ordersFixture(t *testing.T) (*pgstore.Store, *domain.Position) {
	t.Helper()
	ps, p, _ := ordersFixtureAt(t)
	return ps, p
}

// ordersFixtureAt is ordersFixture, with the database it is in.
func ordersFixtureAt(t *testing.T) (*pgstore.Store, *domain.Position, string) {
	t.Helper()
	ctx := context.Background()
	db := startuptest.Database(t)
	startuptest.SeedCredential(t, db, false)

	ps, err := pgstore.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ps.Close)
	if err := ps.RunMigrations(); err != nil {
		t.Fatal(err)
	}
	user, err := ps.GetUserByEmail(ctx, "startup@example.test")
	if err != nil || user == nil {
		t.Fatalf("seeded user: %v, %v", user, err)
	}
	creds, err := ps.ListExchangeCredentialsByUserID(ctx, user.ID)
	if err != nil || len(creds) != 1 {
		t.Fatalf("seeded credentials: %v, %v", creds, err)
	}
	// A position's two legs sit on different credentials.
	short := &domain.ExchangeCredential{
		UserID: user.ID, ExchangeID: "okx", Title: "short leg",
		APIKey: "test-key", APISecret: "test-secret", Passphrase: "test-passphrase",
	}
	if err := ps.CreateExchangeCredential(ctx, short); err != nil {
		t.Fatal(err)
	}
	p := &domain.Position{
		UserID: user.ID, Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusOpening,
		SizeType: "contracts", RequestedSize: decimal.NewFromInt(1), ArbitrageType: "funding",
		Leverage: 1, StepsTotal: 1,
		LongExchangeID: "gate", LongCredentialID: creds[0].ID,
		ShortExchangeID: "okx", ShortCredentialID: short.ID,
		Snapshot: json.RawMessage(`{}`),
	}
	if err := createPosition(ctx, ps, p); err != nil {
		t.Fatal(err)
	}
	return ps, p, db
}

func newOrder(p *domain.Position, clientID string, step int, status string) *domain.ExchangeOrder {
	return &domain.ExchangeOrder{
		UserID: p.UserID, PositionID: p.ID, ExchangeID: "gate", Symbol: p.Symbol,
		Side: domain.OrderSideBuy, Leg: "long", Action: "open",
		RequestedQty: decimal.NewFromInt(1), Status: status,
		ClientOrderID: clientID, Step: step,
	}
}

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestOrderKeepsItsClientOrderID(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)

	o := newOrder(p, "gabc", 3, "pending")
	if err := ps.CreateOrder(ctx, o); err != nil || o.ID == "" {
		t.Fatalf("create: %v, id %q", err, o.ID)
	}

	// What the call returned is written over the record, ID and step kept.
	o.ExchangeOrderID = "venue-1"
	o.FilledQty = decimal.NewFromInt(1)
	o.AveragePrice = decimal.NewFromInt(95000)
	o.FeeCost = decimal.RequireFromString("0.05")
	o.Status = "closed"
	o.RawResponse = json.RawMessage(`{"id":"venue-1"}`)
	if err := ps.UpdateOrder(ctx, o); err != nil {
		t.Fatal(err)
	}

	orders, err := ps.ListOrdersByPosition(ctx, p.UserID, p.ID)
	if err != nil || len(orders) != 1 {
		t.Fatalf("list: %v, %v", orders, err)
	}
	got := orders[0]
	if got.ClientOrderID != "gabc" || got.Step != 3 || got.ExchangeOrderID != "venue-1" || got.Status != "closed" ||
		!got.FilledQty.Equal(decimal.NewFromInt(1)) || !got.AveragePrice.Equal(decimal.NewFromInt(95000)) ||
		!got.FeeCost.Equal(decimal.RequireFromString("0.05")) {
		t.Errorf("got %+v", got)
	}
	var raw map[string]string
	if err := json.Unmarshal(got.RawResponse, &raw); err != nil || raw["id"] != "venue-1" {
		t.Errorf("raw response %s, %v", got.RawResponse, err)
	}
}

// An order from before client order IDs has neither, and still reads.
func TestOrderWithNoClientOrderID(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)

	if err := ps.CreateOrder(ctx, newOrder(p, "", 0, "closed")); err != nil {
		t.Fatal(err)
	}
	// Two of them: NULL is not an ID, and must not collide with itself.
	if err := ps.CreateOrder(ctx, newOrder(p, "", 0, "closed")); err != nil {
		t.Fatalf("a second order with no client order ID: %v", err)
	}
	orders, err := ps.ListOrdersByPosition(ctx, p.UserID, p.ID)
	if err != nil || len(orders) != 2 || orders[0].ClientOrderID != "" || orders[0].Step != 0 {
		t.Fatalf("got %+v, %v", orders, err)
	}
	if un, err := ps.ListUnresolvedOrders(ctx); err != nil || len(un) != 0 {
		t.Fatalf("unresolved: %+v, %v; an order that cannot be asked for is not listed", un, err)
	}
}

// Two senders racing for the same step cannot both have a record of it: the
// second insert is refused, and it is the second that must not send.
func TestOrderClientOrderIDIsUniquePerVenue(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)

	if err := ps.CreateOrder(ctx, newOrder(p, "gsame", 1, "pending")); err != nil {
		t.Fatal(err)
	}
	err := ps.CreateOrder(ctx, newOrder(p, "gsame", 1, "pending"))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("same ID on the same venue: got %v, want a unique violation", err)
	}

	// Another venue has its own IDs.
	other := newOrder(p, "gsame", 1, "pending")
	other.ExchangeID = "okx"
	if err := ps.CreateOrder(ctx, other); err != nil {
		t.Fatalf("same ID on another venue: %v", err)
	}
}

// Startup reads the orders whose result is not known, and only those.
func TestListUnresolvedOrders(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)

	for i, status := range []string{"pending", "submitted", "unknown", "open", "closed", "filled", "canceled", "failed", "rejected"} {
		if err := ps.CreateOrder(ctx, newOrder(p, "g"+status, i+1, status)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ps.ListUnresolvedOrders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var statuses []string
	for _, o := range got {
		statuses = append(statuses, o.Status)
		if o.ClientOrderID != "g"+o.Status {
			t.Errorf("order %+v lost its client order ID", o)
		}
	}
	want := []string{"pending", "submitted", "unknown", "open"}
	if len(statuses) != len(want) {
		t.Fatalf("got %v, want %v", statuses, want)
	}
	for i := range want {
		if statuses[i] != want[i] {
			t.Fatalf("got %v, want %v, oldest first", statuses, want)
		}
	}
}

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
	must(createPosition(ctx, ps, p))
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

// The max impact of an open and what the books said of it (issue #177): the
// limit and the exit impact on the position, the quoted and predicted prices on
// the order. What no book was read for stays null, not zero.
func TestMaxImpactAndPredictionAreKept(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)

	got, err := ps.GetPosition(ctx, p.UserID, p.ID)
	if err != nil || !got.MaxImpactPct.IsZero() || got.LongExitImpactPct.Valid || got.ShortExitImpactPct.Valid {
		t.Fatalf("a position with no limit: %+v, %v", got, err)
	}
	got.LongExitImpactPct = decimal.NewNullDecimal(decimal.RequireFromString("0.012"))
	if err := ps.UpdatePosition(ctx, got); err != nil {
		t.Fatal(err)
	}
	got, err = ps.GetPosition(ctx, p.UserID, p.ID)
	if err != nil || !got.LongExitImpactPct.Valid || !got.LongExitImpactPct.Decimal.Equal(decimal.RequireFromString("0.012")) ||
		got.ShortExitImpactPct.Valid {
		t.Errorf("exit impact %+v and %+v, %v", got.LongExitImpactPct, got.ShortExitImpactPct, err)
	}

	limited := *p
	limited.MaxImpactPct = decimal.RequireFromString("0.5")
	if err := createPosition(ctx, ps, &limited); err != nil {
		t.Fatal(err)
	}
	if got, err := ps.GetPosition(ctx, p.UserID, limited.ID); err != nil || !got.MaxImpactPct.Equal(limited.MaxImpactPct) {
		t.Errorf("max impact %s, %v", got.MaxImpactPct, err)
	}

	o := newOrder(p, "gpredicted", 1, "pending")
	o.QuotedPrice = decimal.NewNullDecimal(decimal.RequireFromString("95000.5"))
	o.PredictedPrice = decimal.NewNullDecimal(decimal.RequireFromString("95001.25"))
	if err := ps.CreateOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	o.Status = "closed"
	if err := ps.UpdateOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	if err := ps.CreateOrder(ctx, newOrder(p, "gplain", 2, "pending")); err != nil {
		t.Fatal(err)
	}
	orders, err := ps.ListOrdersByPosition(ctx, p.UserID, p.ID)
	if err != nil || len(orders) != 2 {
		t.Fatalf("list: %v, %v", orders, err)
	}
	if !orders[0].QuotedPrice.Valid || !orders[0].QuotedPrice.Decimal.Equal(o.QuotedPrice.Decimal) ||
		!orders[0].PredictedPrice.Valid || !orders[0].PredictedPrice.Decimal.Equal(o.PredictedPrice.Decimal) {
		t.Errorf("prediction %+v, %+v", orders[0].QuotedPrice, orders[0].PredictedPrice)
	}
	if orders[1].QuotedPrice.Valid || orders[1].PredictedPrice.Valid {
		t.Errorf("an order with no book has %+v, %+v", orders[1].QuotedPrice, orders[1].PredictedPrice)
	}
}
