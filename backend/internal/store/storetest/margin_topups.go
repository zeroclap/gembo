package storetest

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// MarginTopUps is a store.MarginTopUpStore and settings store in memory, holding
// to the rules of the PostgreSQL one. Transfers, when set, is what the automatic
// top-ups are summed from, and Events receives what is told. Held, when set,
// says whether a position is still open or partly open.
type MarginTopUps struct {
	Transfers *MarginTransfers
	Events    func(ctx context.Context, events ...domain.DealEvent) error
	Held      func(userID, positionID string) bool

	mu     sync.Mutex
	optIns map[string]domain.MarginTopUp
	states map[string]domain.MarginTopUpState
}

var (
	_ store.MarginTopUpStore         = (*MarginTopUps)(nil)
	_ store.MarginTopUpSettingsStore = (*MarginTopUps)(nil)
)

// ListMarginTopUps returns the opt-ins of the held positions.
func (m *MarginTopUps) ListMarginTopUps(context.Context) ([]domain.MarginTopUp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.MarginTopUp
	for _, id := range slices.Sorted(maps.Keys(m.optIns)) {
		if o := m.optIns[id]; m.Held == nil || m.Held(o.UserID, o.PositionID) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (m *MarginTopUps) GetMarginTopUp(_ context.Context, userID, positionID string) (*domain.MarginTopUp, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.optIns[positionID]
	if !ok || o.UserID != userID {
		return nil, nil
	}
	return &o, nil
}

// SetMarginTopUp switches an opt-in on. A SetAt that is given is kept, so that a
// test can date one.
func (m *MarginTopUps) SetMarginTopUp(_ context.Context, o *domain.MarginTopUp) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o.SetAt.IsZero() {
		o.SetAt = time.Now().UTC()
	}
	if m.optIns == nil {
		m.optIns = map[string]domain.MarginTopUp{}
	}
	m.optIns[o.PositionID] = *o
	return nil
}

func (m *MarginTopUps) DeleteMarginTopUp(_ context.Context, userID, positionID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o, ok := m.optIns[positionID]; !ok || o.UserID != userID {
		return false, nil
	}
	delete(m.optIns, positionID)
	for key, s := range m.states {
		if s.PositionID == positionID {
			delete(m.states, key)
		}
	}
	return true, nil
}

func (m *MarginTopUps) ListMarginTopUpStates(_ context.Context, positionIDs []string) ([]domain.MarginTopUpState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.MarginTopUpState
	for _, key := range slices.Sorted(maps.Keys(m.states)) {
		if s := m.states[key]; slices.Contains(positionIDs, s.PositionID) {
			s.Told = slices.Clone(s.Told)
			out = append(out, s)
		}
	}
	return out, nil
}

func (m *MarginTopUps) SaveMarginTopUpState(ctx context.Context, s domain.MarginTopUpState,
	events ...domain.DealEvent) error {
	m.mu.Lock()
	o, ok := m.optIns[s.PositionID]
	if ok {
		if m.states == nil {
			m.states = map[string]domain.MarginTopUpState{}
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

// AutoMarginSince sums the automatic transfers since a time that did not fail.
func (m *MarginTopUps) AutoMarginSince(_ context.Context, positionID, leg, credentialID string,
	since time.Time) (ofLeg, ofAccount decimal.Decimal, err error) {
	if m.Transfers == nil {
		return decimal.Zero, decimal.Zero, nil
	}
	for _, t := range m.Transfers.All() {
		if t.Source != domain.MarginByAutoTopUp || t.State == domain.MarginTransferFailed || t.RequestedAt.Before(since) {
			continue
		}
		if t.PositionID == positionID && t.Leg == leg {
			ofLeg = ofLeg.Add(t.Amount)
		}
		if t.CredentialID == credentialID {
			ofAccount = ofAccount.Add(t.Amount)
		}
	}
	return ofLeg, ofAccount, nil
}
