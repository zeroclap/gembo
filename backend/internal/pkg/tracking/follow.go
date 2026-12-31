package tracking

import (
	"context"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// Movements is where the venues' records are read from.
type Movements interface {
	ListMovements(ctx context.Context, userID string, f domain.MovementFilter) ([]domain.Movement, error)
	GetMovement(ctx context.Context, userID, id string) (*domain.Movement, error)
}

// Load reads the movements that following these transfers takes: those from the
// time the oldest open one is looked at, and those their steps name.
func Load(ctx context.Context, records Movements, userID string, transfers []domain.Transfer, now time.Time) ([]domain.Movement, error) {
	from := now
	var named []string
	for _, t := range transfers {
		if !followed(t, now) {
			continue
		}
		if t.CreatedAt.Before(from) {
			from = t.CreatedAt
		}
		for _, s := range t.Steps {
			named = append(named, s.MovementIDs...)
		}
	}
	movements, err := records.ListMovements(ctx, userID, domain.MovementFilter{From: from.Add(-Lookback - clockSkew)})
	if err != nil {
		return nil, fmt.Errorf("read the movements of transfers: %w", err)
	}
	have := map[string]bool{}
	for _, m := range movements {
		have[m.ID] = true
	}
	for _, id := range named {
		if have[id] {
			continue
		}
		m, err := records.GetMovement(ctx, userID, id)
		if err != nil {
			return nil, fmt.Errorf("read the movements of transfers: %w", err)
		}
		if m != nil {
			movements, have[id] = append(movements, *m), true
		}
	}
	return movements, nil
}

// sentFollowed is how long after a move Gembo sent its records are looked for.
const sentFollowed = 24 * time.Hour

// followed says whether there is anything to look for of a transfer: it is open,
// or Gembo sent it lately, whose records the venue may list after it arrived.
func followed(t domain.Transfer, now time.Time) bool {
	return t.Status.Open() || t.Send != nil && now.Sub(t.CreatedAt) < sentFollowed
}

// Follow brings the user's open transfers up to what is stored of their
// accounts. It is safe to run from two processes at once.
func Follow(ctx context.Context, transfers store.TransferStore, records Movements, userID string, now time.Time) error {
	all, err := transfers.ListTransfers(ctx, userID)
	if err != nil {
		return fmt.Errorf("follow transfers: %w", err)
	}
	open := false
	for _, t := range all {
		open = open || followed(t, now)
	}
	if !open {
		return nil
	}
	// Read before the user's lock is taken, which holds a connection of its own.
	movements, err := Load(ctx, records, userID, all, now)
	if err != nil {
		return err
	}
	if _, err := transfers.ChangeTransfers(ctx, userID, func(all []domain.Transfer) ([]domain.Transfer, error) {
		return Advance(all, movements, now), nil
	}); err != nil {
		return fmt.Errorf("follow transfers: %w", err)
	}
	return nil
}
