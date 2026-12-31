package storetest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// MarginTransfers is a store.MarginTransferStore in memory, holding to the rules
// of the PostgreSQL one. Note and Events, when set, receive what a transfer that
// ends writes beside itself.
type MarginTransfers struct {
	// Note is given the position's error message as it is and returns what it
	// becomes. It is how a fake position store takes the note.
	Note   func(userID, positionID string, change func(current string) string)
	Events func(ctx context.Context, events ...domain.DealEvent) error

	mu   sync.Mutex
	rows []domain.MarginTransfer
}

var _ store.MarginTransferStore = (*MarginTransfers)(nil)

// Add stores a transfer as it is given, with an ID when it has none.
func (m *MarginTransfers) Add(t domain.MarginTransfer) domain.MarginTransfer {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t.ID == "" {
		t.ID = fmt.Sprintf("transfer-%d", len(m.rows)+1)
	}
	m.rows = append(m.rows, t)
	return t
}

// All returns every transfer, in the order they were stored.
func (m *MarginTransfers) All() []domain.MarginTransfer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.rows)
}

func (m *MarginTransfers) CreateMarginTransfer(_ context.Context, t *domain.MarginTransfer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.PositionID == t.PositionID && r.Leg == t.Leg && r.State.InFlight() {
			return store.ErrMarginTransferInFlight
		}
	}
	t.ID = fmt.Sprintf("transfer-%d", len(m.rows)+1)
	t.State, t.RequestedAt = domain.MarginTransferRequested, time.Now().UTC()
	if t.Source == "" {
		t.Source = domain.MarginByOperator
	}
	m.rows = append(m.rows, *t)
	return nil
}

func (m *MarginTransfers) GetMarginTransfer(_ context.Context, userID, id string) (*domain.MarginTransfer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.UserID == userID && r.ID == id {
			return &r, nil
		}
	}
	return nil, nil
}

func (m *MarginTransfers) ListMarginTransfers(_ context.Context, userID, positionID string) ([]domain.MarginTransfer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.MarginTransfer
	for _, r := range slices.Backward(m.rows) {
		if r.UserID == userID && r.PositionID == positionID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *MarginTransfers) ListMarginTransfersInFlight(context.Context) ([]domain.MarginTransfer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.MarginTransfer
	for _, r := range m.rows {
		if r.State.InFlight() {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *MarginTransfers) StartMarginTransfer(_ context.Context, t *domain.MarginTransfer) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.rows, func(r domain.MarginTransfer) bool { return r.ID == t.ID })
	if i < 0 || m.rows[i].State != domain.MarginTransferRequested {
		return false, nil
	}
	t.State = domain.MarginTransferSending
	m.rows[i].State, m.rows[i].SentAt, m.rows[i].Before = t.State, t.SentAt, t.Before
	return true, nil
}

func (m *MarginTransfers) FinishMarginTransfer(ctx context.Context, t *domain.MarginTransfer, events ...domain.DealEvent) (bool, error) {
	m.mu.Lock()
	i := slices.IndexFunc(m.rows, func(r domain.MarginTransfer) bool { return r.ID == t.ID })
	if i < 0 || !m.rows[i].State.InFlight() {
		m.mu.Unlock()
		return false, nil
	}
	r := &m.rows[i]
	r.State, r.Error, r.FinishedAt, r.After = t.State, t.Error, t.FinishedAt, t.After
	m.mu.Unlock()

	if m.Note != nil {
		m.Note(t.UserID, t.PositionID, func(current string) string {
			if note := t.Note(); note != "" {
				return note
			}
			if domain.MarginNoteCleared(current, t.Leg) {
				return ""
			}
			return current
		})
	}
	if m.Events != nil && len(events) > 0 {
		return true, m.Events(ctx, events...)
	}
	return true, nil
}
