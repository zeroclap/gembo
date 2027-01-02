package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// OrderGuardStore keeps the state of the order guard (issue #66). Implemented by
// PostgreSQL.
type OrderGuardStore interface {
	KillSwitch(ctx context.Context) (domain.KillSwitch, error)
	// CurrentHalt is the halt that holds, nil while trading is on. The trading
	// API tells its users its HaltNotice and nothing else of it (issue #398).
	CurrentHalt(ctx context.Context) (*domain.PlatformHalt, error)
	// HaltByGuard halts the platform for the order guard's own reason. detail
	// is what it found, which staff alone are shown. While trading is halted
	// already it changes nothing. Staff halt and resume through
	// PlatformHaltStore.
	HaltByGuard(ctx context.Context, detail string) error
	AddRealizedPnL(ctx context.Context, r domain.RealizedPnL) error
	RealizedPnLSince(ctx context.Context, since time.Time) (decimal.Decimal, error)

	// WaitingOpens counts what of the user's can open by itself, once nothing
	// holds it: what a halt keeps waiting (issue #398).
	WaitingOpens(ctx context.Context, userID string) (domain.WaitingOpens, error)

	SaveOrderGuardSettings(ctx context.Context, settings json.RawMessage) error
	OrderGuardSettings(ctx context.Context) (json.RawMessage, time.Time, error)
}
