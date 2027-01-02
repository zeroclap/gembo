package adminapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// fakeGuard is what the totals are read from: one position of each of two users,
// 0.5 of the base asset a leg, priced at 100, and a loss of 4 today.
type fakeGuard struct {
	settings json.RawMessage
	at       time.Time
	err      error
}

func (f *fakeGuard) totals() Totals { return Totals{Records: f, Positions: f, Prices: f} }

func (f *fakeGuard) RealizedPnLSince(context.Context, time.Time) (decimal.Decimal, error) {
	return decimal.RequireFromString("-4"), f.err
}

func (f *fakeGuard) OrderGuardSettings(context.Context) (json.RawMessage, time.Time, error) {
	return f.settings, f.at, f.err
}

func (f *fakeGuard) ListPositions(_ context.Context, filter domain.PositionFilter) ([]domain.Position, error) {
	var out []domain.Position
	for _, user := range []string{"user-1", "user-2"} {
		if filter.UserID != "" && filter.UserID != user {
			continue
		}
		half := decimal.RequireFromString("0.5")
		out = append(out, domain.Position{
			UserID: user, Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusOpen,
			LongExchangeID: "bybit", ShortExchangeID: "okx", LongFilledBaseQty: half, ShortFilledBaseQty: half,
		})
	}
	return out, f.err
}

func (f *fakeGuard) GetTicker(context.Context, string, string) (*domain.Ticker, error) {
	return &domain.Ticker{Price: decimal.NewFromInt(100)}, nil
}

// Issue #398: staff read the totals over all users, which no user is shown.
func TestStaffReadTheTotalsOverAllUsers(t *testing.T) {
	w := newWorld(t)

	got := decode[GuardView](t, w.staff(t, "GET", "/v1/order-guard", ""), http.StatusOK)
	if got.Usage.OpenPositions != 2 || !got.Usage.VenueGrossNotional["bybit"].Equal(decimal.NewFromInt(100)) ||
		!got.Usage.VenueGrossNotional["okx"].Equal(decimal.NewFromInt(100)) ||
		!got.Usage.RealizedPnLToday.Equal(decimal.NewFromInt(-4)) {
		t.Errorf("usage = %+v", got.Usage)
	}
	if string(got.Settings) != "null" || got.SettingsAt != nil {
		t.Errorf("settings %s at %v, want none before position-manager has started", got.Settings, got.SettingsAt)
	}

	w.guard.settings, w.guard.at = json.RawMessage(`{"mode":"live"}`), time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	got = decode[GuardView](t, w.staff(t, "GET", "/v1/order-guard", ""), http.StatusOK)
	if string(got.Settings) != `{"mode":"live"}` || got.SettingsAt == nil {
		t.Errorf("settings %s at %v", got.Settings, got.SettingsAt)
	}

	wantError(t, w.call("GET", "/v1/order-guard", "", w.token(t, "user-1")), http.StatusForbidden, "staff_only")
}
