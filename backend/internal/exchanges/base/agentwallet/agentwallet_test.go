package agentwallet

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

func TestAddress(t *testing.T) {
	const mainWallet = "0x1111111111111111111111111111111111111111"
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	secret := hex.EncodeToString(crypto.FromECDSA(key))
	own := crypto.PubkeyToAddress(key.PublicKey).Hex()

	for name, tc := range map[string]struct {
		account, secret, want string
	}{
		"good":                    {mainWallet, secret, ""},
		"good with 0x":            {mainWallet, "0x" + secret, ""},
		"no address":              {"", secret, "main wallet's address"},
		"a key as the address":    {"0x" + secret, secret, "main wallet's address"},
		"no key":                  {mainWallet, "", "API wallet's private key"},
		"an address as the key":   {mainWallet, mainWallet, "API wallet's private key"},
		"the main wallet's own":   {own, secret, "never of the main wallet"},
		"the same in other case":  {strings.ToLower(own), secret, "never of the main wallet"},
		"a key that is no number": {mainWallet, strings.Repeat("f", 64), "API wallet's private key"},
	} {
		got, err := Address(tc.account, tc.secret)
		switch {
		case tc.want == "" && (err != nil || got != own):
			t.Errorf("%s: got %s, %v", name, got, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want one saying %q", name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error holds the key", name)
		}
	}
}
