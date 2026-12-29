package aster

// Aster's private API takes two wallets (issue #243). The main account's wallet
// is who a request is about ("user"). An API wallet, made and approved by the
// account at asterdex.com/en/api-wallet, signs it ("signer", EIP-712). Gembo
// stores the main wallet's address as the credential's api_key and the API
// wallet's private key as its api_secret, and works out the API wallet's address
// from the key. The main wallet's private key is never wanted: it moves funds on
// chain, which no part of Gembo does.

import (
	"errors"
	"regexp"
	"strings"

	"github.com/ethereum/go-ethereum/crypto"
)

var walletAddress = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)

// CheckCredential says what is wrong with an Aster credential, or nil: account
// is the main wallet's address (api_key) and agentKey the API wallet's private
// key (api_secret). The messages hold neither.
func CheckCredential(account, agentKey string) error {
	_, err := agentAddress(account, agentKey)
	return err
}

// agentAddress is the address of the API wallet whose key agentKey is, for a
// credential that CheckCredential accepts.
func agentAddress(account, agentKey string) (string, error) {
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
