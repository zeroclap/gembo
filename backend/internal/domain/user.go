package domain

import "time"

// User represents an authenticated application user.
type User struct {
	ID           string `json:"id"`
	Email        string `json:"email"`
	PasswordHash string `json:"-"`
	// IsStaff is the right to use the admin API (issues #398, #401): to halt and
	// resume the whole platform, write what users are told of it and delete its
	// market data. Off until given, and no part of the account a user reads.
	IsStaff bool `json:"-"`
	// CanMoveFunds is the right to have Gembo move money between wallets and
	// accounts (issue #384). Off until given.
	CanMoveFunds bool      `json:"can_move_funds"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// ArbitrageWorkspace is a saved pair + exchange selection belonging to a user.
type ArbitrageWorkspace struct {
	ID            string `json:"id"`
	Symbol        string `json:"symbol"`
	LongExchange  string `json:"long_exchange"`
	ShortExchange string `json:"short_exchange"`
}
