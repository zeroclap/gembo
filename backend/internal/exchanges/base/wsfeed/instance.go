package wsfeed

import (
	"context"
	"sync"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// NewSession is the session of the streams that watch api, a fresh instance
// used for nothing else and with no socket yet. Its Close ends the sockets but
// does not free the instance, which CCXT never does (cmd/reconnect-check's
// README, "Instances are never freed").
func NewSession(api *ccxt.BaseExchange, streams []Stream) Session {
	s := trackSockets(api)
	return Session{
		Streams: streams,
		Opened:  func(context.Context) <-chan struct{} { return s.opened },
		Close:   s.discard,
	}
}

// sockets is a CCXT instance's own handlers, but for the one CCXT calls when a
// socket opens, which records the socket. CCXT keeps its clients in a map only
// it can lock, so this is the way to know of them without a data race. A client
// that never gets a socket is never recorded: to log in to Binance's private
// stream, CCXT first makes one of those.
type sockets struct {
	ccxtutil.Handlers

	opened chan struct{} // closed once a socket is open

	mu        sync.Mutex
	open      []*ccxt.WSClient
	connected bool
	discarded bool
}

// trackSockets makes api record its sockets. A client's handlers are fixed when
// the client is made, so this is done before api opens any.
func trackSockets(api *ccxt.BaseExchange) *sockets {
	s := &sockets{Handlers: ccxtutil.Handlers{IDerivedExchange: api.DerivedExchange}, opened: make(chan struct{})}
	api.DerivedExchange = s
	return s
}

// OnConnected records client's socket, or closes it if the instance was
// discarded while it was being dialled.
func (s *sockets) OnConnected(client ccxt.ClientInterface, message any) {
	if ws, ok := client.(*ccxt.WSClient); ok {
		s.add(ws)
	}
	s.Handlers.OnConnected(client, message)
}

func (s *sockets) add(ws *ccxt.WSClient) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.discarded {
		go ws.Close()
		return
	}
	s.open = append(s.open, ws)
	if !s.connected {
		s.connected = true
		close(s.opened)
	}
}

// discard releases the instance, which will not be used again. Each socket that
// is open, or opens later, is closed, and CCXT's own error path then fails the
// calls waiting on it. It does not block: CCXT closes a socket only after a
// write in progress on it, which can take as long as the network does.
func (s *sockets) discard() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discarded = true
	for _, ws := range s.open {
		go ws.Close()
	}
	s.open = nil
}
