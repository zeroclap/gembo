package store

import (
	"context"
	"errors"

	"github.com/zeroclap/gembo/internal/domain"
)

// ErrNotHalted is that the platform is not halted, so there is no halt to change.
var ErrNotHalted = errors.New("trading is not halted")

// PlatformHaltStore is the halt of the whole platform, which staff start, change
// and end through the admin API (issue #398). The order guard's kill switch is
// what holds orders back, and each of these keeps it and the halt's record in
// one transaction. Implemented by PostgreSQL.
type PlatformHaltStore interface {
	// CurrentHalt is the halt that holds, nil while trading is on.
	CurrentHalt(ctx context.Context) (*domain.PlatformHalt, error)
	// StartHalt halts, and tells every user. While trading is halted already it
	// changes nothing and returns the halt that holds, with started false.
	// byUserID is empty for the order guard's own.
	StartHalt(ctx context.Context, h domain.NewHalt, byUserID string) (halt domain.PlatformHalt, started bool, err error)
	// ChangeHalt changes the halt that holds, or returns ErrNotHalted.
	ChangeHalt(ctx context.Context, c domain.HaltChange, byUserID string) (domain.PlatformHalt, error)
	// EndHalt resumes, and tells every user. It returns the halt that ended, nil
	// when trading was not halted.
	EndHalt(ctx context.Context, byUserID string) (*domain.PlatformHalt, error)
	// Halts are the halts, the latest first, at most limit of them.
	Halts(ctx context.Context, limit int) ([]domain.PlatformHalt, error)
	// AllWaitingOpens counts what of all users can open once trading resumes:
	// what waits of those who have not paused their own.
	AllWaitingOpens(ctx context.Context) (domain.WaitingOpens, error)
}
