// Package agentwallet checks the credential of a venue whose private API takes
// two wallets (Aster, Hyperliquid): the account's main wallet, which a request is
// about, and an API wallet the account has approved, which signs it.
//
// Gembo stores the main wallet's address as a credential's api_key and the API
// wallet's private key as its api_secret, and works out the API wallet's address
// from the key. The main wallet's private key is never wanted: it moves funds on
// chain, which no part of Gembo does.
package agentwallet

import (
	"errors"
	"regexp"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"
)

var walletAddress = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// Address is the address of the API wallet whose private key is agentKey
// (api_secret), for an account whose main wallet's address is account (api_key).
// The error says what is wrong with the two and holds neither.
func Address(account, agentKey string) (string, error) {
	if !walletAddress.MatchString(account) {
		return "", errors.New("api_key must be the main wallet's address: 0x and 40 hex digits")
	}
	// The parse error is not passed on: it can quote the key.
	key, err := crypto.HexToECDSA(strings.TrimPrefix(agentKey, "0x"))
	if err != nil {
		return "", errors.New("api_secret must be the API wallet's private key: 64 hex digits")
	}
	agent := crypto.PubkeyToAddress(key.PublicKey).Hex()
	if strings.EqualFold(agent, account) {
		return "", errors.New("api_secret is the private key of the wallet in api_key itself: " +
			"give the key of an API wallet, never of the main wallet")
	}
	return agent, nil
}
