package ccxtutil

import ccxt "github.com/ccxt/ccxt/go/v4"

// Handlers is a CCXT instance's own handlers, to embed in a type that replaces
// some of them and is then put in the instance's DerivedExchange.
//
// IDerivedExchange leaves out the handlers of what arrives on a socket: CCXT
// looks for those with a type assertion on DerivedExchange, and drops every
// frame whose handler it does not find. Embedding the interface alone would
// compile and receive nothing, so they are passed on here.
type Handlers struct {
	ccxt.IDerivedExchange
}

// HandleMessage passes on a JSON object, which nearly every message is.
func (h Handlers) HandleMessage(client ccxt.ClientInterface, message map[string]any) {
	switch venue := h.IDerivedExchange.(type) {
	case interface {
		HandleMessage(ccxt.ClientInterface, map[string]any)
	}:
		venue.HandleMessage(client, message)
	case interface {
		HandleMessage(ccxt.ClientInterface, any)
	}:
		venue.HandleMessage(client, message)
	}
}

// HandleListMessage passes on a JSON array.
func (h Handlers) HandleListMessage(client ccxt.ClientInterface, message []any) {
	if venue, ok := h.IDerivedExchange.(interface {
		HandleListMessage(ccxt.ClientInterface, []any)
	}); ok {
		venue.HandleListMessage(client, message)
	}
}

// HandleTextMessage passes on a text that is not JSON, such as a pong.
func (h Handlers) HandleTextMessage(client ccxt.ClientInterface, message string) {
	if venue, ok := h.IDerivedExchange.(interface {
		HandleTextMessage(ccxt.ClientInterface, string)
	}); ok {
		venue.HandleTextMessage(client, message)
	}
}

// HandleBinaryMessage passes on raw bytes.
func (h Handlers) HandleBinaryMessage(client ccxt.ClientInterface, message any) {
	if venue, ok := h.IDerivedExchange.(interface {
		HandleBinaryMessage(ccxt.ClientInterface, any)
	}); ok {
		venue.HandleBinaryMessage(client, message)
	}
}
