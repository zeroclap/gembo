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
	SetKillSwitch(ctx context.Context, halted bool, reason string) error
	AddRealizedPnL(ctx context.Context, r domain.RealizedPnL) error
	RealizedPnLSince(ctx context.Context, since time.Time) (decimal.Decimal, error)

	SaveOrderGuardSettings(ctx context.Context, settings json.RawMessage) error
	OrderGuardSettings(ctx context.Context) (json.RawMessage, time.Time, error)
}
