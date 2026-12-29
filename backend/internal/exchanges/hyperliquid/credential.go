package hyperliquid

import "github.com/zeroclap/gembo/internal/exchanges/base/agentwallet"

// Hyperliquid's private API takes two wallets (issue #246). The account's main
// wallet is who a read is about ("user"). An API wallet, which the venue also
// calls an agent, made and approved by the account at app.hyperliquid.xyz/API,
// signs every action, and the venue finds the account from the signature. It can
// trade and cannot withdraw.
//
// A read is about an address and is not signed, so one that works says nothing
// about the key. The first call that does is SetMarginMode, which comes before
// the orders of an open.

// CheckCredential says what is wrong with a Hyperliquid credential, or nil:
// account is the main wallet's address (api_key) and agentKey the API wallet's
// private key (api_secret). The messages hold neither.
func CheckCredential(account, agentKey string) error {
	_, err := agentwallet.Address(account, agentKey)
	return err
}
