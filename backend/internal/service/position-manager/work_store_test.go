package positionmanager

// The work orders on the mock position store, as the Postgres store keeps them.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

var _ store.WorkOrderStore = (*mockPositionStore)(nil)

// workByID is the stored order, under m.mu.
func (m *mockPositionStore) workByID(id string) *domain.WorkOrder {
	for _, w := range m.works {
		if w.ID == id {
			return w
		}
	}
	return nil
}

// followWork moves or ends the work order of a position, as the statement that
// writes a position does.
func (m *mockPositionStore) followWork(p *domain.Position) {
	state := domain.DealStateOf(p.Status)
	for _, w := range m.works {
		if w.PositionID != p.ID || w.State == domain.WorkEnded {
			continue
		}
		closing := state == domain.DealStateExiting
		ends := state == domain.DealStateClosed || state == domain.DealStateFailed
		if !ends && (!closing || w.Phase != domain.WorkEntry) {
			continue
		}
		reason := string(p.CloseReason)
		if reason == "" {
			reason = string(state)
		}
		if w.Phase == domain.WorkEntry {
			w.EntryEndReason = reason
		}
		if closing && w.Exit != nil {
			w.Phase, w.State = domain.WorkExit, domain.WorkWaiting
		} else {
			w.State, w.EndReason = domain.WorkEnded, reason
			now := time.Now()
			w.EndedAt = &now
		}
		w.HoldReason, w.HoldDetail = "", ""
	}
}

func (m *mockPositionStore) CreateArmedWorkDeal(_ context.Context, d *domain.Deal, w *domain.WorkOrder, armed domain.DealEvent, _ int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d.State = domain.DealStateArmed
	w.ID, w.DealID, w.UserID = fmt.Sprintf("work-%d", len(m.works)+1), d.ID, d.UserID
	m.deals, m.works = append(m.deals, d), append(m.works, w)
	m.record([]domain.DealEvent{armed})
	return true, nil
}

func (m *mockPositionStore) CreateWorkOrder(_ context.Context, w *domain.WorkOrder, events ...domain.DealEvent) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w.ID == "" {
		w.ID = fmt.Sprintf("work-%d", len(m.works)+1)
	}
	m.works = append(m.works, w)
	m.record(events)
	return true, nil
}

func (m *mockPositionStore) GetWorkOrder(_ context.Context, userID, id string) (*domain.WorkOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.workByID(id)
	if w == nil || w.UserID != userID {
		return nil, nil
	}
	out := *w
	return &out, nil
}

func (m *mockPositionStore) ListWorkOrders(_ context.Context, userID string, all bool) ([]domain.WorkOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.WorkOrder
	for _, w := range m.works {
		if w.UserID == userID && (all || w.State != domain.WorkEnded) {
			out = append(out, *w)
		}
	}
	return out, nil
}

func (m *mockPositionStore) ListActiveWorkOrders(context.Context) ([]domain.WorkOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.WorkOrder
	for _, w := range m.works {
		if w.State != domain.WorkEnded {
			out = append(out, *w)
		}
	}
	return out, nil
}

func (m *mockPositionStore) EnterWorkOrder(ctx context.Context, d *domain.Deal, p *domain.Position, workOrderID string,
	triggered domain.DealEvent) (bool, error) {
	m.mu.Lock()
	w := m.workByID(workOrderID)
	if w == nil || w.State != domain.WorkWaiting || w.Phase != domain.WorkEntry {
		m.mu.Unlock()
		return false, nil
	}
	m.mu.Unlock()
	claimed, err := m.EnterArmedDeal(ctx, d, p, triggered)
	if err != nil || !claimed {
		return claimed, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w.State, w.PositionID, w.Chunks = domain.WorkSending, p.ID, w.Chunks+1
	return true, nil
}

func (m *mockPositionStore) ChangeWorkOrder(_ context.Context, id string, change store.WorkOrderChange) (*domain.WorkOrder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.workByID(id)
	if w == nil {
		return nil, nil
	}
	row := *w
	events, err := change(&row)
	if errors.Is(err, store.ErrNoChange) {
		out := *w
		return &out, store.ErrNoChange
	}
	if err != nil {
		return nil, err
	}
	// The database puts the order's position on each event.
	for i := range events {
		events[i].PositionID = row.PositionID
	}
	if row.State == domain.WorkEnded && row.EndedAt == nil {
		now := time.Now()
		row.EndedAt = &now
	}
	*w = row
	m.record(events)
	return &row, nil
}

func (m *mockPositionStore) ApplyWorkFills(ctx context.Context, userID string, p *domain.Position, orderIDs []string,
	workOrderID string, change store.WorkOrderChange, events ...domain.DealEvent) (*domain.WorkOrder, error) {
	if err := m.ApplyFills(ctx, userID, p, orderIDs, events...); err != nil {
		return nil, err
	}
	w, err := m.ChangeWorkOrder(ctx, workOrderID, change)
	if errors.Is(err, store.ErrNoChange) {
		return w, nil
	}
	return w, err
}
