package aster

import (
	"maps"
	"strconv"
	"sync/atomic"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// uniqueNonce gives every signed request of a CCXT Aster instance its own nonce.
//
// Aster refuses a signed request whose nonce, a time in microseconds, its API
// wallet has used before. CCXT (4.5.92) takes the time in milliseconds and
// multiplies, so two requests in one millisecond, from two goroutines or two
// processes holding the same key, would share a nonce and one be refused.
//
// CCXT signs through the instance's DerivedExchange field, which holds the
// instance itself. Embedding it there keeps every other method, including the
// ones CCXT reaches by type assertion, and replaces Sign alone (as
// okx/signing.go does). A nonce among a request's parameters replaces the one
// CCXT would set, and is signed with the rest.
type uniqueNonce struct{ *ccxtpro.Aster }

// Sign signs as CCXT does, with a nonce of its own on a private request.
func (u uniqueNonce) Sign(path string, optionalArgs ...any) any {
	// The arguments are the API group, the method and the parameters.
	if len(optionalArgs) > 2 && isPrivateAPI(optionalArgs[0]) {
		params, ok := optionalArgs[2].(map[string]any)
		// Parameters of another type are left alone: dropping them would be worse
		// than sharing a nonce.
		if ok || optionalArgs[2] == nil {
			signed := maps.Clone(params)
			if signed == nil {
				signed = map[string]any{}
			}
			signed["nonce"] = strconv.FormatInt(nextNonce(), 10)
			optionalArgs = append([]any{optionalArgs[0], optionalArgs[1], signed}, optionalArgs[3:]...)
		}
	}
	return u.Aster.Sign(path, optionalArgs...)
}

// isPrivateAPI reports whether CCXT's API group of an endpoint is a signed one.
// Its generated endpoint methods pass the group as a list of one string.
func isPrivateAPI(api any) bool {
	var name string
	switch group := api.(type) {
	case string:
		name = group
	case []string:
		if len(group) > 0 {
			name = group[0]
		}
	case []any:
		if len(group) > 0 {
			name, _ = group[0].(string)
		}
	}
	return name == "fapiPrivate" || name == "sapiPrivate"
}

// lastNonce is the last nonce given out in this process.
var lastNonce atomic.Int64

// nextNonce is the time in microseconds, and later than any returned before.
func nextNonce() int64 {
	for {
		last := lastNonce.Load()
		next := max(time.Now().UnixMicro(), last+1)
		if lastNonce.CompareAndSwap(last, next) {
			return next
		}
	}
}
