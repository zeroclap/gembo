package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// ErrTransferKeyExists is a transfer key for an account that has one, or for a
// venue account that another user has one of.
var ErrTransferKeyExists = errors.New("there is a transfer key of this account already")

// MoveStore keeps what Gembo needs to send moves (issue #384). The moves
// themselves are transfers: TransferStore reads and changes them, with their
// steps in domain.Transfer.Send, and ChangeTransfers is what holds two claims of
// one user apart. Implemented by PostgreSQL. Everything is a user's but the
// queue and wallet-manager's own state.
type MoveStore interface {
	// UsersWithMovesToSend returns the users with a move that wallet-manager has
	// something to do about: one to send, or a step whose outcome is not in.
	UsersWithMovesToSend(ctx context.Context) ([]string, error)

	// ListTransferKeys returns the user's transfer keys, sealed.
	ListTransferKeys(ctx context.Context, userID string) ([]domain.TransferKey, error)
	// CreateTransferKey stores a sealed key under the id it names. It is
	// ErrTransferKeyExists when the account, or the venue account for anyone, has
	// one.
	CreateTransferKey(ctx context.Context, k *domain.TransferKey) error
	DeleteTransferKey(ctx context.Context, userID, id string) (bool, error)

	// ListTransferLimits returns the user's limits, by coin.
	ListTransferLimits(ctx context.Context, userID string) ([]domain.TransferLimits, error)
	SetTransferLimits(ctx context.Context, userID string, l domain.TransferLimits) error
	DeleteTransferLimits(ctx context.Context, userID, coin string) (bool, error)

	// TransferPause returns when the user paused their moves, nil when they have
	// not.
	TransferPause(ctx context.Context, userID string) (*time.Time, error)
	PauseTransfers(ctx context.Context, userID string) error
	ResumeTransfers(ctx context.Context, userID string) error

	// AccountShared says whether another user has the account at the venue
	// too, whose positions the user's need of it would not count.
	AccountShared(ctx context.Context, userID, accountID string) (bool, error)
	// CredentialAccounts returns the account of each of the user's trading
	// credentials that has one, without reading any key.
	CredentialAccounts(ctx context.Context, userID string) (map[string]string, error)
	// AccountsBusy returns, for each of the user's accounts that something is
	// being done on, what: a position that opens or closes, an order with no known
	// outcome, margin being added. No money is moved out of one.
	AccountsBusy(ctx context.Context, userID string) (map[string]string, error)

	// SaveWalletManager stores what wallet-manager's guard enforces, and that it
	// runs.
	SaveWalletManager(ctx context.Context, settings json.RawMessage) error
	// WalletManager returns those, and when they were stored; both are zero
	// before wallet-manager has run.
	WalletManager(ctx context.Context) (json.RawMessage, time.Time, error)
}
