// Package positionstream runs an account's position subscription for a private
// adapter (issue #68), under the rules the public streams follow (issues #40,
// #42): one session is one fresh CCXT instance, and a session that fails or goes
// quiet is thrown away and replaced, never reconnected.
//
// What differs from a ticker stream is what silence means. A busy ticker stream
// that stops is broken; a position stream that says nothing is an account whose
// positions have not changed. So nothing here judges a session by its silence
// for long, only as a last resort: CCXT's own ping-pong notices a dead
// connection (it fails the watch call with a timeout, and the session is
// replaced), and what the consumer must not do is read a quiet stream as a
// current one. That is the job of the REST read that runs beside the stream (see
// internal/pkg/positionfeed), which is why the stream alone says nothing about
// how recent the positions are.
//
// What a message holds is also less than a position: Bybit's first message holds
// one position however many are open, Binance's updates carry no mark price,
// liquidation price or margins and a leverage of 0, OKX sends no initial state
// and reports a closed net position as a zero short and a zero long (issue #41).
// None of that is repaired here. The REST read beside the stream gives the
// initial state and what is closed, and a consumer takes from a stream message
// only what the message says.
package positionstream

import (
	"context"
	"log/slog"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

// Idle is how long a session may deliver nothing before it is replaced when the
// caller sets no other. It is long on purpose: it is the backstop for a
// connection that is dead without CCXT having noticed, not a sign that the
// stream is healthy or not. Each replacement costs a login, and on Binance a new
// listen key whose keepalive timer CCXT may leave running on the abandoned
// instance, so a quiet account must not be replaced often.
const Idle = 30 * time.Minute

// Name is what the position stream is called in a feed's logs.
const Name = "positions"

// Source is one session's CCXT instance and its WatchPositions call.
type Source struct {
	// API is the fresh instance, used for nothing else. Its markets must have
	// been set from the adapter's own, so that the session does not load them.
	API *ccxt.BaseExchange
	// Watch is the instance's WatchPositions call: it blocks until the next
	// update and returns every position it holds.
	Watch func() ([]ccxt.Position, error)
}

// withIdle is timing with the position stream's Idle where none is set.
func withIdle(timing wsfeed.Timing) wsfeed.Timing {
	if timing.Idle == 0 {
		timing.Idle = Idle
	}
	return timing
}

// Run keeps the sessions that open returns running until ctx is cancelled and
// sends every update to out as the account's full set of positions, as the
// venue's stream states it. It records what the sessions do in stats, if set.
// Errors it logs have their URLs cut down to the host: a private stream's URL
// can hold a secret.
func Run(ctx context.Context, logger *slog.Logger, timing wsfeed.Timing, stats *wsfeed.Stats, open func() Source, out chan<- []base.ExchangePosition) {
	timing = withIdle(timing)
	deliver := func(ctx context.Context, positions []ccxt.Position) {
		eps := make([]base.ExchangePosition, 0, len(positions))
		for _, p := range positions {
			eps = append(eps, *base.MapPosition(p))
		}
		select {
		case out <- eps:
		case <-ctx.Done():
		}
	}
	wsfeed.Run(ctx, logger, timing, func() wsfeed.Session {
		src := open()
		return wsfeed.NewSession(src.API, []wsfeed.Stream{wsfeed.Watching(Name, src.Watch, deliver)})
	}, wsfeed.WithStats(stats), wsfeed.WithRedactor(ccxtutil.RedactURLs))
}
