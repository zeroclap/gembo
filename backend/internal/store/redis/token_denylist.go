package redis

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/pkg/rediskey"
)

// revocationMargin is how long past a token's own expiry its entry is kept, so
// that a clock that differs a little between the api and Redis never lets an
// ended token out a moment before it expires. It costs a minute of memory per
// logged-out token.
const revocationMargin = time.Minute

// Revoke marks the token with this id as ended until expiresAt, as Redis keeps
// time. Ending a token twice is not an error.
func (s *Store) Revoke(ctx context.Context, tokenID string, expiresAt time.Time) error {
	if tokenID == "" {
		return errors.New("revoke token: no token id")
	}
	ttl := time.Until(expiresAt) + revocationMargin
	if ttl <= 0 {
		// Past its expiry and its margin: nothing can be accepted that needs ending.
		return nil
	}
	if err := s.client.Set(ctx, rediskey.RevokedToken(tokenID), "1", ttl).Err(); err != nil {
		return fmt.Errorf("revoke token %s: %w", tokenID, err)
	}
	return nil
}

// Revoked says whether the token with this id was ended. It is one round trip.
func (s *Store) Revoked(ctx context.Context, tokenID string) (bool, error) {
	n, err := s.client.Exists(ctx, rediskey.RevokedToken(tokenID)).Result()
	if err != nil {
		return false, fmt.Errorf("look up revoked token %s: %w", tokenID, err)
	}
	return n > 0, nil
}
