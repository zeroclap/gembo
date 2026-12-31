package storetest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// VenueAccounts keeps accounts, read keys, movements and readings in memory, as
// Postgres and Redis do (store.VenueAccountStore, store.WalletStore). Credentials
// are the test's own: Checks holds what was recorded of each.
type VenueAccounts struct {
	mu        sync.Mutex
	n         int
	accounts  []domain.VenueAccount
	keys      []domain.VenueAccountKey
	movements []domain.Movement
	spans     []domain.MovementSpan
	snapshots map[string]domain.AccountSnapshot
	networks  map[string]domain.VenueNetworks
	wanted    map[string][]string // by user

	// Checks and Links are what SetCredentialCheck recorded, by credential id.
	Checks map[string]domain.KeyCheck
	Links  map[string]string
	// OnCheck, when set, is told of each.
	OnCheck func(credentialID, accountID string, check domain.KeyCheck)
	// Positions are the credentials that positions refer to.
	Positions map[string]bool
}

var (
	_ store.VenueAccountStore = (*VenueAccounts)(nil)
	_ store.WalletStore       = (*VenueAccounts)(nil)
)

// NewVenueAccounts returns an empty store.
func NewVenueAccounts() *VenueAccounts {
	return &VenueAccounts{
		snapshots: map[string]domain.AccountSnapshot{}, networks: map[string]domain.VenueNetworks{},
		Checks: map[string]domain.KeyCheck{}, Links: map[string]string{}, Positions: map[string]bool{},
		wanted: map[string][]string{},
	}
}

func (s *VenueAccounts) id(kind string) string {
	s.n++
	return fmt.Sprintf("%s-%d", kind, s.n)
}

// ListVenueAccounts returns the user's accounts.
func (s *VenueAccounts) ListVenueAccounts(_ context.Context, userID string) ([]domain.VenueAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.VenueAccount{}
	for _, a := range s.accounts {
		if a.UserID == userID {
			out = append(out, a)
		}
	}
	return out, nil
}

// GetVenueAccount returns the user's account, or nil.
func (s *VenueAccounts) GetVenueAccount(ctx context.Context, userID, id string) (*domain.VenueAccount, error) {
	accounts, _ := s.ListVenueAccounts(ctx, userID)
	for _, a := range accounts {
		if a.ID == id {
			return &a, nil
		}
	}
	return nil, nil
}

// SaveVenueAccount stores what a venue said of an account.
func (s *VenueAccounts) SaveVenueAccount(_ context.Context, a domain.VenueAccount) (*domain.VenueAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.Kind == "" {
		a.Kind = domain.VenueAccountUnknown
	}
	for i := range s.accounts {
		have := &s.accounts[i]
		if have.UserID != a.UserID || have.ExchangeID != a.ExchangeID || have.VenueUID != a.VenueUID {
			continue
		}
		if a.Kind != domain.VenueAccountUnknown {
			have.Kind, have.KindSource = a.Kind, a.KindSource
		}
		if a.ParentUID != "" {
			have.ParentUID, have.ParentSource = a.ParentUID, a.ParentSource
		}
		saved := *have
		return &saved, nil
	}
	a.ID, a.CreatedAt, a.UpdatedAt = s.id("account"), time.Now().UTC(), time.Now().UTC()
	s.accounts = append(s.accounts, a)
	return &a, nil
}

// DescribeVenueAccount sets what a user may say of an account.
func (s *VenueAccounts) DescribeVenueAccount(_ context.Context, a domain.VenueAccount) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.accounts {
		if s.accounts[i].ID == a.ID && s.accounts[i].UserID == a.UserID {
			have := &s.accounts[i]
			have.Label, have.Kind, have.KindSource, have.ParentUID, have.ParentSource = a.Label, a.Kind, a.KindSource, a.ParentUID, a.ParentSource
			have.VenueName = a.VenueName
			return true, nil
		}
	}
	return false, nil
}

// SetCredentialCheck records a check.
func (s *VenueAccounts) SetCredentialCheck(_ context.Context, c domain.ExchangeCredential, accountID string, check domain.KeyCheck) (bool, error) {
	s.mu.Lock()
	s.Checks[c.ID] = check
	if accountID != "" {
		s.Links[c.ID] = accountID
	}
	told := s.OnCheck
	s.mu.Unlock()
	if told != nil {
		told(c.ID, accountID, check)
	}
	return true, nil
}

// CredentialHasPositions says what Positions does.
func (s *VenueAccounts) CredentialHasPositions(_ context.Context, _, credentialID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Positions[credentialID], nil
}

// ListVenueAccountKeys returns read keys, of one user or of all.
func (s *VenueAccounts) ListVenueAccountKeys(_ context.Context, userID string) ([]domain.VenueAccountKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.VenueAccountKey{}
	for _, k := range s.keys {
		if userID == "" || k.UserID == userID {
			out = append(out, k)
		}
	}
	return out, nil
}

// CreateVenueAccountKey stores a read key.
func (s *VenueAccounts) CreateVenueAccountKey(_ context.Context, k *domain.VenueAccountKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		if a.ID == k.AccountID && a.UserID == k.UserID {
			k.ID, k.ExchangeID, k.CreatedAt, k.UpdatedAt = s.id("key"), a.ExchangeID, time.Now().UTC(), time.Now().UTC()
			s.keys = append(s.keys, *k)
			return nil
		}
	}
	return fmt.Errorf("the user has no account %s", k.AccountID)
}

