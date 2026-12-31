package storetest

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// Moves keeps in memory what Gembo needs to send moves (store.MoveStore), with
// the transfers and accounts beside it, and what else wallet-manager reads: the
// positions, deals and work orders of users, and the kill switch, which a test
// sets.
type Moves struct {
	*Transfers
	*VenueAccounts

	mu     sync.Mutex
	keys   []domain.TransferKey
	limits map[string][]domain.TransferLimits
	pauses map[string]time.Time

	Users              map[string]domain.User // by id
	Positions          []domain.Position
	Deals              []domain.DealRecord
	Orders             []domain.WorkOrder
	Credentials        map[string]map[string]string // user → credential → account
	Busy               map[string]map[string]string // user → account → why
	Kill               domain.KillSwitch
	walletManager      json.RawMessage
	walletManagerSince time.Time
}

var _ store.MoveStore = (*Moves)(nil)

// NewMoves returns an empty store.
func NewMoves() *Moves {
	return &Moves{
		Transfers: NewTransfers(), VenueAccounts: NewVenueAccounts(),
		limits: map[string][]domain.TransferLimits{}, pauses: map[string]time.Time{},
		Credentials: map[string]map[string]string{}, Busy: map[string]map[string]string{},
		Users: map[string]domain.User{},
	}
}

// GetUserByID returns a user a test set, or nil.
func (s *Moves) GetUserByID(_ context.Context, id string) (*domain.User, error) {
	if u, ok := s.Users[id]; ok {
		return &u, nil
	}
	return nil, nil
}

// UsersWithMovesToSend returns the users wallet-manager has something to do for.
func (s *Moves) UsersWithMovesToSend(context.Context) ([]string, error) {
	s.Transfers.mu.Lock()
	defer s.Transfers.mu.Unlock()
	var out []string
	for _, t := range s.transfers {
		if t.Send == nil || slices.Contains(out, t.UserID) {
			continue
		}
		due := t.Send.State == domain.SendApproved || t.Send.State == domain.SendSending ||
			slices.ContainsFunc(t.Send.Steps, func(st domain.SendStep) bool { return st.State.InFlight() })
		if due {
			out = append(out, t.UserID)
		}
	}
	return out, nil
}

// ListTransferKeys returns the user's transfer keys.
func (s *Moves) ListTransferKeys(_ context.Context, userID string) ([]domain.TransferKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.TransferKey
	for _, k := range s.keys {
		if k.UserID == userID {
			out = append(out, k)
		}
	}
	slices.SortFunc(out, func(a, b domain.TransferKey) int { return strings.Compare(a.ExchangeID, b.ExchangeID) })
	return out, nil
}

// CreateTransferKey stores a key: one per account, and per venue account.
func (s *Moves) CreateTransferKey(_ context.Context, k *domain.TransferKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.keys {
		if x.AccountID == k.AccountID || x.ExchangeID == k.ExchangeID && x.VenueUID == k.VenueUID {
			return store.ErrTransferKeyExists
		}
	}
	k.CreatedAt = time.Now().UTC()
	s.keys = append(s.keys, *k)
	return nil
}

// DeleteTransferKey forgets a key.
func (s *Moves) DeleteTransferKey(_ context.Context, userID, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.keys)
	s.keys = slices.DeleteFunc(s.keys, func(k domain.TransferKey) bool { return k.UserID == userID && k.ID == id })
	return len(s.keys) < before, nil
}

// ListTransferLimits returns the user's limits.
func (s *Moves) ListTransferLimits(_ context.Context, userID string) ([]domain.TransferLimits, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.limits[userID]), nil
}

// SetTransferLimits stores the user's limits of a coin.
func (s *Moves) SetTransferLimits(_ context.Context, userID string, l domain.TransferLimits) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limits[userID] = append(slices.DeleteFunc(s.limits[userID], func(x domain.TransferLimits) bool { return x.Coin == l.Coin }), l)
	slices.SortFunc(s.limits[userID], func(a, b domain.TransferLimits) int { return strings.Compare(a.Coin, b.Coin) })
	return nil
}

