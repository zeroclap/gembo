package redis

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// revocationMargin is how long past a token's own expiry its entry is kept, so
// that a clock that differs a little between the api and Redis never lets an
// ended token out a moment before it expires. It costs a minute of memory per
// logged-out token.
const revocationMargin = time.Minute

var _ store.TokenDenylist = (*Store)(nil)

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

// RevokeUser ends every token of the user issued at or before through. The
// value is the second, and a later call replaces it: a user who ends every token
// twice has the later cutoff.
func (s *Store) RevokeUser(ctx context.Context, userID string, through time.Time, keepFor time.Duration) error {
	if userID == "" {
		return errors.New("revoke user tokens: no user id")
	}
	if keepFor < 0 {
		keepFor = 0
	}
	value := strconv.FormatInt(through.Unix(), 10)
	if err := s.client.Set(ctx, rediskey.TokensRevokedBefore(userID), value, keepFor+revocationMargin).Err(); err != nil {
		return fmt.Errorf("revoke tokens of user %s: %w", userID, err)
	}
	return nil
}

// Lookup reads whether the token's id was ended and whether its user ended every
// token through some moment, in one round trip.
func (s *Store) Lookup(ctx context.Context, tokenID, userID string) (store.TokenStatus, error) {
	vals, err := s.client.MGet(ctx, rediskey.RevokedToken(tokenID), rediskey.TokensRevokedBefore(userID)).Result()
	if err != nil {
		return store.TokenStatus{}, fmt.Errorf("look up token %s: %w", tokenID, err)
	}
	if len(vals) != 2 {
		return store.TokenStatus{}, fmt.Errorf("look up token %s: Redis answered %d values, want 2", tokenID, len(vals))
	}
	status := store.TokenStatus{Ended: vals[0] != nil}
	if vals[1] != nil {
		raw, ok := vals[1].(string)
		if !ok {
			return store.TokenStatus{}, fmt.Errorf("look up token %s: the cutoff of user %s is %T, not text", tokenID, userID, vals[1])
		}
		sec, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || sec <= 0 {
			// A cutoff that cannot be read is not "no cutoff": the token is refused.
			return store.TokenStatus{}, fmt.Errorf("look up token %s: the cutoff of user %s is %q, not a time", tokenID, userID, raw)
		}
		status.UserCutoff = time.Unix(sec, 0)
	}
	return status, nil
}
