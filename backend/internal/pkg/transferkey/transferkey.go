// Package transferkey seals the API keys that may move money (issue #384).
//
// Such a key is apart from the trading and the read-only keys. It is sealed with
// HPKE (RFC 9180) to a public key, so that whoever stores one, the api, cannot
// open it again: only the holder of the private key, wallet-manager, can, with
// internal/pkg/transferkey/unseal, which nothing else links. Each sealed value is
// bound to its row, so that one user's cannot be put in place of another's.
package transferkey

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Secrets is what a venue client is built from.
type Secrets struct {
	APIKey     string `json:"api_key"`
	APISecret  string `json:"api_secret"`
	Passphrase string `json:"passphrase,omitempty"`
}

// Binding is the row a sealed value belongs to.
type Binding struct{ ID, UserID, AccountID, ExchangeID string }

// Info is what the sealing is bound to.
func (b Binding) Info() []byte {
	return []byte(strings.Join([]string{"gembo transfer key v1", b.ID, b.UserID, b.AccountID, b.ExchangeID}, "\x00"))
}

func (b Binding) complete() bool {
	return b.ID != "" && b.UserID != "" && b.AccountID != "" && b.ExchangeID != ""
}

// The suite: X25519, HKDF-SHA256 and AES-256-GCM.
func kem() hpke.KEM { return hpke.DHKEM(ecdh.X25519()) }

// KeyBytes is the size of a public and of a private key.
const KeyBytes = 32

// DecodeKey is a key as configuration states it: 32 bytes in base64.
func DecodeKey(encoded string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, errors.New("it is not base64")
	}
	if len(raw) != KeyBytes {
		return nil, fmt.Errorf("it must decode to %d bytes, not %d", KeyBytes, len(raw))
	}
	return raw, nil
}

// GenerateKeyPair makes a new pair, both in base64.
func GenerateKeyPair() (public, private string, err error) {
	k, err := kem().GenerateKey()
	if err != nil {
		return "", "", fmt.Errorf("generate a key pair: %w", err)
	}
	b, err := k.Bytes()
	if err != nil {
		return "", "", fmt.Errorf("generate a key pair: %w", err)
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()), base64.StdEncoding.EncodeToString(b), nil
}

// Sealer seals keys to one public key.
type Sealer struct{ public hpke.PublicKey }

// NewSealer reads the public key.
func NewSealer(public string) (*Sealer, error) {
	raw, err := DecodeKey(public)
	if err != nil {
		return nil, fmt.Errorf("transfer keys public key: %w", err)
	}
	pk, err := kem().NewPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("transfer keys public key: %w", err)
	}
	return &Sealer{pk}, nil
}

// Seal seals the secrets of the row b.
func (s *Sealer) Seal(b Binding, secrets Secrets) ([]byte, error) {
	if !b.complete() {
		return nil, errors.New("seal a transfer key: the row it belongs to is not named whole")
	}
	plain, err := json.Marshal(secrets)
	if err != nil {
		return nil, fmt.Errorf("seal a transfer key: %w", err)
	}
	sealed, err := hpke.Seal(s.public, hpke.HKDFSHA256(), hpke.AES256GCM(), b.Info(), plain)
	if err != nil {
		return nil, fmt.Errorf("seal a transfer key: %w", err)
	}
	return sealed, nil
}
