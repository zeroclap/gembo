package htx

import (
	"sync"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
)

// replyGuard is a CCXT instance's own handlers, but for how an error the venue
// sends is taken, in a REST reply or on the socket.
type replyGuard struct {
	ccxt.IDerivedExchange
}

// guardReplies makes every error HTX sends to api fail the call it answers. CCXT
// 4.5.92 gets both kinds wrong:
//
//   - Of the codes in a REST reply it raises only those in its own list, and hands
//     any other reply on, whose data is then missing and read as empty.
//   - An error message on the socket makes its handler panic, holding the client's
//     lock, on the goroutine that reads the socket. That goroutine then waits for
//     the lock to close the client, so nothing on the connection is read again: one
//     refused contract silences all of them, in every session that asks for it.
//
// A client's message handler is fixed when the client is made, so this is done
// before api opens any.
func guardReplies(api *ccxtpro.Htx) {
	api.DerivedExchange = replyGuard{api.DerivedExchange}
}

// success reports whether code, a reply's own, is not that of an error. A reply
// without one is judged by its other fields.
func success(code string) bool { return code == "" || code == "200" || code == "0" }

// HandleErrors asks the instance's own handler first, which gives a code it knows
// its type, and then raises whatever other code is not a success.
func (g replyGuard) HandleErrors(statusCode, statusText, url, method, responseHeaders any, responseBody string, response, requestHeaders, requestBody any) any {
	handled := g.IDerivedExchange.HandleErrors(statusCode, statusText, url, method, responseHeaders, responseBody, response, requestHeaders, requestBody)
	if reply, ok := response.(map[string]any); ok && !success(text(reply["code"])) {
		// CCXT takes an error from this handler as a panic, as its own raises.
		panic(ccxt.ExchangeError("htx " + responseBody))
	}
	return handled
}

// HandleMessage passes message to the instance's handler, unless it is an error.
// One that names a subscription fails the call waiting on it and forgets the
// subscription, so that a later call asks for it again. Any other fails every call
// on the connection, as a NetworkError, and wsfeed replaces the session.
func (g replyGuard) HandleMessage(client any, message any) {
	reply, _ := message.(map[string]any)
	if text(reply["status"]) != "error" && success(text(reply["code"])) && success(text(reply["err-code"])) {
		g.IDerivedExchange.HandleMessage(client, message)
		return
	}
	c, ok := client.(ccxt.ClientInterface)
	if !ok {
		return
	}
	reason := "htx message: " + text(message)
	if subscriptions, ok := c.GetSubscriptions().(*sync.Map); ok {
		if key, hash := subscriptionOf(subscriptions, text(reply["id"])); hash != "" {
			subscriptions.Delete(key)
			c.Reject(ccxt.ExchangeError(reason), hash)
			return
		}
	}
	c.Reject(ccxt.NetworkError(reason))
}

// subscriptionOf finds the subscription that was asked for with the request id:
// its key, and the hash of the calls that wait on it, "" when there is none.
func subscriptionOf(subscriptions *sync.Map, id string) (key any, hash string) {
	if id == "" {
		return nil, ""
	}
	subscriptions.Range(func(k, v any) bool {
		if s, ok := v.(map[string]any); ok && text(s["id"]) == id {
			key, hash = k, text(s["messageHash"])
			return false
		}
		return true
	})
	return key, hash
}
