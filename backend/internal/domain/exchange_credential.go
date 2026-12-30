package domain

import "time"

// ExchangeCredential stores API credentials for a specific user and exchange.
//
// APIKey, APISecret and Passphrase are never encoded to JSON, so that nothing
// which serializes the struct can carry them out of the process. The API serves
// its own view of a credential.
type ExchangeCredential struct {
	ID         string    `json:"id"`
	UserID     string    `json:"user_id"`
	ExchangeID string    `json:"exchange_id"`
	Title      string    `json:"title"`
	APIKey     string    `json:"-"`
	APISecret  string    `json:"-"`
	Passphrase string    `json:"-"`
	IsDefault  bool      `json:"is_default"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`

	// VenueAccountID is the account the key belongs to, empty until the venue has
	// named it, and Check the last check of the key, nil before the first (issue
	// #374). The API serves its own view of both.
	VenueAccountID string    `json:"-"`
	Check          *KeyCheck `json:"-"`
}

// CredentialKey is what a venue client is built from. A client built from
// another one than its credential now has is out of date (issue #148). Like the
// credential, it is never encoded to JSON.
type CredentialKey struct {
	ExchangeID string `json:"-"`
	APIKey     string `json:"-"`
	APISecret  string `json:"-"`
	Passphrase string `json:"-"`
}

// Key returns what a venue client for c is built from. The title and the default
// flag are not part of it.
func (c ExchangeCredential) Key() CredentialKey {
	return CredentialKey{ExchangeID: c.ExchangeID, APIKey: c.APIKey, APISecret: c.APISecret, Passphrase: c.Passphrase}
}
