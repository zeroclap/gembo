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
}
