package domain

import "time"

// User represents an authenticated application user.
type User struct {
	ID           string `json:"id"`
	Email        string `json:"email"`
	PasswordHash string `json:"-"`
	// CanResume is the right to clear the order guard's kill switch, which any
	// user may set.
	CanResume bool `json:"can_resume"`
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
