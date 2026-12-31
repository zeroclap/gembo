// Package unseal opens the keys that internal/pkg/transferkey sealed. Only
// wallet-manager links it (TestOnlyWalletManagerCanOpenTransferKeys).
package unseal

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zeroclap/gembo/internal/pkg/transferkey"
)

// Opener opens keys sealed to one private key.
type Opener struct{ private hpke.PrivateKey }

// New reads the private key.
func New(private string) (*Opener, error) {
	raw, err := transferkey.DecodeKey(private)
	if err != nil {
		return nil, fmt.Errorf("transfer keys private key: %w", err)
	}
	k, err := hpke.DHKEM(ecdh.X25519()).NewPrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("transfer keys private key: %w", err)
	}
	return &Opener{k}, nil
}

// Open returns the secrets of the row b. A value of another row, or one sealed to
// another public key, does not open.
func (o *Opener) Open(b transferkey.Binding, sealed []byte) (transferkey.Secrets, error) {
	var out transferkey.Secrets
	plain, err := hpke.Open(o.private, hpke.HKDFSHA256(), hpke.AES256GCM(), b.Info(), sealed)
	if err != nil {
		// Not wrapped: nothing of the value belongs in a log.
		return out, errors.New("open a transfer key: it is not sealed to this private key, or is not of this row")
	}
	if err := json.Unmarshal(plain, &out); err != nil {
		return transferkey.Secrets{}, errors.New("open a transfer key: it does not hold a key")
	}
	return out, nil
}
