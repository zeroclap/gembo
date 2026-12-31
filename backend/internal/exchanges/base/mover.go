package base

import (
	"context"
	"errors"
	"fmt"

	"github.com/zeroclap/gembo/internal/domain"
)

// InternalMover moves a coin between the wallets of an account, or between the
// accounts of one venue (issue #384). It has no way to withdraw. It is built
// with a transfer key only, behind the transfer guard
// (exchanges.NewInternalMover), and only wallet-manager holds one. Every request
// waits on the context's pacer.
type InternalMover interface {
	// SubAccount finds a sub-account of the master account whose key this is, by
	// the name the venue calls it by or by its id, and returns the name to send
	// with, "" where the venue takes ids. A venue that lists no such one is an
	// ErrNoSubAccount.
	SubAccount(ctx context.Context, uid, name string) (string, error)
	// Move sends one move, once. An error that IsRefusal says is one changed
	// nothing at the venue; any other leaves it unknown whether the money moved.
	Move(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error)
	// FindMove asks the venue what became of a move that was sent. It changes
	// nothing. ErrMoveNotFound is a venue that lists no such move, which is not
	// proof that it was not made.
	FindMove(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error)
}

// VenueCode is the number the venue gave the refusal in err, "" without one.
func VenueCode(err error) string {
	if err == nil {
		return ""
	}
	if m := venueCode.FindStringSubmatch(err.Error()); m != nil {
		return m[1]
	}
	return ""
}

// MoveError is what a failed Move tells about the money. It is a refusal, which
// changed nothing, when the venue's code is one of refused or CCXT types it as
// one. A code of unsure, such as one that says the id of the call is in use, says
// nothing either way, however CCXT types it, and the error then keeps none of
// CCXT's type.
func MoveError(prefix string, err error, refused, unsure map[string]bool) error {
	code := VenueCode(err)
	switch {
	case unsure[code]:
		return fmt.Errorf("%s: %v", prefix, err)
	case errors.Is(err, ErrNotSent):
		return fmt.Errorf("%s: %w", prefix, err)
	case refused[code] || IsRefusal(err):
		return fmt.Errorf("%s: %w: %w", prefix, ErrRefused, err)
	}
	return fmt.Errorf("%s: %v", prefix, err)
}

// ErrMoveNotFound is a lookup that the venue answered with no such move.
var ErrMoveNotFound = errors.New("the venue lists no such move")

// ErrNoSubAccount is a sub-account that the master account does not list as
// named.
var ErrNoSubAccount = errors.New("the master account lists no such sub-account")
