package e2ebrowser

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// Users is store.UserStore in memory, for the one run of a harness: a user to
// sign in as, its exchange accounts and its saved workspaces. Nothing is kept
// past the process, and it holds no key that opens a real account: an exchange
// credential is stored as the browser sent it, since nothing here ever builds a
// venue client from it.
type Users struct {
	mu         sync.Mutex
	byID       map[string]*domain.User
	byEmail    map[string]*domain.User
	creds      map[string][]domain.ExchangeCredential // by user
	workspaces map[string][]domain.ArbitrageWorkspace // by user
}

var _ store.UserStore = (*Users)(nil)

// NewUsers returns a store with no user.
func NewUsers() *Users {
	return &Users{
		byID:       map[string]*domain.User{},
		byEmail:    map[string]*domain.User{},
		creds:      map[string][]domain.ExchangeCredential{},
		workspaces: map[string][]domain.ArbitrageWorkspace{},
	}
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("e2e browser new id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func (u *Users) GetUserByEmail(_ context.Context, email string) (*domain.User, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	found := u.byEmail[email]
	if found == nil {
		return nil, nil
	}
	cp := *found
	return &cp, nil
}

func (u *Users) GetUserByID(_ context.Context, id string) (*domain.User, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	found := u.byID[id]
	if found == nil {
		return nil, nil
	}
	cp := *found
	return &cp, nil
}

// CreateUser stores a user, giving it an id when it has none, as the database
// does. An email that is taken is refused.
func (u *Users) CreateUser(_ context.Context, user *domain.User) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.byEmail[user.Email] != nil {
		return fmt.Errorf("e2e browser create user: %q is taken", user.Email)
	}
	if user.ID == "" {
		id, err := newID()
		if err != nil {
			return err
		}
		user.ID = id
	}
	now := time.Now().UTC()
	if user.CreatedAt.IsZero() {
		user.CreatedAt = now
	}
	user.UpdatedAt = now
	cp := *user
	u.byID[cp.ID], u.byEmail[cp.Email] = &cp, &cp
	return nil
}

func (u *Users) ListExchangeCredentialsByUserID(_ context.Context, userID string) ([]domain.ExchangeCredential, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]domain.ExchangeCredential{}, u.creds[userID]...), nil
}

func (u *Users) ListExchangeCredentials(_ context.Context) ([]domain.ExchangeCredential, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	all := []domain.ExchangeCredential{}
	for _, list := range u.creds {
		all = append(all, list...)
	}
	return all, nil
}

func (u *Users) GetExchangeCredentialByID(_ context.Context, userID, credentialID string) (*domain.ExchangeCredential, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.creds[userID] {
		if c.ID == credentialID {
			cp := c
			return &cp, nil
		}
	}
	return nil, nil
}

// clearDefaults makes no other credential of the exchange the default of it.
func (u *Users) clearDefaults(userID, exchangeID, except string) {
	list := u.creds[userID]
	for i := range list {
		if list[i].ExchangeID == exchangeID && list[i].ID != except {
			list[i].IsDefault = false
		}
	}
}

func (u *Users) CreateExchangeCredential(_ context.Context, c *domain.ExchangeCredential) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	id, err := newID()
	if err != nil {
		return err
	}
	c.ID = id
	c.CreatedAt = time.Now().UTC()
	c.UpdatedAt = c.CreatedAt
	if c.IsDefault {
		u.clearDefaults(c.UserID, c.ExchangeID, c.ID)
	}
	u.creds[c.UserID] = append(u.creds[c.UserID], *c)
	return nil
}

func (u *Users) UpdateExchangeCredential(_ context.Context, c *domain.ExchangeCredential) (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	list := u.creds[c.UserID]
	for i := range list {
		if list[i].ID != c.ID {
			continue
		}
		if c.IsDefault {
			u.clearDefaults(c.UserID, c.ExchangeID, c.ID)
		}
		created := list[i].CreatedAt
		list[i] = *c
		list[i].CreatedAt, list[i].UpdatedAt = created, time.Now().UTC()
		return true, nil
	}
	return false, nil
}

func (u *Users) DeleteExchangeCredential(_ context.Context, userID, credentialID string) (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	list := u.creds[userID]
	for i := range list {
		if list[i].ID == credentialID {
			u.creds[userID] = append(list[:i:i], list[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}

func (u *Users) GetWorkspaces(_ context.Context, userID string) ([]domain.ArbitrageWorkspace, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]domain.ArbitrageWorkspace{}, u.workspaces[userID]...), nil
}

func (u *Users) SaveWorkspaces(_ context.Context, userID string, workspaces []domain.ArbitrageWorkspace) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.workspaces[userID] = append([]domain.ArbitrageWorkspace{}, workspaces...)
	return nil
}
