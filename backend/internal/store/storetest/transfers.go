package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// Transfers keeps declared transfers and rebalance settings in memory, as
// Postgres does (store.TransferStore). What is stored and read back is a copy.
type Transfers struct {
	mu        sync.Mutex
	n         int
	transfers []domain.Transfer
	settings  []domain.RebalanceSettings
	notes     []domain.Notification
	events    int64
}

var _ store.TransferStore = (*Transfers)(nil)

// NewTransfers returns an empty store.
func NewTransfers() *Transfers { return &Transfers{} }

// copyOf is a transfer as a read of the database would give it back.
func copyOf(t domain.Transfer) domain.Transfer {
	body, err := json.Marshal(t)
	if err != nil {
		panic(err)
	}
	var out domain.Transfer
	if err := json.Unmarshal(body, &out); err != nil {
		panic(err)
	}
	out.UserID = t.UserID
	// The ids of our calls are stored and never served, so no JSON holds them.
	if t.Send != nil {
		for i := range out.Send.Steps {
			out.Send.Steps[i].ClientID = t.Send.Steps[i].ClientID
		}
	}
	return out
}

// keep is what the database keeps of a change: new events are numbered, and the
// messages go to the users' inboxes.
func (s *Transfers) keep(userID string, t domain.Transfer) domain.Transfer {
	if t.Send == nil {
		return t
	}
	for _, n := range t.Send.Notes {
		n.UserID = userID
		if !slices.ContainsFunc(s.notes, func(x domain.Notification) bool { return x.UserID == userID && x.DedupeKey == n.DedupeKey }) {
			s.notes = append(s.notes, n)
		}
	}
	t = copyOf(t)
	for i := range t.Send.Events {
		if t.Send.Events[i].ID == 0 {
			s.events++
			t.Send.Events[i].ID = s.events
		}
	}
	return t
}

// Notifications are those the changes raised, each once.
func (s *Transfers) Notifications() []domain.Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.notes)
}

func (s *Transfers) list(userID string) []domain.Transfer {
	out := []domain.Transfer{}
	for _, t := range s.transfers {
		if t.UserID == userID {
			out = append(out, copyOf(t))
		}
	}
	slices.SortFunc(out, func(a, b domain.Transfer) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// ListTransfers returns the user's transfers, newest first.
func (s *Transfers) ListTransfers(_ context.Context, userID string) ([]domain.Transfer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.list(userID), nil
}

// GetTransfer returns the user's transfer, or nil.
func (s *Transfers) GetTransfer(_ context.Context, userID, id string) (*domain.Transfer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.list(userID) {
		if t.ID == id {
			return &t, nil
		}
	}
	return nil, nil
}

// ChangeTransfers runs change over the user's transfers.
func (s *Transfers) ChangeTransfers(_ context.Context, userID string,
	change func([]domain.Transfer) ([]domain.Transfer, error)) ([]domain.Transfer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed, err := change(s.list(userID))
	if err != nil {
		return nil, err
	}
	var stored []domain.Transfer
	for _, t := range changed {
		t.UserID = userID
		t = s.keep(userID, t)
		if t.ID == "" {
			s.n++
			t.ID = fmt.Sprintf("transfer-%d", s.n)
		}
		i := slices.IndexFunc(s.transfers, func(x domain.Transfer) bool { return x.ID == t.ID })
		switch {
		case i < 0:
			s.transfers = append(s.transfers, t)
		case s.transfers[i].UserID != userID:
			return nil, fmt.Errorf("transfer %s is not the user's", t.ID)
		default:
			s.transfers[i] = t
		}
		stored = append(stored, copyOf(t))
	}
	return stored, nil
}

// UsersWithOpenTransfers returns the users who have a transfer to follow.
func (s *Transfers) UsersWithOpenTransfers(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, t := range s.transfers {
		recent := t.Send != nil && time.Since(t.CreatedAt) < 24*time.Hour
		if (t.Status.Open() || recent) && !slices.Contains(out, t.UserID) {
			out = append(out, t.UserID)
		}
	}
	return out, nil
}

// ListRebalanceSettings returns the user's targets, by coin.
func (s *Transfers) ListRebalanceSettings(_ context.Context, userID string) ([]domain.RebalanceSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.RebalanceSettings{}
	for _, set := range s.settings {
		if set.UserID == userID {
			out = append(out, set)
		}
	}
	slices.SortFunc(out, func(a, b domain.RebalanceSettings) int { return strings.Compare(a.Coin, b.Coin) })
	return out, nil
}

// SetRebalanceSettings stores the user's targets of a coin.
func (s *Transfers) SetRebalanceSettings(_ context.Context, set domain.RebalanceSettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings = slices.DeleteFunc(s.settings, func(x domain.RebalanceSettings) bool { return x.UserID == set.UserID && x.Coin == set.Coin })
	s.settings = append(s.settings, set)
	return nil
}

// DeleteRebalanceSettings removes the user's targets of a coin.
func (s *Transfers) DeleteRebalanceSettings(_ context.Context, userID, coin string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.settings)
	s.settings = slices.DeleteFunc(s.settings, func(x domain.RebalanceSettings) bool { return x.UserID == userID && x.Coin == coin })
	return len(s.settings) < before, nil
}
