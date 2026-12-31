package transferkey_test

import (
	"bytes"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	"github.com/zeroclap/gembo/internal/pkg/transferkey/unseal"
)

func TestSealedKeyOpensForItsOwnRowAlone(t *testing.T) {
	public, private, err := transferkey.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := transferkey.NewSealer(public)
	if err != nil {
		t.Fatal(err)
	}
	row := transferkey.Binding{ID: "k1", UserID: "u1", AccountID: "a1", ExchangeID: "bybit"}
	want := transferkey.Secrets{APIKey: "the-key", APISecret: "the-secret", Passphrase: "the-phrase"}
	sealed, err := sealer.Seal(row, want)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{want.APIKey, want.APISecret, want.Passphrase} {
		if bytes.Contains(sealed, []byte(secret)) {
			t.Fatalf("the sealed value holds %q", secret)
		}
	}
	opener, err := unseal.New(private)
	if err != nil {
		t.Fatal(err)
	}
	got, err := opener.Open(row, sealed)
	if err != nil || got != want {
		t.Fatalf("Open = %v, %v", got, err)
	}

	others := map[string]transferkey.Binding{
		"another row":     {ID: "k2", UserID: "u1", AccountID: "a1", ExchangeID: "bybit"},
		"another user":    {ID: "k1", UserID: "u2", AccountID: "a1", ExchangeID: "bybit"},
		"another account": {ID: "k1", UserID: "u1", AccountID: "a2", ExchangeID: "bybit"},
		"another venue":   {ID: "k1", UserID: "u1", AccountID: "a1", ExchangeID: "okx"},
	}
	for name, other := range others {
		if _, err := opener.Open(other, sealed); err == nil {
			t.Errorf("opened as %s", name)
		}
	}

	// The public key, which the api holds, opens nothing, and neither does the
	// private key of another pair.
	_, otherPrivate, err := transferkey.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"the public key": public, "another private key": otherPrivate} {
		o, err := unseal.New(key)
		if err != nil {
			continue
		}
		if _, err := o.Open(row, sealed); err == nil {
			t.Errorf("opened with %s", name)
		}
	}
}

func TestBadKeysAndRowsAreRefused(t *testing.T) {
	for _, key := range []string{"", "not base64!", "c2hvcnQ="} {
		if _, err := transferkey.NewSealer(key); err == nil {
			t.Errorf("NewSealer(%q) succeeded", key)
		}
		if _, err := unseal.New(key); err == nil {
			t.Errorf("unseal.New(%q) succeeded", key)
		}
	}
	public, _, err := transferkey.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := transferkey.NewSealer(public)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sealer.Seal(transferkey.Binding{ID: "k1", UserID: "u1", AccountID: "a1"}, transferkey.Secrets{}); err == nil {
		t.Error("sealed for a row that is not named whole")
	}
}

// TestOnlyWalletManagerCanOpenTransferKeys holds the other half of the promise:
// no command but wallet-manager links the code that opens one.
func TestOnlyWalletManagerCanOpenTransferKeys(t *testing.T) {
	const unsealPackage = "github.com/zeroclap/gembo/internal/pkg/transferkey/unseal"
	out, err := exec.Command("go", "list", "github.com/zeroclap/gembo/cmd/...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	commands := strings.Fields(string(out))
	if !slices.Contains(commands, "github.com/zeroclap/gembo/cmd/wallet-manager") {
		t.Fatalf("there is no wallet-manager among %v", commands)
	}
	for _, command := range commands {
		deps, err := exec.Command("go", "list", "-deps", command).Output()
		if err != nil {
			t.Fatalf("go list -deps %s: %v", command, err)
		}
		links := slices.Contains(strings.Fields(string(deps)), unsealPackage)
		if want := strings.HasSuffix(command, "/cmd/wallet-manager"); links != want {
			t.Errorf("%s links the package that opens transfer keys: %t, want %t", command, links, want)
		}
	}
}
