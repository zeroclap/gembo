package htx

import (
	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// replyGuard is a CCXT instance's own handlers, but for how an error the venue
// sends is taken, in a REST reply or on the socket.
type replyGuard struct {
	ccxtutil.Handlers
}

// guardReplies makes every error HTX sends to api fail the call it answers. CCXT
// 4.5.99 passes over some of both kinds:
//
//   - Of the codes in a REST reply it raises only those in its own list, and hands
//     any other reply on, whose data is then missing and read as empty.
//   - An error message on the socket that names no subscription, or one nobody
//     waits for, is dropped, and the calls it was about wait for good. (4.5.92
//     panicked on every error message, holding the client's lock, which silenced
//     the connection.) Any other fails its calls with an ExchangeError, which
//     wsfeed does not take as a lost connection.
//
// A client's message handler is fixed when the client is made, so this is done
// before api opens any.
func guardReplies(api *ccxtpro.Htx) {
	api.DerivedExchange = replyGuard{ccxtutil.Handlers{IDerivedExchange: api.DerivedExchange}}
}

// success reports whether code, a reply's own, is not that of an error. A reply
// without one is judged by its other fields.
func success(code string) bool { return code == "" || code == "200" || code == "0" }

// HandleErrors asks the instance's own handler first, which gives a code it knows
// its type, and then raises whatever other code is not a success.
func (g replyGuard) HandleErrors(statusCode int64, statusText, url, method string, responseHeaders map[string]any, responseBody string, response any, requestHeaders map[string]any, requestBody *string) *bool {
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
func (g replyGuard) HandleMessage(client ccxt.ClientInterface, message map[string]any) {
	if text(message["status"]) != "error" && success(text(message["code"])) && success(text(message["err-code"])) {
		g.Handlers.HandleMessage(client, message)
		return
	}
	reason := "htx message: " + text(message)
	if key, hash := subscriptionOf(client.SubscriptionsSnapshot(), text(message["id"])); hash != "" {
		client.SubscriptionDel(key)
		client.Reject(ccxt.ExchangeError(reason), hash)
		return
	}
	client.Reject(ccxt.NetworkError(reason))
}

// subscriptionOf finds the subscription that was asked for with the request id:
// its key, and the hash of the calls that wait on it, "" when there is none.
func subscriptionOf(subscriptions map[string]any, id string) (key, hash string) {
	if id == "" {
		return "", ""
	}
	for k, v := range subscriptions {
		if s, ok := v.(map[string]any); ok && text(s["id"]) == id {
			return k, text(s["messageHash"])
		}
	}
	return "", ""
}
