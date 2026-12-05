package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExchangeCredentialJSONCarriesNoSecret(t *testing.T) {
	out, err := json.Marshal(ExchangeCredential{
		ID: "cred-1", APIKey: "the-key", APISecret: "the-secret", Passphrase: "the-passphrase",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"the-key", "the-secret", "the-passphrase"} {
		if strings.Contains(string(out), value) {
			t.Errorf("encoded credential holds %q: %s", value, out)
		}
	}
}
