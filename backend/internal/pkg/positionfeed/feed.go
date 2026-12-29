// Package positionfeed keeps one credential's view of the positions its venue
// holds, from two sources, and says how recent that view is (issue #68).
//
//   - The stream is the venue's WebSocket subscription (Adapter.Positions, run
//     under wsfeed, which replaces a session that fails). It is fast and says
//     nothing when nothing changes, so by itself it cannot show that it is alive:
//     a stalled stream and a quiet account look the same.
//   - The floor is a REST read of every open position, once per FloorInterval. It
//     is slower and says what the venue holds at that moment. It also finds what
//     the stream does not say: Bybit's first stream message holds one position
//     however many are open, OKX sends no initial state at all, and Binance and
//     OKX report a closed position as an entry of zero contracts while a REST
//     read simply no longer lists it.
//
// How recent the view is, State.At, is the later of the last stream message and
// the last complete REST read. The floor bounds it: with the stream dead and REST
// working, the view is at most FloorInterval old, and the floor's reads reach the
// consumer as updates like any other. With both failing it grows, and whoever
// acts on the positions is expected to stop when it passes what it will accept
// (position-manager holds its automatic orders, see its feed gate).
//
// A position that the floor no longer lists is reported as closed (zero
// contracts) once Confirm reads in a row have missed it, so that one short or
// partial reply does not close a leg, and it keeps being reported for ClosedFor.
// The repeat is for the consumer that could not act on the first report. A
// closure reported once and lost, because the consumer was holding its orders
// while the feed was stale, would otherwise never be acted on.
//
// What this cannot see: a position that was already gone when the feed started,
// and one opened and closed between two reads without the stream saying so.
package positionfeed

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

// Defaults for a zero Config field.
const (
	DefaultFloorInterval = 15 * time.Second
	DefaultFloorTimeout  = 20 * time.Second
	DefaultConfirm       = 2
	DefaultClosedFor     = 5 * time.Minute

	// floorWarnEvery is how often a REST read that keeps failing is logged.
	floorWarnEvery = time.Minute
)

// Config sets a feed's timing. A zero field takes its default.
type Config struct {
	// FloorInterval is the time between two REST reads of the positions.
	FloorInterval time.Duration
	// FloorTimeout bounds one REST read.
	FloorTimeout time.Duration
	// Confirm is how many reads in a row must miss a position for it to count as
	// closed.
	Confirm int
	// ClosedFor is how long a closed position keeps being reported.
	ClosedFor time.Duration
}

func (c Config) withDefaults() Config {
	if c.FloorInterval <= 0 {
		c.FloorInterval = DefaultFloorInterval
	}
	if c.FloorTimeout <= 0 {
		c.FloorTimeout = DefaultFloorTimeout
	}
	if c.Confirm <= 0 {
		c.Confirm = DefaultConfirm
	}
	if c.ClosedFor <= 0 {
		c.ClosedFor = DefaultClosedFor
	}
	return c
}

// Source says which of the two a view came from.
type Source string

const (
	SourceStream Source = domain.PositionEventSourceStream
	SourceREST   Source = "rest"
)

// Update is one read of the positions.
type Update struct {
	Source Source
	// At is when the positions were read: for a REST read, when it was asked for,
	// so that the view is never taken for newer than it is.
	At time.Time
	// Positions are those the read found. A stream message holds what the venue
	// sent in it; a REST read holds every open position, and then each one that
	// was found closed, with zero contracts and no side.
	Positions []base.ExchangePosition
}

// Emit receives each update. It is called from more than one goroutine.
type Emit func(ctx context.Context, u Update)

// State is how recent a feed's view is.
type State struct {
	// StreamAt is when the stream last delivered a message, zero until it has.
	StreamAt time.Time
	// FloorAt is when the latest complete REST read was asked for, zero until
	// there has been one.
	FloorAt time.Time
	// Stream is what the stream's sessions have done, if the adapter reports it.
	Stream wsfeed.Snapshot
}

// At is when the view was last known to be current: the later of StreamAt and
// FloorAt. The zero time means never.
func (s State) At() time.Time {
	if s.StreamAt.After(s.FloorAt) {
		return s.StreamAt
	}
	return s.FloorAt
}

// Feed is one credential's positions.
type Feed struct {
	ex     base.PrivateExchange
	logger *slog.Logger
	cfg    Config
	now    func() time.Time

	mu       sync.Mutex
	streamAt time.Time
	floorAt  time.Time
	tracks   map[string]*track // by symbol

	// Only the goroutine that reads the floor touches these.
	floorFailing bool
	floorWarned  time.Time
}

// track is what the feed has seen of one symbol.
type track struct {
	open     bool
	misses   int       // consecutive REST reads that did not list it, while open
	closedAt time.Time // when it was found closed, while not open
}

