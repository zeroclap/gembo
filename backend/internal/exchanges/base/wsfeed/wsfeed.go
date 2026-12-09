// Package wsfeed keeps CCXT WebSocket subscriptions running.
//
// A feed never reconnects a CCXT instance. CCXT's Go client cannot be relied on
// to recover a broken connection: a watch call that races the teardown registers
// on a dead client and never returns (issue #40), and a reconnect writes the
// instance's backoff state without a lock (issue #42). So one session is one
// fresh instance holding one WebSocket URL. When the connection fails or goes
// quiet the whole session is abandoned, blocked calls and all, and a new one is
// opened.
package wsfeed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// maxExamples bounds the stream names listed in one log line.
const maxExamples = 5

// Stream is one subscription of a session.
type Stream struct {
	// Name identifies the subscription in logs. A stream's history is kept
	// under it from one session to the next.
	Name string
	// Watch is a CCXT Watch* call: it blocks until the next update. It cannot
	// be cancelled, so a call still blocked when its session ends is abandoned.
	Watch func() (ccxt.Tickers, error)
	// Deliver hands an update on. It must return once ctx is done. It is never
	// called after Run has returned.
	Deliver func(ctx context.Context, update ccxt.Tickers)

	// next, when set by Watching, stands in for Watch and Deliver.
	next func(ctx context.Context) (func(context.Context), error)
}

// Watching is a Stream of any CCXT Watch* call, such as WatchPositions: watch
// blocks until the next update and deliver hands it on, under the same rules as
// Stream.Watch and Stream.Deliver.
func Watching[T any](name string, watch func() (T, error), deliver func(ctx context.Context, update T)) Stream {
	return Stream{
		Name: name,
		next: func(ctx context.Context) (func(context.Context), error) {
			update, err := ccxtutil.WatchWithContext(ctx, watch)
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context) { deliver(ctx, update) }, nil
		},
	}
}

// step waits for the stream's next update. It returns the call that hands the
// update on.
func (s Stream) step(ctx context.Context) (func(context.Context), error) {
	if s.next != nil {
		return s.next(ctx)
	}
	update, err := ccxtutil.WatchWithContext(ctx, s.Watch)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) { s.Deliver(ctx, update) }, nil
}

// Session is the streams of one fresh CCXT instance.
type Session struct {
	Streams []Stream
	// Opened, if set, returns a channel that is closed once the instance's
	// socket is open. It must stop watching for that when ctx is done.
	Opened func(ctx context.Context) <-chan struct{}
	// Close releases the instance. It must not block.
	Close func()
}

// To returns a Deliver that sends each update to out.
func To(out chan<- ccxt.Tickers) func(context.Context, ccxt.Tickers) {
	return func(ctx context.Context, update ccxt.Tickers) {
		select {
		case out <- update:
		case <-ctx.Done():
		}
	}
}

// Timing holds a feed's waits and limits. A zero field takes its default.
type Timing struct {
	// Warmup is the longest the first stream runs alone. The rest start sooner,
	// once the socket is open or that stream delivers. CCXT never returns the
	// calls that join a dial which then fails, so only one is made until then.
	Warmup time.Duration
	// Idle replaces a session that delivers nothing for this long.
	Idle time.Duration
	// Stall is how long a busy stream is silent before it counts as stalled,
	// and how long a stream may deliver nothing at all before that is logged.
	Stall time.Duration
	// StallRestart is the shortest time between two sessions replaced because
	// of stalled streams.
	StallRestart time.Duration
	// BusyUpdates and BusyInterval say which streams are busy: at least this
	// many updates, on average no further apart than this. Only a busy stream's
	// silence means anything.
	BusyUpdates  int64
	BusyInterval time.Duration
	// Reconnect and ReconnectMax bound the wait before a new session.
	Reconnect    time.Duration
	ReconnectMax time.Duration
	// Healthy is how long a session that delivered must last for the wait
	// before the next one to start over.
	Healthy time.Duration
	// Retry is the first wait after a stream's transient error.
	Retry time.Duration
	// Rejected and RejectedMax bound the wait after any other stream error.
	Rejected    time.Duration
	RejectedMax time.Duration
	// Check is how often idle and stalled streams are looked for.
	Check time.Duration
}

var defaults = Timing{
	// Longer than CCXT's 10 s dial timeout: a dial that is going to fail has
	// failed by then.
	Warmup: 15 * time.Second,
	Idle:   30 * time.Second,
	// Busy contracts do go quiet for minutes with nothing wrong (stock
	// contracts outside their market's hours), so a stall is judged late and
	// replaces a session rarely.
	Stall:        5 * time.Minute,
	StallRestart: 30 * time.Minute,
	BusyUpdates:  60,
	BusyInterval: 2 * time.Second,
	Reconnect:    ccxtutil.InitialBackoff,
	// Short enough that streams are back soon after a long outage ends.
	ReconnectMax: 10 * time.Second,
	Healthy:      30 * time.Second,
	Retry:        ccxtutil.InitialBackoff,
	Rejected:     30 * time.Second,
	RejectedMax:  5 * time.Minute,
	Check:        5 * time.Second,
}

