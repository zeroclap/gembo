package kucoin

import (
	"fmt"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// messageGuard is a CCXT instance's own handlers, but for the one that reads
// each message off a socket.
type messageGuard struct {
	ccxt.IDerivedExchange
}

// guardMessages makes api fail a connection, instead of the process, on a
// message its handler panics on.
//
// CCXT's kucoinfutures handles an error message from KuCoin ("type": "error",
// or "result": false) by panicking with the error, on the goroutine that reads
// the socket, where nothing recovers it. CCXT's JavaScript rejects the client
// with the error instead; this does the same. The error is a NetworkError, so
// that the calls waiting on the connection return and wsfeed replaces the
// session: KuCoin's refusals of a subscription do not say which one they are,
// so no single call can be failed. A client's handler is fixed when the client
// is made, so this is done before api opens any.
func guardMessages(api *ccxtpro.Kucoinfutures) {
	api.DerivedExchange = messageGuard{api.DerivedExchange}
}

// HandleMessage passes message to the instance's handler and rejects every call
// waiting on client if the handler panics.
func (g messageGuard) HandleMessage(client any, message any) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if c, ok := client.(interface {
			Reject(err any, messageHash ...any)
		}); ok {
			c.Reject(ccxt.NetworkError(fmt.Sprintf("kucoin message: %v", r)))
		}
	}()
	g.IDerivedExchange.HandleMessage(client, message)
}
