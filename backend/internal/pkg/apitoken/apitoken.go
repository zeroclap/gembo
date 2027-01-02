// Package apitoken is the signed token an API of Gembo gives whoever signed in:
// how it is issued, and how it is judged (issues #108 and #112). Every API
// judges one the same way.
//
// A token is good at one API. The private API and the admin API sign with keys
// of their own, and a token of the admin API also names it (AdminAudience),
// which a token of the private API must not (issue #398).
package apitoken

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/zeroclap/gembo/internal/store"
)

// AdminAudience is the "aud" claim of a token of the admin API. A token of the
// private API has none.
const AdminAudience = "gembo-admin"

// Token is a token and what it says of itself.
type Token struct {
	Signed    string
	ID        string
	UserID    string
	Email     string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// newID returns an id for one token: 128 random bits, so that it can be neither
// guessed nor reused. Logout ends a token by this id.
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate token id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// Issue signs a token for a user who has been let in: an id of its own, the time
// it was issued and the time it expires, which Parse requires. audience is empty
// for the private API.
func Issue(secret, audience, userID, email string, now time.Time, ttl time.Duration) (Token, error) {
	if secret == "" {
		return Token{}, errors.New("sign token: no signing key")
	}
	id, err := newID()
	if err != nil {
		return Token{}, err
	}
	t := Token{
		ID: id, UserID: userID, Email: email,
		IssuedAt:  time.Unix(now.Unix(), 0), // the claim is in whole seconds
		ExpiresAt: time.Unix(now.Add(ttl).Unix(), 0),
	}
	claims := jwt.MapClaims{
		"sub":   userID,
		"email": email,
		"jti":   id,
		"exp":   t.ExpiresAt.Unix(),
		"iat":   t.IssuedAt.Unix(),
	}
	if audience != "" {
		claims["aud"] = audience
	}
	if t.Signed, err = jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret)); err != nil {
		return Token{}, fmt.Errorf("sign token: %w", err)
	}
	return t, nil
}

// Parse reads a signed token and checks its signature, claims, audience and
// expiry. Its error is what the API answers with, and holds nothing of the
// token. Whether the token was ended since is for Ended.
//
// A token must state when it expires, when it was issued, and carry an id
// ("jti"): without the first its entry in the denylist could never be dropped,
// without the second it could not be told from one issued after its user ended
// every token, and without the third it could never be ended on its own.
func Parse(secret, audience, signed string) (Token, error) {
	parsed, err := jwt.Parse(signed, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, jwt.ErrSignatureInvalid
		}
		// jwt accepts an empty HMAC key, which anyone can sign with.
		if secret == "" {
			return nil, jwt.ErrTokenUnverifiable
		}
		return []byte(secret), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil || !parsed.Valid {
		return Token{}, errors.New("invalid or expired token")
	}

	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return Token{}, errors.New("invalid token claims")
	}
	aud, err := claims.GetAudience()
	if _, named := claims["aud"]; err != nil || named != (audience != "") || (named && !slices.Equal(aud, []string{audience})) {
		return Token{}, errors.New("this token is for another API: sign in to this one")
	}
	t := Token{Signed: signed}
	if t.UserID, ok = claims["sub"].(string); !ok || t.UserID == "" {
		return Token{}, errors.New("invalid token subject")
	}
	if t.ID, ok = claims["jti"].(string); !ok || t.ID == "" {
		return Token{}, errors.New("token has no id: sign in again")
	}
	expiresAt, err := claims.GetExpirationTime()
	if err != nil || expiresAt == nil {
		return Token{}, errors.New("invalid token expiry")
	}
	issuedAt, err := claims.GetIssuedAt()
	if err != nil || issuedAt == nil {
		return Token{}, errors.New("token has no issue time: sign in again")
	}
	t.IssuedAt, t.ExpiresAt = issuedAt.Time, expiresAt.Time
	t.Email, _ = claims["email"].(string)
	return t, nil
}

// Ended says why a token is no longer accepted, given what the denylist holds of
// it, or nil when it still is. A token is ended by its id (logout), or because
// its user ended every token issued through a second (logout everywhere).
func Ended(status store.TokenStatus, issuedAt time.Time) error {
	if status.Ended {
		return errors.New("token was ended: sign in again")
	}
	if status.IssuedThroughCutoff(issuedAt) {
		return errors.New("every token of this user was ended: sign in again")
	}
	return nil
}
