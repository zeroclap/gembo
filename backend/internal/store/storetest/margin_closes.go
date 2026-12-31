package storetest

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// MarginCloses is a store.MarginCloseStore and settings store in memory,
// holding to the rules of the PostgreSQL one. Events receives what is told.
// Held, when set, says whether a position is still open or partly open.
type MarginCloses struct {
	Events func(ctx context.Context, events ...domain.DealEvent) error
	Held   func(userID, positionID string) bool

	mu     sync.Mutex
	optIns map[string]domain.MarginClose
	states map[string]domain.MarginCloseState
}

var (
	_ store.MarginCloseStore         = (*MarginCloses)(nil)
	_ store.MarginCloseSettingsStore = (*MarginCloses)(nil)
)

// ListMarginCloses returns the opt-ins of the held positions.
func (m *MarginCloses) ListMarginCloses(context.Context) ([]domain.MarginClose, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.MarginClose
	for _, id := range slices.Sorted(maps.Keys(m.optIns)) {
		if o := m.optIns[id]; m.Held == nil || m.Held(o.UserID, o.PositionID) {
			out = append(out, o)
		}
	}
	return out, nil
}

// GetMarginClose returns a user's position's opt-in, or nil.
func (m *MarginCloses) GetMarginClose(_ context.Context, userID, positionID string) (*domain.MarginClose, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.optIns[positionID]
	if !ok || o.UserID != userID {
		return nil, nil
	}
	return &o, nil
}

// SetMarginClose switches an opt-in on and forgets what was told. A SetAt that
// is given is kept, so that a test can date one.
func (m *MarginCloses) SetMarginClose(_ context.Context, o *domain.MarginClose) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o.SetAt.IsZero() {
		o.SetAt = time.Now().UTC()
	}
	if m.optIns == nil {
		m.optIns = map[string]domain.MarginClose{}
	}
	m.optIns[o.PositionID] = *o
	m.forget(o.PositionID)
	return nil
}

// DeleteMarginClose switches a position's opt-in off.
func (m *MarginCloses) DeleteMarginClose(_ context.Context, userID, positionID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o, ok := m.optIns[positionID]; !ok || o.UserID != userID {
		return false, nil
	}
	delete(m.optIns, positionID)
	m.forget(positionID)
	return true, nil
}

// forget drops what was told of a position. The lock is held.
func (m *MarginCloses) forget(positionID string) {
	for key, s := range m.states {
		if s.PositionID == positionID {
			delete(m.states, key)
		}
	}
}

// ListMarginCloseStates returns what is kept of the legs of these positions.
func (m *MarginCloses) ListMarginCloseStates(_ context.Context, positionIDs []string) ([]domain.MarginCloseState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.MarginCloseState
	for _, key := range slices.Sorted(maps.Keys(m.states)) {
		if s := m.states[key]; slices.Contains(positionIDs, s.PositionID) {
			s.Told = slices.Clone(s.Told)
			out = append(out, s)
		}
	}
	return out, nil
}

// SaveMarginCloseState keeps s while the position's opt-in is there, and passes
// events on.
func (m *MarginCloses) SaveMarginCloseState(ctx context.Context, s domain.MarginCloseState,
	events ...domain.DealEvent) error {
	m.mu.Lock()
	o, ok := m.optIns[s.PositionID]
	if ok {
		if m.states == nil {
			m.states = map[string]domain.MarginCloseState{}
		}
		s.UserID, s.Told = o.UserID, slices.Clone(s.Told)
		m.states[s.PositionID+"|"+strings.ToLower(s.Leg)] = s
	}
	m.mu.Unlock()
	if !ok || m.Events == nil || len(events) == 0 {
		return nil
	}
	return m.Events(ctx, events...)
}
