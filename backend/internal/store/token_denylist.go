package store

import (
	"context"
	"time"
)

// TokenDenylist remembers the API tokens that were ended before they expired
// (issue #112). A token is a signed claim the API cannot take back, so the API
// asks this list about every token it is shown. It holds an id, never a token.
//
// Implemented by Redis: an entry lives only as long as the token it ends would
// have, so the list is as long as the tokens that were logged out in the last
// token lifetime and no longer.
type TokenDenylist interface {
	// Revoke ends the token with this id. The entry is kept until the token
	// would have expired anyway; a token that has already expired needs none.
	Revoke(ctx context.Context, tokenID string, expiresAt time.Time) error
	// Revoked says whether the token with this id was ended. An error says the
	// list could not be read, which is not an answer: callers refuse the token.
	Revoked(ctx context.Context, tokenID string) (bool, error)
}
