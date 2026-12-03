package wsfeed

import (
	"context"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

const (
	// dialWait is how long a socket that is still being dialled is waited for.
	// CCXT's own connection timeout is 10 s and its dial backoff up to 60 s.
	dialWait = 90 * time.Second
	// lateClient is when a discarded instance is looked at again for a client
	// an abandoned call opened after the first look.
	lateClient = 30 * time.Second
	// clientPoll is how often a new instance is looked at for its first client.
	clientPoll = 20 * time.Millisecond
)

// NewSession is the session of the streams that watch api, a fresh instance
// used for nothing else.
func NewSession(api *ccxt.BaseExchange, streams []Stream) Session {
	return Session{
		Streams: streams,
		Opened:  func(ctx context.Context) <-chan struct{} { return Opened(ctx, api) },
		Close:   func() { Discard(api) },
	}
}

// Opened returns a channel that is closed once a socket of api is open. CCXT
// makes the client on the first Watch call and has no hook for it, so it is
// looked for until ctx is done.
func Opened(ctx context.Context, api *ccxt.BaseExchange) <-chan struct{} {
	opened := make(chan struct{})
	go func() {
		ticker := time.NewTicker(clientPoll)
		defer ticker.Stop()
		for {
			for _, client := range clients(api) {
				connected, ok := client.Connected.(*ccxt.Future)
				if !ok {
					continue
				}
				select {
				case result := <-connected.Await():
					if result.Err == nil {
						close(opened)
					}
				case <-ctx.Done():
				}
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return opened
}

// Discard releases a CCXT instance that will not be used again. api.Close is
// not usable for that: it blocks forever on a client whose dial failed. Instead
// each socket that is connected, or connects later, is closed, and CCXT's own
// error path then fails the calls waiting on it and ends its goroutines. It
// does not block.
func Discard(api *ccxt.BaseExchange) {
	closeClients(api)
	time.AfterFunc(lateClient, func() { closeClients(api) })
}

// clients are api's WebSocket clients now.
func clients(api *ccxt.BaseExchange) []*ccxt.WSClient {
	api.WsClientsMu.Lock()
	defer api.WsClientsMu.Unlock()
	out := make([]*ccxt.WSClient, 0, len(api.Clients))
	for _, c := range api.Clients {
		if client, ok := c.(*ccxt.WSClient); ok {
			out = append(out, client)
		}
	}
	return out
}

func closeClients(api *ccxt.BaseExchange) {
	for _, client := range clients(api) {
		go closeWhenConnected(client)
	}
}

// closeWhenConnected closes client's socket once there is one. CCXT assigns the
// socket without a lock, before it resolves Connected, so it is only read after.
func closeWhenConnected(client *ccxt.WSClient) {
	connected, ok := client.Connected.(*ccxt.Future)
	if !ok {
		return
	}
	select {
	case result := <-connected.Await():
		if result.Err != nil {
			return
		}
	case <-time.After(dialWait):
		return
	}

	client.ConnectionMu.Lock()
	conn := client.Connection
	client.ConnectionMu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}
