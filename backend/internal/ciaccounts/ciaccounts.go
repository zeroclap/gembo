// Package ciaccounts reads the keys of the CI test accounts from the
// environment of the job that holds them (issues #72, #74).
//
// The values come from the job's secrets; no file is read, and nothing here
// stores or prints a key. Only the CI sub-accounts' keys belong in these
// variables.
package ciaccounts

import (
	"fmt"
	"slices"
	"strings"

	"github.com/zeroclap/gembo/internal/domain"
)

// keyVars names the environment variables that hold one venue's key. Aster's and
// Hyperliquid's two are wallets: the key is the account's main wallet address, and
// the secret the private key of an API wallet made for it, never of the main
// wallet.
type keyVars struct {
	apiKey, apiSecret, passphrase string
}

// Venues lists the venues that have a test account, in the order they are run.
var Venues = []string{"bybit", "binance", "okx", "aster", "hyperliquid", "whitebit"}

var venueKeys = map[string]keyVars{
	"bybit":       {apiKey: "CI_BYBIT_API_KEY", apiSecret: "CI_BYBIT_API_SECRET"},
	"binance":     {apiKey: "CI_BINANCE_API_KEY", apiSecret: "CI_BINANCE_API_SECRET"},
	"okx":         {apiKey: "CI_OKX_API_KEY", apiSecret: "CI_OKX_API_SECRET", passphrase: "CI_OKX_API_PASSPHRASE"},
	"aster":       {apiKey: "CI_ASTER_API_KEY", apiSecret: "CI_ASTER_API_SECRET"},
	"hyperliquid": {apiKey: "CI_HYPERLIQUID_API_KEY", apiSecret: "CI_HYPERLIQUID_API_SECRET"},
	"whitebit":    {apiKey: "CI_WHITEBIT_API_KEY", apiSecret: "CI_WHITEBIT_API_SECRET"},
}

// OnlyEnv narrows one run of a private command to some of its venues. The
// private CI's job names its venues in its arguments, which one run must not
// replace, so the workflow's venues input arrives in this variable.
const OnlyEnv = "PRIVATE_ONLY_VENUES"

// Narrow returns the venues of listed that only names, separated by commas, in
// the order of listed. A blank only leaves listed as it is. It can never add a
// venue: a name that is not listed is an error, and so is naming none, so that
// a mistake runs nothing instead of everything.
func Narrow(listed []string, only string) ([]string, error) {
	if strings.TrimSpace(only) == "" {
		return listed, nil
	}
	named := map[string]bool{}
	for _, id := range strings.Split(only, ",") {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		if !slices.Contains(listed, id) {
			return nil, fmt.Errorf("%s names %q, which is not a venue of this run (%s)", OnlyEnv, id, strings.Join(listed, ","))
		}
		named[id] = true
	}
	var out []string
	for _, id := range listed {
		if named[id] {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s names no venue", OnlyEnv)
	}
	return out, nil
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
