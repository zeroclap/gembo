package wsfeed

import (
	"context"
	"sync"
	"time"
)

// Option changes how Run behaves.
type Option func(*feed)

// WithStats makes Run record what its sessions do in s.
func WithStats(s *Stats) Option { return func(f *feed) { f.stats = s } }

// WithRedactor makes Run pass the text of every error through redact before it
// is logged or recorded. A CCXT error can name the URL it failed on, and the
// URL of a private stream can carry a secret: Binance's has the listen key.
func WithRedactor(redact func(string) string) Option {
	return func(f *feed) { f.redact = redact }
}

// Stats says what a feed's sessions have done. It is for a feed whose silence
// means nothing by itself, such as a position stream, where the only way to tell
// a replaced session from a quiet one is to count them. The zero value is ready
// for use, and every method may be called from any goroutine. A nil *Stats
// records nothing.
type Stats struct {
	mu sync.Mutex
	s  Snapshot
}

// Snapshot is what a Stats held at one moment.
type Snapshot struct {
	// Sessions is how many sessions have been started.
	Sessions int64 `json:"sessions"`
	// Started is when the latest session started, zero before the first.
	Started time.Time `json:"started"`
	// Opened is when the latest session's socket opened, zero until it has.
	Opened time.Time `json:"opened"`
	// Delivered is when any session last delivered an update, zero before the first.
	Delivered time.Time `json:"delivered"`
	// Ended is how many sessions have ended, and EndedAt and EndCause say when
	// and why the last one did.
	Ended    int64     `json:"ended"`
	EndedAt  time.Time `json:"ended_at"`
	EndCause string    `json:"end_cause,omitempty"`
}

// Snapshot returns what has been recorded so far.
func (s *Stats) Snapshot() Snapshot {
	if s == nil {
		return Snapshot{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.s
}

// started records a new session and returns its number, from 1.
func (s *Stats) started(at time.Time) int64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.s.Sessions++
	s.s.Started = at
	s.s.Opened = time.Time{}
	return s.s.Sessions
}

// watchOpened records when session number's socket opens. A session that ends
// first records nothing, and a late report never lands on the session after it.
func (s *Stats) watchOpened(ctx context.Context, number int64, opened <-chan struct{}) {
	if s == nil {
		return
	}
	select {
	case <-opened:
	case <-ctx.Done():
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.s.Sessions == number && ctx.Err() == nil {
		s.s.Opened = time.Now()
	}
}

func (s *Stats) delivered(at time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.s.Delivered = at
}

func (s *Stats) ended(number int64, at time.Time, cause string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.s.Sessions != number {
		return
	}
	s.s.Ended++
	s.s.EndedAt = at
	s.s.EndCause = cause
}
