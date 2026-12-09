package positionmanager

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestHandleFundingPaymentEvent_InsertsAndUpdatesPositionFundingPnL(t *testing.T) {
	ps := newMockPositionStore()
	now := time.Now().UTC()

	p := &domain.Position{
		ID:                "pos-funding-event-1",
		UserID:            "test-user-id",
		Symbol:            "ENJ/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongExchangeID:    "okx",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "bybit",
		ShortCredentialID: "cred-short",
		CreatedAt:         now.Add(-8 * time.Hour),
	}
	ps.positions[p.ID] = p

	tr := newTestTrader(ps, &mockTradingExchange{id: "okx"}, &mockTradingExchange{id: "bybit"})

	event := &domain.ExchangeFundingPaymentEvent{
		UserID:     p.UserID,
		ExchangeID: "okx",
		PaymentID:  "okx-bill-1",
		Symbol:     p.Symbol,
		Amount:     decimal.RequireFromString("0.0075"),
		Timestamp:  now,
	}

	if err := tr.handleFundingPaymentEvent(context.Background(), event); err != nil {
		t.Fatalf("handleFundingPaymentEvent error: %v", err)
	}

	payments, err := ps.ListFundingPayments(context.Background(), p.UserID, p.ID)
	if err != nil {
		t.Fatalf("list funding payments: %v", err)
	}
	if len(payments) != 1 {
		t.Fatalf("expected 1 payment, got %d", len(payments))
	}
	if payments[0].ExternalID != "okx-bill-1" {
		t.Fatalf("expected external id to be persisted, got %q", payments[0].ExternalID)
	}

	updated, err := ps.GetPosition(context.Background(), p.UserID, p.ID)
	if err != nil {
		t.Fatalf("get position: %v", err)
	}
	if updated == nil {
		t.Fatal("expected updated position")
	}
	if !updated.TotalFundingPnL.Equal(decimal.RequireFromString("0.0075")) {
		t.Fatalf("expected total_funding_pnl=0.0075, got %s", updated.TotalFundingPnL)
	}
}

func TestHandleFundingPaymentEvent_DeduplicatesByExternalID(t *testing.T) {
	ps := newMockPositionStore()
	now := time.Now().UTC()

	p := &domain.Position{
		ID:                "pos-funding-event-2",
		UserID:            "test-user-id",
		Symbol:            "ENJ/USDT:USDT",
		Status:            domain.PositionStatusOpen,
		LongExchangeID:    "okx",
		LongCredentialID:  "cred-long",
		ShortExchangeID:   "bybit",
		ShortCredentialID: "cred-short",
		CreatedAt:         now.Add(-8 * time.Hour),
	}
	ps.positions[p.ID] = p

	tr := newTestTrader(ps, &mockTradingExchange{id: "okx"}, &mockTradingExchange{id: "bybit"})

	event := &domain.ExchangeFundingPaymentEvent{
		UserID:     p.UserID,
		ExchangeID: "okx",
		PaymentID:  "okx-bill-dup",
		Symbol:     p.Symbol,
		Amount:     decimal.RequireFromString("0.0100"),
		Timestamp:  now,
	}

	if err := tr.handleFundingPaymentEvent(context.Background(), event); err != nil {
		t.Fatalf("first handleFundingPaymentEvent error: %v", err)
	}
	if err := tr.handleFundingPaymentEvent(context.Background(), event); err != nil {
		t.Fatalf("second handleFundingPaymentEvent error: %v", err)
	}

	payments, err := ps.ListFundingPayments(context.Background(), p.UserID, p.ID)
	if err != nil {
		t.Fatalf("list funding payments: %v", err)
	}
	if len(payments) != 1 {
		t.Fatalf("expected 1 payment after duplicate event, got %d", len(payments))
	}
}

// The collector reads funding history on a timer, so the last payment of a
// position arrives after it was closed.
func TestAFundingPaymentThatArrivesAfterTheClose(t *testing.T) {
	now := time.Now().UTC()
	opened, closed := now.Add(-10*time.Hour), now.Add(-time.Hour)
	for name, tc := range map[string]struct {
		paidAt    time.Time
		paymentID string
		want      int
	}{
		"paid while it was held":               {closed.Add(-time.Minute), "bill-1", 1},
		"dated just after the close":           {closed.Add(2 * time.Second), "bill-2", 1},
		"paid after it was closed":             {closed.Add(time.Minute), "bill-3", 0},
		"paid before it was opened":            {opened.Add(-time.Minute), "bill-4", 0},
		"with no ID to know it by when reread": {closed.Add(-time.Minute), "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			ps := newMockPositionStore()
			p := newOpenPosition()
			p.Status, p.OpenedAt, p.ClosedAt = domain.PositionStatusClosed, &opened, &closed
			ps.positions[p.ID] = p
			tr := newTestTrader(ps)

			event := &domain.ExchangeFundingPaymentEvent{
				UserID: p.UserID, ExchangeID: "bybit", PaymentID: tc.paymentID,
				Symbol: p.Symbol, Amount: dec("-0.25"), Timestamp: tc.paidAt,
			}
			if err := tr.handleFundingPaymentEvent(context.Background(), event); err != nil {
				t.Fatal(err)
			}
			if got := len(ps.funding[p.ID]); got != tc.want {
				t.Fatalf("recorded %d payments, want %d", got, tc.want)
			}
			want := decimal.Zero
			if tc.want == 1 {
				want = dec("-0.25")
			}
			if got := ps.positions[p.ID].TotalFundingPnL; !got.Equal(want) {
				t.Errorf("total funding = %s, want %s", got, want)
			}
		})
	}
}

// One venue payment is one position's: the newest that held the venue then.
func TestAFundingPaymentGoesToOnePosition(t *testing.T) {
	now := time.Now().UTC()
	ps := newMockPositionStore()
	add := func(id string, status domain.PositionStatus, created time.Time, closed *time.Time) {
		p := newOpenPosition()
		p.ID, p.Status, p.CreatedAt, p.ClosedAt = id, status, created, closed
		ps.positions[id] = p
	}
	closedAt := now.Add(-time.Hour)
	add("closed-earlier", domain.PositionStatusClosed, now.Add(-20*time.Hour), &closedAt)
	add("open-now", domain.PositionStatusOpen, now.Add(-30*time.Minute), nil)
	add("being-closed", domain.PositionStatusClosing, now.Add(-10*time.Hour), nil)
	tr := newTestTrader(ps)

	pay := func(id string, at time.Time) {
		t.Helper()
		// With no ID nothing but the choice of position keeps it from being
		// counted twice.
		event := &domain.ExchangeFundingPaymentEvent{
			UserID: "test-user-id", ExchangeID: "bybit", PaymentID: id,
			Symbol: "BTC/USDT:USDT", Amount: dec("1"), Timestamp: at,
		}
		if err := tr.handleFundingPaymentEvent(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}

	pay("", now)
	// Paid before the open position existed, while two older ones were held.
	pay("bill-9", now.Add(-2*time.Hour))

	counts := map[string]int{}
	for id, payments := range ps.funding {
		counts[id] = len(payments)
	}
	if len(counts) != 2 || counts["open-now"] != 1 || counts["being-closed"] != 1 {
		t.Errorf("payments by position = %v", counts)
	}
	if !ps.positions["being-closed"].TotalFundingPnL.IsZero() {
		t.Error("a position being closed was rewritten under the executor")
	}
}
