package guardusage_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/guardusage"
)

const symbol = "BTC/USDT:USDT"

func d(v string) decimal.Decimal { return decimal.RequireFromString(v) }

type positions []domain.Position

func (p positions) ListPositions(_ context.Context, f domain.PositionFilter) ([]domain.Position, error) {
	var out []domain.Position
	for _, pos := range p {
		if slices.Contains(f.Status, pos.Status) && (f.UserID == "" || f.UserID == pos.UserID) {
			out = append(out, pos)
		}
	}
	return out, nil
}

type prices map[string]domain.Ticker

func (p prices) GetTicker(_ context.Context, exchangeID, s string) (*domain.Ticker, error) {
	t, ok := p[exchangeID+" "+s]
	if !ok {
		return nil, nil
	}
	return &t, nil
}

type realized struct{ since time.Time }

func (r *realized) RealizedPnLSince(_ context.Context, since time.Time) (decimal.Decimal, error) {
	r.since = since
	return d("-3"), nil
}

func position(user, sym string, status domain.PositionStatus, long, short string) domain.Position {
	return domain.Position{
		UserID: user, Symbol: sym, Status: status,
		LongExchangeID: "bybit", ShortExchangeID: "okx",
		LongFilledBaseQty: d(long), ShortFilledBaseQty: d(short),
		LongEntryPrice: d("100"), ShortEntryPrice: d("100"),
	}
}

// The totals are of every user's positions that hold exposure, at the ticker
// price, else at the entry price, and of the fills of today.
func TestCurrent(t *testing.T) {
	unpriced := position("two", "ETH/USDT:USDT", domain.PositionStatusOpen, "1", "0")
	unpriced.LongEntryPrice = d("0")
	all := positions{
		position("one", symbol, domain.PositionStatusOpen, "0.5", "0.4"),
		position("two", symbol, domain.PositionStatusClosing, "0.1", "0"),
		position("two", symbol, domain.PositionStatusPending, "9", "9"),
		position("two", symbol, domain.PositionStatusClosed, "9", "9"),
		unpriced,
	}
	fills := &realized{}
	now := time.Date(2026, 3, 5, 12, 30, 0, 0, time.UTC)

	u, err := guardusage.Current(context.Background(), fills, all, prices{"bybit " + symbol: {Price: d("110")}}, now)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if u.OpenPositions != 3 || !u.VenueGrossNotional["bybit"].Equal(d("66")) ||
		!u.VenueGrossNotional["okx"].Equal(d("40")) || !u.RealizedPnLToday.Equal(d("-3")) ||
		!slices.Equal(u.Unpriced, []string{"bybit ETH/USDT:USDT"}) {
		t.Errorf("usage %+v", u)
	}
	if want := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC); !fills.since.Equal(want) {
		t.Errorf("realized P&L read since %v, want %v", fills.since, want)
	}
}
