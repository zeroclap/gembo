// Package ciaccounts reads the keys of the CI test accounts from the
// environment of the job that holds them (issues #72, #74).
//
// The values come from the job's secrets; no file is read, and nothing here
// stores or prints a key. Only the CI sub-accounts' keys belong in these
// variables.
package ciaccounts

import (
	"strings"

	"github.com/zeroclap/gembo/internal/domain"
)

// keyVars names the environment variables that hold one venue's key. Aster's two
// are wallets: the key is the account's main wallet address, and the secret the
// private key of an API wallet made for it, never of the main wallet.
type keyVars struct {
	apiKey, apiSecret, passphrase string
}

// Venues lists the venues that have a test account, in the order they are run.
var Venues = []string{"bybit", "binance", "okx", "aster"}

var venueKeys = map[string]keyVars{
	"bybit":   {apiKey: "CI_BYBIT_API_KEY", apiSecret: "CI_BYBIT_API_SECRET"},
	"binance": {apiKey: "CI_BINANCE_API_KEY", apiSecret: "CI_BINANCE_API_SECRET"},
	"okx":     {apiKey: "CI_OKX_API_KEY", apiSecret: "CI_OKX_API_SECRET", passphrase: "CI_OKX_API_PASSPHRASE"},
	"aster":   {apiKey: "CI_ASTER_API_KEY", apiSecret: "CI_ASTER_API_SECRET"},
}

// Known reports whether a venue has a test account.
func Known(id string) bool {
	_, ok := venueKeys[id]
	return ok
}

// Credential reads one venue's key, and reports whether every part is there.
func Credential(id string, getenv func(string) string) (domain.ExchangeCredential, bool) {
	// A secret stored from `echo` ends in a newline, which no key does.
	read := func(name string) string { return strings.TrimRight(getenv(name), "\r\n") }

	vars := venueKeys[id]
	cred := domain.ExchangeCredential{
		ID:         id,
		ExchangeID: id,
		APIKey:     read(vars.apiKey),
		APISecret:  read(vars.apiSecret),
	}
	complete := cred.APIKey != "" && cred.APISecret != ""
	if vars.passphrase != "" {
		cred.Passphrase = read(vars.passphrase)
		complete = complete && cred.Passphrase != ""
	}
	return cred, complete
}