func (t Timing) withDefaults() Timing {
	set := func(v *time.Duration, def time.Duration) {
		if *v == 0 {
			*v = def
		}
	}
	set(&t.Warmup, defaults.Warmup)
	set(&t.Idle, defaults.Idle)
	set(&t.Stall, defaults.Stall)
	set(&t.StallRestart, defaults.StallRestart)
	set(&t.BusyInterval, defaults.BusyInterval)
	set(&t.Reconnect, defaults.Reconnect)
	set(&t.ReconnectMax, defaults.ReconnectMax)
	set(&t.Healthy, defaults.Healthy)
	set(&t.Retry, defaults.Retry)
	set(&t.Rejected, defaults.Rejected)
	set(&t.RejectedMax, defaults.RejectedMax)
	set(&t.Check, defaults.Check)
	if t.BusyUpdates == 0 {
		t.BusyUpdates = defaults.BusyUpdates
	}
	return t
}

type feed struct {
	logger *slog.Logger
	timing Timing
	stats  *Stats
	redact func(string) string // applied to every error before it is logged or recorded

	mu        sync.Mutex
	histories map[string]*history

	// stallRestart is when a session was last replaced for stalled streams.
	// Only the goroutine running Run touches it.
	stallRestart time.Time
}

// history is what a stream has delivered across all sessions.
type history struct {
	since       time.Time    // first subscribed
	first, last atomic.Int64 // unix nanoseconds of the updates; 0 before one
	count       atomic.Int64
	stalled     atomic.Bool
	reported    bool // delivered nothing and was logged; owned by check
}

// delivered records an update and reports whether it ended a stall.
func (h *history) delivered(nanos int64) bool {
	h.first.CompareAndSwap(0, nanos)
	h.last.Store(nanos)
	h.count.Add(1)
	return h.stalled.Load() && h.stalled.CompareAndSwap(true, false)
}

// sessionState is what the current session has delivered.
type sessionState struct {
	started    time.Time
	last       atomic.Int64 // unix nanoseconds of the latest activity; 0 before an update
	delivering atomic.Int64 // streams inside Deliver now
	once       sync.Once
	first      chan struct{} // closed on the first update
}

func (s *sessionState) delivered(nanos int64) {
	s.last.Store(nanos)
	s.once.Do(func() { close(s.first) })
}

// Run keeps the streams of the sessions that open returns running until ctx is
// cancelled. No error ends it: a failed or quiet connection is replaced and a
// refused subscription is asked again, both with backoff. Each of those is
// logged at Warn or above, as is a stream that stops delivering.
func Run(ctx context.Context, logger *slog.Logger, timing Timing, open func() Session, opts ...Option) {
	f := &feed{logger: logger, timing: timing.withDefaults(), histories: make(map[string]*history)}
	for _, o := range opts {
		o(f)
	}
	backoff := f.timing.Reconnect

	for ctx.Err() == nil {
		session := open()
		started := time.Now()
		number := f.stats.started(started)
		delivered, cause := f.run(ctx, number, session)
		if session.Close != nil {
			session.Close()
		}
		if ctx.Err() != nil {
			return
		}
		f.stats.ended(number, time.Now(), f.text(cause))
		if delivered && time.Since(started) >= f.timing.Healthy {
			backoff = f.timing.Reconnect
		}
		// The jitter keeps connections that failed together from dialling together.
		wait := backoff + rand.N(backoff/2+1)
		f.logger.Warn("websocket session ended, reconnecting",
			"error", f.text(cause),
			"streams", len(session.Streams),
			"backoff", wait,
		)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = ccxtutil.NextBackoff(backoff, f.timing.ReconnectMax)
	}
}

// run drives one session, the number'th, until it fails or ctx is cancelled. It
// reports whether anything was delivered and why the session ended, and returns
// only after the stream goroutines have.
func (f *feed) run(ctx context.Context, number int64, session Session) (bool, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	state := &sessionState{started: time.Now(), first: make(chan struct{})}
	var wg sync.WaitGroup
	start := func(stream Stream) {
		h := f.history(stream.Name)
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.stream(ctx, cancel, state, h, stream)
		}()
	}

	if len(session.Streams) > 0 {
		start(session.Streams[0])
		var opened <-chan struct{}
		if session.Opened != nil {
			opened = session.Opened(ctx)
			go f.stats.watchOpened(ctx, number, opened)
		}
		select {
		case <-opened:
		case <-state.first:
		case <-time.After(f.timing.Warmup):
		case <-ctx.Done():
		}
		if ctx.Err() == nil {
			for _, stream := range session.Streams[1:] {
				start(stream)
			}
		}
	}

	f.watchdog(ctx, cancel, state, session.Streams)
	wg.Wait()
	return state.last.Load() != 0, context.Cause(ctx)
}