// New returns a feed of ex's positions. logger need not name the credential: the
// caller's does.
func New(ex base.PrivateExchange, logger *slog.Logger, cfg Config) *Feed {
	return &Feed{
		ex:     ex,
		logger: logger,
		cfg:    cfg.withDefaults(),
		now:    time.Now,
		tracks: make(map[string]*track),
	}
}

// State says how recent the feed's view is.
func (f *Feed) State() State {
	f.mu.Lock()
	s := State{StreamAt: f.streamAt, FloorAt: f.floorAt}
	f.mu.Unlock()
	if r, ok := f.ex.(base.PositionStreamReporter); ok {
		s.Stream = r.PositionStream()
	}
	return s
}

// Run starts the stream and the floor and hands every update to emit until ctx is
// done. It returns an error only if the stream cannot be started. A stream that
// ends on its own is logged and the floor goes on.
func (f *Feed) Run(ctx context.Context, emit Emit) error {
	stream, err := f.ex.Positions(ctx)
	if err != nil {
		return fmt.Errorf("start position stream: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.floor(ctx, emit)
	}()
	f.consume(ctx, stream, emit)
	wg.Wait()
	return ctx.Err()
}

func (f *Feed) consume(ctx context.Context, stream <-chan []base.ExchangePosition, emit Emit) {
	for {
		select {
		case <-ctx.Done():
			return
		case positions, ok := <-stream:
			if !ok {
				if ctx.Err() == nil {
					f.logger.Error("position stream ended: only the REST read keeps the positions current")
				}
				return
			}
			at := f.now()
			f.mu.Lock()
			f.streamAt = at
			for _, p := range positions {
				f.noteStream(p, at)
			}
			f.mu.Unlock()
			emit(ctx, Update{Source: SourceStream, At: at, Positions: positions})
		}
	}
}

// noteStream records what a stream message says of a symbol. The caller holds mu.
func (f *Feed) noteStream(p base.ExchangePosition, at time.Time) {
	if p.Symbol == "" {
		return
	}
	t := f.track(p.Symbol)
	if p.Contracts.IsZero() {
		t.open, t.closedAt = false, at
		return
	}
	t.open, t.misses = true, 0
}

func (f *Feed) track(symbol string) *track {
	t, ok := f.tracks[symbol]
	if !ok {
		t = &track{}
		f.tracks[symbol] = t
	}
	return t
}

func (f *Feed) floor(ctx context.Context, emit Emit) {
	f.readFloor(ctx, emit)
	ticker := time.NewTicker(f.cfg.FloorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f.readFloor(ctx, emit)
		}
	}
}

// readFloor reads every open position over REST and emits what it found.
func (f *Feed) readFloor(ctx context.Context, emit Emit) {
	at := f.now()
	readCtx, cancel := context.WithTimeout(ctx, f.cfg.FloorTimeout)
	defer cancel()
	positions, err := ccxtutil.WatchWithContext(readCtx, func() ([]base.ExchangePosition, error) {
		return f.ex.FetchPositions(readCtx)
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		f.warnFloor(at, err)
		return
	}
	if f.floorFailing {
		f.logger.Info("REST read of the positions works again")
		f.floorFailing = false
	}

	update := f.applyFloor(positions, at)
	if len(update.Positions) > 0 {
		emit(ctx, update)
	}
}

// warnFloor logs a failed read the first time and then once per floorWarnEvery.
// The error text has its URLs cut down: a signed request's URL holds its
// signature.
func (f *Feed) warnFloor(at time.Time, err error) {
	if f.floorFailing && at.Sub(f.floorWarned) < floorWarnEvery {
		return
	}
	f.floorFailing, f.floorWarned = true, at
	f.logger.Warn("REST read of the positions failed",
		"error", ccxtutil.RedactURLs(err.Error()),
		"interval", f.cfg.FloorInterval,
	)
}

// applyFloor records a complete read made at at and returns the update it gives.
func (f *Feed) applyFloor(positions []base.ExchangePosition, at time.Time) Update {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.floorAt = at

	update := Update{Source: SourceREST, At: at}
	listed := make(map[string]bool, len(positions))
	for _, p := range positions {
		if p.Contracts.IsZero() {
			continue
		}
		listed[p.Symbol] = true
		t := f.track(p.Symbol)
		t.open, t.misses = true, 0
		update.Positions = append(update.Positions, p)
	}
	for symbol, t := range f.tracks {
		if listed[symbol] {
			continue
		}
		if t.open {
			if t.misses++; t.misses < f.cfg.Confirm {
				continue
			}
			t.open, t.closedAt = false, at
		}
		if at.Sub(t.closedAt) > f.cfg.ClosedFor {
			delete(f.tracks, symbol)
			continue
		}
		update.Positions = append(update.Positions, base.ExchangePosition{Symbol: symbol, Side: domain.PositionSideNone})
	}
	slices.SortStableFunc(update.Positions, func(a, b base.ExchangePosition) int {
		return strings.Compare(a.Symbol, b.Symbol)
	})
	return update
}
