package store

import (
	"context"

	"github.com/zeroclap/gembo/internal/domain"
)

// VenueAccountStore keeps the accounts at the venues, their read-only keys and
// their movements (issue #374). Implemented by PostgreSQL. Everything is a
// user's: a read or a write names the user, or the account it was given.
type VenueAccountStore interface {
	ListVenueAccounts(ctx context.Context, userID string) ([]domain.VenueAccount, error)
	// GetVenueAccount returns nil when the user has no such account.
	GetVenueAccount(ctx context.Context, userID, id string) (*domain.VenueAccount, error)
	// SaveVenueAccount stores what a venue said of an account, by user, exchange
	// and venue uid, and returns the account. What the venue does not say leaves
	// what is stored as it is.
	SaveVenueAccount(ctx context.Context, a domain.VenueAccount) (*domain.VenueAccount, error)
	// DescribeVenueAccount sets the label, kind and parent, and their sources.
	DescribeVenueAccount(ctx context.Context, a domain.VenueAccount) (bool, error)

	// SetCredentialCheck records a check of a trading credential, and the account
	// it found when accountID is not empty. It does nothing, and returns false,
	// when the credential was changed since c was read, so that a check of an old
	// key is never kept for a new one.
	SetCredentialCheck(ctx context.Context, c domain.ExchangeCredential, accountID string, check domain.KeyCheck) (bool, error)
	// CredentialHasPositions says whether any position refers to the credential,
	// a closed one too.
	CredentialHasPositions(ctx context.Context, userID, credentialID string) (bool, error)

	// ListVenueAccountKeys returns the user's read keys, or with no user every
	// user's.
	ListVenueAccountKeys(ctx context.Context, userID string) ([]domain.VenueAccountKey, error)
	CreateVenueAccountKey(ctx context.Context, k *domain.VenueAccountKey) error
	DeleteVenueAccountKey(ctx context.Context, userID, id string) (bool, error)
	SetVenueAccountKeyCheck(ctx context.Context, id string, check domain.KeyCheck) error

	// SaveMovements stores movements by account, kind and venue id. One already
	// stored takes the venue's latest word.
	SaveMovements(ctx context.Context, movements []domain.Movement) error
	// ListMovements returns a user's movements, newest first.
	ListMovements(ctx context.Context, userID string, f domain.MovementFilter) ([]domain.Movement, error)
	// GetMovement returns nil when the user has no such movement.
	GetMovement(ctx context.Context, userID, id string) (*domain.Movement, error)
	// SetMovementPurpose records what the user says their movements were for;
	// empty clears it. SaveMovements never changes it.
	SetMovementPurpose(ctx context.Context, userID string, ids []string, purpose string) error
	// ListMovementSpans returns what was read whole of each of the user's
	// accounts, oldest first.
	ListMovementSpans(ctx context.Context, userID string) ([]domain.MovementSpan, error)
	// AddMovementSpan records a span as read whole, joining it with those it
	// overlaps or touches.
	AddMovementSpan(ctx context.Context, s domain.MovementSpan) error
}

// WalletStore keeps what was last read of the venues' wallets and networks.
// Implemented by Redis.
type WalletStore interface {
	SetAccountSnapshot(ctx context.Context, s domain.AccountSnapshot) error
	// GetAccountSnapshots returns the snapshots there are, by account id.
	GetAccountSnapshots(ctx context.Context, accountIDs []string) (map[string]domain.AccountSnapshot, error)
	SetVenueNetworks(ctx context.Context, n domain.VenueNetworks) error
	// GetVenueNetworks returns those there are, by exchange id.
	GetVenueNetworks(ctx context.Context, exchangeIDs []string) (map[string]domain.VenueNetworks, error)
	// WantCoin remembers, for a day, that the user asked about moving the coin,
	// so that its deposit addresses are read (issue #382).
	WantCoin(ctx context.Context, userID, coin string) error
	// WantedCoins returns those coins, in order.
	WantedCoins(ctx context.Context, userID string) ([]string, error)
}
