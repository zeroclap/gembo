package store

import (
	"context"
	"time"
)

// TokenDenylist remembers the API tokens that were ended before they expired
// (issue #112). A token is a signed claim the API cannot take back, so the API
// asks this list about every token it is shown. It holds ids and times, never a
// token.
//
// A token is ended in one of two ways: by its own id (logout), or because its
// user ended every token issued up to a moment (logout everywhere). Both are
// read in one call, so that the question costs one round trip.
//
// Implemented by Redis: an entry lives only as long as the tokens it ends would
// have, so the list is as long as what was ended in the last token lifetime and
// no longer.
type TokenDenylist interface {
	// Revoke ends the token with this id. The entry is kept until the token
	// would have expired anyway; a token that has already expired needs none.
	Revoke(ctx context.Context, tokenID string, expiresAt time.Time) error
	// RevokeUser ends every token of this user issued at or before through, to
	// the second, and so also one issued later in that same second. The entry is
	// kept for keepFor, the longest a token lives, after which no token it ends
	// is still valid.
	RevokeUser(ctx context.Context, userID string, through time.Time, keepFor time.Duration) error
	// Lookup says what the list holds about a token and its user. An error says
	// the list could not be read, which is not an answer: callers refuse the
	// token.
	Lookup(ctx context.Context, tokenID, userID string) (TokenStatus, error)
}

// TokenStatus is what a TokenDenylist holds about one token.
type TokenStatus struct {
	// Ended is whether the token's own id was ended.
	Ended bool
	// UserCutoff is the second through which every token of the token's user was
	// ended, or zero when none was.
	UserCutoff time.Time
}

// IssuedThroughCutoff says whether a token issued at issuedAt falls at or
// before its user's cutoff and so was ended with the rest. A token carries its
// issue time in whole seconds, so a token issued in the cutoff's own second
// cannot be told from one issued before it, and is on the ended side: it is
// better that a login made in that second is refused, and made again a second
// later, than that a token made before the cutoff is let through.
func (s TokenStatus) IssuedThroughCutoff(issuedAt time.Time) bool {
	return !s.UserCutoff.IsZero() && issuedAt.Unix() <= s.UserCutoff.Unix()
}