// text is err as it may be logged.
func (f *feed) text(err error) string {
	if err == nil {
		return ""
	}
	if f.redact != nil {
		return f.redact(err.Error())
	}
	return err.Error()
}

func (f *feed) history(name string) *history {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.histories[name]
	if !ok {
		h = &history{since: time.Now()}
		f.histories[name] = h
	}
	return h
}

// stream calls one stream's Watch until the session ends.
func (f *feed) stream(ctx context.Context, cancel context.CancelCauseFunc, state *sessionState, h *history, stream Stream) {
	retry, rejected := f.timing.Retry, f.timing.Rejected

	for ctx.Err() == nil {
		deliver, err := stream.step(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			now := time.Now()
			nanos := now.UnixNano()
			state.delivered(nanos)
			f.stats.delivered(now)
			if h.delivered(nanos) {
				f.logger.Info("stream resumed", "stream", stream.Name)
			}
			retry, rejected = f.timing.Retry, f.timing.Rejected
			state.delivering.Add(1)
			deliver(ctx)
			state.last.Store(time.Now().UnixNano())
			state.delivering.Add(-1)
			continue
		}
		if connectionLost(err) {
			cancel(fmt.Errorf("%s: %w", stream.Name, err))
			return
		}

		var wait time.Duration
		var panicked runtime.Error
		if ccxtutil.IsRetryable(err) && !errors.As(err, &panicked) {
			wait, retry = retry, ccxtutil.NextBackoff(retry, ccxtutil.MaxBackoff)
			f.logger.Warn("watch error, retrying", "stream", stream.Name, "error", f.text(err), "backoff", wait)
		} else {
			wait, rejected = rejected, ccxtutil.NextBackoff(rejected, f.timing.RejectedMax)
			f.logger.Error("watch failed, retrying later", "stream", stream.Name, "error", f.text(err), "backoff", wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// connectionLost reports whether err means that the connection failed, and not
// one subscription on it. CCXT returns a failed dial as the transport's own
// error and a recovered panic as a runtime.Error or an "Exception".
func connectionLost(err error) bool {
	var ccxtErr *ccxt.Error
	if errors.As(err, &ccxtErr) {
		switch ccxtErr.Type {
		case "NetworkError", "RequestTimeout", "ExchangeClosedByUser":
			return true
		}
		return false
	}
	var panicked runtime.Error
	return !errors.As(err, &panicked)
}

// watchdog ends the session when it delivers nothing, or when streams newly
// stall and no session was replaced for that lately. It returns once ctx is done.
func (f *feed) watchdog(ctx context.Context, cancel context.CancelCauseFunc, state *sessionState, streams []Stream) {
	ticker := time.NewTicker(f.timing.Check)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			latest := state.started
			if nanos := state.last.Load(); nanos != 0 {
				latest = time.Unix(0, nanos)
			}
			if quiet := now.Sub(latest); quiet >= f.timing.Idle {
				// Streams waiting for the consumer are not reading, so
				// their silence says nothing about the connection.
				if state.delivering.Load() > 0 {
					continue
				}
				cancel(fmt.Errorf("no data for %s", quiet.Round(time.Millisecond)))
				return
			}
			if f.check(now, state.started, streams) && now.Sub(f.stallRestart) >= f.timing.StallRestart {
				f.stallRestart = now
				cancel(errors.New("streams stalled"))
				return
			}
		}
	}
}

// check logs the streams that have newly stopped delivering, or have never
// delivered, and reports whether any newly stalled. A stream is reported once
// until it delivers again, so one that stays silent does not keep replacing
// the session.
func (f *feed) check(now, sessionStarted time.Time, streams []Stream) bool {
	var stalled, never []string
	for _, stream := range streams {
		h := f.history(stream.Name)
		count := h.count.Load()
		if count == 0 {
			if !h.reported && now.Sub(h.since) >= f.timing.Stall {
				h.reported = true
				never = append(never, stream.Name)
			}
			continue
		}
		first, last := time.Unix(0, h.first.Load()), time.Unix(0, h.last.Load())
		if count < f.timing.BusyUpdates || last.Sub(first)/time.Duration(max(count-1, 1)) > f.timing.BusyInterval {
			continue
		}
		// A new session gets the full wait to deliver.
		if sessionStarted.After(last) {
			last = sessionStarted
		}
		if now.Sub(last) >= f.timing.Stall && !h.stalled.Swap(true) {
			stalled = append(stalled, stream.Name)
		}
	}

	if len(never) > 0 {
		f.logger.Warn("streams have delivered nothing since subscribing",
			"count", len(never),
			"streams", never[:min(len(never), maxExamples)],
		)
	}
	if len(stalled) > 0 {
		f.logger.Warn("streams stalled",
			"count", len(stalled),
			"streams", stalled[:min(len(stalled), maxExamples)],
			"silent_for", f.timing.Stall,
		)
	}
	return len(stalled) > 0
}