// DeleteTransferLimits removes the user's limits of a coin.
func (s *Moves) DeleteTransferLimits(_ context.Context, userID, coin string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := len(s.limits[userID])
	s.limits[userID] = slices.DeleteFunc(s.limits[userID], func(x domain.TransferLimits) bool { return x.Coin == coin })
	return len(s.limits[userID]) < before, nil
}

// TransferPause returns when the user paused their moves.
func (s *Moves) TransferPause(_ context.Context, userID string) (*time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at, ok := s.pauses[userID]; ok {
		return &at, nil
	}
	return nil, nil
}

// PauseTransfers holds the user's moves.
func (s *Moves) PauseTransfers(_ context.Context, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pauses[userID]; !ok {
		s.pauses[userID] = time.Now().UTC()
	}
	return nil
}

// ResumeTransfers lets the user's moves go on.
func (s *Moves) ResumeTransfers(_ context.Context, userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pauses, userID)
	return nil
}

// AccountShared says whether another user has the account at the venue too.
func (s *Moves) AccountShared(ctx context.Context, userID, accountID string) (bool, error) {
	mine, err := s.GetVenueAccount(ctx, userID, accountID)
	if err != nil || mine == nil {
		return false, err
	}
	s.VenueAccounts.mu.Lock()
	defer s.VenueAccounts.mu.Unlock()
	return slices.ContainsFunc(s.accounts, func(a domain.VenueAccount) bool {
		return a.UserID != userID && a.ExchangeID == mine.ExchangeID && a.VenueUID == mine.VenueUID
	}), nil
}

// CredentialAccounts returns the account of each credential.
func (s *Moves) CredentialAccounts(_ context.Context, userID string) (map[string]string, error) {
	return s.Credentials[userID], nil
}

// AccountsBusy returns what is being done on each account.
func (s *Moves) AccountsBusy(_ context.Context, userID string) (map[string]string, error) {
	return s.Busy[userID], nil
}

// SaveWalletManager stores wallet-manager's settings.
func (s *Moves) SaveWalletManager(_ context.Context, settings json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.walletManager, s.walletManagerSince = slices.Clone(settings), time.Now().UTC()
	return nil
}

// WalletManager returns them.
func (s *Moves) WalletManager(context.Context) (json.RawMessage, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.walletManager, s.walletManagerSince, nil
}

// KillSwitch returns the order guard's halt, which a test sets.
func (s *Moves) KillSwitch(context.Context) (domain.KillSwitch, error) { return s.Kill, nil }

// ListPositions returns the user's positions of the statuses asked for.
func (s *Moves) ListPositions(_ context.Context, f domain.PositionFilter) ([]domain.Position, error) {
	var out []domain.Position
	for _, p := range s.Positions {
		if p.UserID == f.UserID && (len(f.Status) == 0 || slices.Contains(f.Status, p.Status)) {
			out = append(out, p)
		}
	}
	return out, nil
}

// ReadDeals returns the user's deals of the states asked for.
func (s *Moves) ReadDeals(_ context.Context, userID string, f domain.DealFilter) ([]domain.DealRecord, error) {
	var out []domain.DealRecord
	for _, d := range s.Deals {
		if d.Deal.UserID == userID && (len(f.States) == 0 || slices.Contains(f.States, d.Deal.State)) {
			out = append(out, d)
		}
	}
	return out, nil
}

// ListWorkOrders returns the user's work orders.
func (s *Moves) ListWorkOrders(_ context.Context, userID string, _ bool) ([]domain.WorkOrder, error) {
	var out []domain.WorkOrder
	for _, o := range s.Orders {
		if o.UserID == userID {
			out = append(out, o)
		}
	}
	return out, nil
}
