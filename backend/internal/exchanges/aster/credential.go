package aster

import "github.com/zeroclap/gembo/internal/exchanges/base/agentwallet"

// Aster's private API takes two wallets (issue #243). The main account's wallet
// is who a request is about ("user"). An API wallet, made and approved by the
// account at asterdex.com/en/api-wallet, signs it ("signer", EIP-712).

// CheckCredential says what is wrong with an Aster credential, or nil: account
// is the main wallet's address (api_key) and agentKey the API wallet's private
// key (api_secret). The messages hold neither.
func CheckCredential(account, agentKey string) error {
	_, err := agentwallet.Address(account, agentKey)
	return err
}