// DeleteVenueAccountKey forgets a read key.
func (s *VenueAccounts) DeleteVenueAccountKey(_ context.Context, userID, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.keys)
	s.keys = slices.DeleteFunc(s.keys, func(k domain.VenueAccountKey) bool { return k.ID == id && k.UserID == userID })
	return len(s.keys) < n, nil
}

// SetVenueAccountKeyCheck records a check of a read key.
func (s *VenueAccounts) SetVenueAccountKeyCheck(_ context.Context, id string, check domain.KeyCheck) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.keys {
		if s.keys[i].ID == id {
			s.keys[i].Check = &check
		}
	}
	return nil
}

// SaveMovements stores movements once each.
func (s *VenueAccounts) SaveMovements(_ context.Context, movements []domain.Movement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range movements {
		i := slices.IndexFunc(s.movements, func(o domain.Movement) bool {
			return o.AccountID == m.AccountID && o.Kind == m.Kind && o.VenueID == m.VenueID
		})
		if i >= 0 {
			m.ID, m.Purpose = s.movements[i].ID, s.movements[i].Purpose
			s.movements[i] = m
			continue
		}
		m.ID = s.id("movement")
		s.movements = append(s.movements, m)
	}
	return nil
}

// ListMovements returns a user's movements, newest first.
func (s *VenueAccounts) GetMovement(_ context.Context, userID, id string) (*domain.Movement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.movements {
		if m.UserID == userID && m.ID == id {
			return &m, nil
		}
	}
	return nil, nil
}

func (s *VenueAccounts) SetMovementPurpose(_ context.Context, userID string, ids []string, purpose string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range s.movements {
		if m.UserID == userID && slices.Contains(ids, m.ID) {
			s.movements[i].Purpose = purpose
		}
	}
	return nil
}

func (s *VenueAccounts) ListMovements(_ context.Context, userID string, f domain.MovementFilter) ([]domain.Movement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.Movement{}
	for _, m := range s.movements {
		if m.UserID == userID && (f.AccountID == "" || m.AccountID == f.AccountID) && (f.Kind == "" || m.Kind == f.Kind) &&
			(f.Coin == "" || m.Coin == f.Coin) && (f.From.IsZero() || !m.At.Before(f.From)) && (f.To.IsZero() || m.At.Before(f.To)) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b domain.Movement) int {
		if d := b.At.Compare(a.At); d != 0 {
			return d
		}
		return strings.Compare(a.ID, b.ID)
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

// ListMovementSpans returns what was read whole of the user's accounts.
func (s *VenueAccounts) ListMovementSpans(ctx context.Context, userID string) ([]domain.MovementSpan, error) {
	accounts, _ := s.ListVenueAccounts(ctx, userID)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.MovementSpan{}
	for _, c := range s.spans {
		if slices.ContainsFunc(accounts, func(a domain.VenueAccount) bool { return a.ID == c.AccountID }) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b domain.MovementSpan) int { return a.From.Compare(b.From) })
	return out, nil
}

// AddMovementSpan joins c with the spans it meets.
func (s *VenueAccounts) AddMovementSpan(_ context.Context, c domain.MovementSpan) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = slices.DeleteFunc(s.spans, func(o domain.MovementSpan) bool {
		if o.AccountID != c.AccountID || o.Kind != c.Kind || o.From.After(c.To) || o.To.Before(c.From) {
			return false
		}
		if o.From.Before(c.From) {
			c.From = o.From
		}
		if o.To.After(c.To) {
			c.To = o.To
		}
		return true
	})
	s.spans = append(s.spans, c)
	return nil
}

// SetAccountSnapshot stores a reading of an account.
func (s *VenueAccounts) SetAccountSnapshot(_ context.Context, snap domain.AccountSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshots[snap.AccountID] = snap
	return nil
}

// GetAccountSnapshots returns the readings there are.
func (s *VenueAccounts) GetAccountSnapshots(_ context.Context, ids []string) (map[string]domain.AccountSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]domain.AccountSnapshot{}
	for _, id := range ids {
		if snap, ok := s.snapshots[id]; ok {
			out[id] = snap
		}
	}
	return out, nil
}

// SetVenueNetworks stores a venue's networks.
func (s *VenueAccounts) SetVenueNetworks(_ context.Context, n domain.VenueNetworks) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.networks[n.ExchangeID] = n
	return nil
}

// GetVenueNetworks returns those there are.
func (s *VenueAccounts) GetVenueNetworks(_ context.Context, ids []string) (map[string]domain.VenueNetworks, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]domain.VenueNetworks{}
	for _, id := range ids {
		if n, ok := s.networks[id]; ok {
			out[id] = n
		}
	}
	return out, nil
}

// WantCoin remembers a coin the user asked about.
func (s *VenueAccounts) WantCoin(_ context.Context, userID, coin string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.wanted[userID], coin) {
		s.wanted[userID] = append(s.wanted[userID], coin)
		slices.Sort(s.wanted[userID])
	}
	return nil
}

// WantedCoins returns those coins.
func (s *VenueAccounts) WantedCoins(_ context.Context, userID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.wanted[userID]), nil
}
