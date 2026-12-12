// Package pacer spaces requests to a venue so that a budget of so many in so
// long is kept.
//
// The budget travels in the context of the call that makes the requests (With),
// and whatever sends one waits for its turn first (Wait). One call can send
// several requests, a paged read for example, and each of them counts.
package pacer

import (
	"context"
	"sync"
	"time"
)

// Pacer lets requests through one at a time, evenly spaced. It allows no
// bursts: a burst on top of the rate could exceed the budget within a window.
type Pacer struct {
	every time.Duration

	mu   sync.Mutex
	next time.Time // the earliest time the next request may be sent
}

// New returns a Pacer that lets at most requests through in any window of
// length per. Both must be positive.
func New(requests int, per time.Duration) *Pacer {
	// Rounded up: rounding down would let one more through.
	n := time.Duration(requests)
	return &Pacer{every: (per + n - 1) / n}
}

// Wait blocks until the next request may be sent, or ctx is done.
func (p *Pacer) Wait(ctx context.Context) error {
	p.mu.Lock()
	now := time.Now()
	at := p.next
	if at.Before(now) {
		at = now
	}
	p.next = at.Add(p.every)
	p.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if !at.After(now) {
		return nil
	}
	timer := time.NewTimer(at.Sub(now))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type contextKey struct{}

// With returns a context whose requests wait on p.
func With(ctx context.Context, p *Pacer) context.Context {
	return context.WithValue(ctx, contextKey{}, p)
}

// Wait waits on the Pacer of ctx before one request. A context without one
// does not wait.
func Wait(ctx context.Context) error {
	if p, ok := ctx.Value(contextKey{}).(*Pacer); ok {
		return p.Wait(ctx)
	}
	return ctx.Err()
}
