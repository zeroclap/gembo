package positionfeed

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const waitMax = 5 * time.Second

// fakeExchange is the two calls of a private adapter that a feed makes. Any other
// call panics, which a feed must never make.
type fakeExchange struct {
	base.PrivateExchange

	stream   chan []base.ExchangePosition
	startErr error

	mu       sync.Mutex
	rest     func() ([]base.ExchangePosition, error)
	reads    int
	snapshot wsfeed.Snapshot
}

func newFake() *fakeExchange {
	return &fakeExchange{
		stream: make(chan []base.ExchangePosition, 16),
		rest:   func() ([]base.ExchangePosition, error) { return nil, nil },
	}
}

func (f *fakeExchange) Positions(context.Context) (<-chan []base.ExchangePosition, error) {
	return f.stream, f.startErr
}

func (f *fakeExchange) FetchPositions(context.Context) ([]base.ExchangePosition, error) {
	f.mu.Lock()
	f.reads++
	rest := f.rest
	f.mu.Unlock()
	return rest()
}

func (f *fakeExchange) PositionStream() wsfeed.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot
}

func (f *fakeExchange) setRest(rest func() ([]base.ExchangePosition, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rest = rest
}

func (f *fakeExchange) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func pos(symbol, contracts string) base.ExchangePosition {
	return base.ExchangePosition{
		Symbol:    symbol,
		Side:      domain.PositionSideLong,
		Contracts: decimal.RequireFromString(contracts),
	}
}

func quick() Config {
	return Config{FloorInterval: 5 * time.Millisecond, FloorTimeout: time.Second, Confirm: 2, ClosedFor: time.Minute}
}

// updates collects what a feed emits.
type updates struct {
	mu  sync.Mutex
	all []Update
}

func (u *updates) emit(_ context.Context, up Update) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.all = append(u.all, up)
}

func (u *updates) from(source Source) []Update {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []Update
	for _, up := range u.all {
		if up.Source == source {
			out = append(out, up)
		}
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitMax)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// run starts a feed and returns it with what it emits. The test ends it.
func run(t *testing.T, ex *fakeExchange, cfg Config) (*Feed, *updates, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	feed := New(ex, slog.New(slog.NewTextHandler(logs, nil)), cfg)
	got := &updates{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- feed.Run(ctx, got.emit) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Run returned %v, want the cancellation", err)
			}
		case <-time.After(waitMax):
			t.Error("Run did not return after cancel")
		}
	})
	return feed, got, logs
}

func TestStreamMessagesAreEmittedAndAgeTheStream(t *testing.T) {
	ex := newFake()
	feed, got, _ := run(t, ex, quick())
	if !feed.State().StreamAt.IsZero() {
		t.Fatal("the stream has an age before it has delivered")
	}

	ex.stream <- []base.ExchangePosition{pos("BTC/USDT:USDT", "0.1")}
	waitFor(t, "the stream update", func() bool { return len(got.from(SourceStream)) == 1 })

	up := got.from(SourceStream)[0]
	if len(up.Positions) != 1 || up.Positions[0].Symbol != "BTC/USDT:USDT" {
		t.Errorf("update %+v", up)
	}
	if st := feed.State(); !st.StreamAt.Equal(up.At) || st.At().Before(up.At) {
		t.Errorf("state %+v, want the stream's age to be %s", st, up.At)
	}

	// An empty message is a stream that is alive: it moves the age too.
	before := feed.State().StreamAt
	time.Sleep(2 * time.Millisecond)
	ex.stream <- nil
	waitFor(t, "an empty message", func() bool { return feed.State().StreamAt.After(before) })
}

func TestTheFloorReportsOpenPositionsAndKeepsTheViewCurrent(t *testing.T) {
	ex := newFake()
	ex.setRest(func() ([]base.ExchangePosition, error) {
		return []base.ExchangePosition{pos("BTC/USDT:USDT", "0.1"), pos("ETH/USDT:USDT", "2")}, nil
	})
	feed, got, _ := run(t, ex, quick())

	waitFor(t, "several REST reads", func() bool { return len(got.from(SourceREST)) >= 3 })

	up := got.from(SourceREST)[0]
	if len(up.Positions) != 2 {
		t.Fatalf("REST update has %d positions, want both open ones", len(up.Positions))
	}
	if st := feed.State(); st.FloorAt.IsZero() || !st.StreamAt.IsZero() {
		t.Errorf("state %+v: want a floor age and no stream age", st)
	}
}

// The case that a stream alone cannot show: it is silent, and may be dead.
// The REST read keeps the view at most one interval old.
func TestADeadStreamLeavesTheViewAsCurrentAsTheFloor(t *testing.T) {
	ex := newFake()
	cfg := quick()
	feed, _, _ := run(t, ex, cfg)

	waitFor(t, "five reads with a silent stream", func() bool { return ex.readCount() >= 5 })

	age := time.Since(feed.State().At())
	if age > time.Second { // generous: a slow machine, not a missing floor
		t.Errorf("the view is %s old with the stream silent and REST working", age)
	}
	if !feed.State().StreamAt.IsZero() {
		t.Error("a stream that never delivered has an age")
	}
}

func TestTheViewGrowsOldWhenTheStreamAndTheFloorBothFail(t *testing.T) {
	ex := newFake()
	feed, _, _ := run(t, ex, quick())
	waitFor(t, "a first read", func() bool { return !feed.State().FloorAt.IsZero() })

	ex.setRest(func() ([]base.ExchangePosition, error) { return nil, errors.New("venue down") })
	waitFor(t, "failing reads", func() bool { return ex.readCount() >= 10 })
	frozen := feed.State().FloorAt
	reads := ex.readCount()
	waitFor(t, "more failing reads", func() bool { return ex.readCount() >= reads+5 })

	if got := feed.State().FloorAt; !got.Equal(frozen) {
		t.Errorf("a failed read moved the floor's age from %s to %s", frozen, got)
	}
}

func TestAFailingFloorIsLoggedOnceWithoutURLsAndWhenItRecovers(t *testing.T) {
	ex := newFake()
	var mu sync.Mutex
	failing := true
	ex.setRest(func() ([]base.ExchangePosition, error) {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			return nil, errors.New("binance GET https://fapi.example.com/fapi/v2/positionRisk?signature=SECRET request timed out")
		}
		return nil, nil
	})
	_, _, logs := run(t, ex, quick())

	waitFor(t, "failing reads", func() bool { return ex.readCount() >= 6 })
	if n := strings.Count(logs.String(), "REST read of the positions failed"); n != 1 {
		t.Errorf("logged the failure %d times in a burst, want once:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), "SECRET") {
		t.Errorf("the log holds the signature:\n%s", logs.String())
	}

	mu.Lock()
	failing = false
	mu.Unlock()
	waitFor(t, "recovery to be logged", func() bool {
		return strings.Contains(logs.String(), "REST read of the positions works again")
	})
}

func TestRunFailsWhenTheStreamCannotStart(t *testing.T) {
	ex := newFake()
	ex.startErr = errors.New("credentials required")
	feed := New(ex, slog.New(slog.DiscardHandler), quick())

	err := feed.Run(context.Background(), func(context.Context, Update) {})

	if err == nil || !strings.Contains(err.Error(), "credentials required") {
		t.Errorf("err %v", err)
	}
	if ex.readCount() != 0 {
		t.Error("the floor ran without a stream")
	}
}

// The feed is told by the adapter how its sessions have done.
func TestStateCarriesTheAdaptersStreamSnapshot(t *testing.T) {
	ex := newFake()
	ex.snapshot = wsfeed.Snapshot{Sessions: 3, Ended: 2, EndCause: "no data for 30m"}
	feed := New(ex, slog.New(slog.DiscardHandler), quick())

	if got := feed.State().Stream; got.Sessions != 3 || got.EndCause != "no data for 30m" {
		t.Errorf("stream snapshot %+v", got)
	}
}

// A fake without the optional interface has no snapshot, which is no failure.
func TestStateWithoutAReporterHasNoSnapshot(t *testing.T) {
	type bare struct{ base.PrivateExchange }
	feed := New(bare{}, slog.New(slog.DiscardHandler), quick())
	if got := feed.State().Stream; got != (wsfeed.Snapshot{}) {
		t.Errorf("snapshot %+v", got)
	}
}

// ---- closed positions ----

var t0 = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

func newFeedAt(cfg Config) *Feed {
	return New(newFake(), slog.New(slog.DiscardHandler), cfg)
}

func symbols(u Update) []string {
	var out []string
	for _, p := range u.Positions {
		s := p.Symbol
		if p.Contracts.IsZero() {
			s += " (closed)"
		}
		out = append(out, s)
	}
	return out
}

func TestAPositionThatTheFloorStopsListingIsClosedAfterConfirmReads(t *testing.T) {
	f := newFeedAt(Config{Confirm: 2, ClosedFor: time.Minute})
	read := func(sec int, positions ...base.ExchangePosition) Update {
		return f.applyFloor(positions, t0.Add(time.Duration(sec)*time.Second))
	}

	if got := symbols(read(0, pos("BTC/USDT:USDT", "0.1"), pos("ETH/USDT:USDT", "1"))); len(got) != 2 {
		t.Fatalf("first read: %v", got)
	}
	// BTC is missed once: not closed, and nothing is reported for it.
	if got := symbols(read(15, pos("ETH/USDT:USDT", "1"))); len(got) != 1 || got[0] != "ETH/USDT:USDT" {
		t.Errorf("after one miss: %v", got)
	}
	// Missed again: closed.
	got := read(30, pos("ETH/USDT:USDT", "1"))
	if s := symbols(got); len(s) != 2 || s[0] != "BTC/USDT:USDT (closed)" || s[1] != "ETH/USDT:USDT" {
		t.Errorf("after two misses: %v", s)
	}
	if closed := got.Positions[0]; closed.Side != domain.PositionSideNone || !closed.Contracts.IsZero() {
		t.Errorf("closed entry %+v, want no side and no contracts", closed)
	}
	if got.Source != SourceREST || !got.At.Equal(t0.Add(30*time.Second)) {
		t.Errorf("update source %s at %s", got.Source, got.At)
	}
}

// A single short or partial reply must not close a leg.
func TestOneMissedReadIsNotAClosure(t *testing.T) {
	f := newFeedAt(Config{Confirm: 2, ClosedFor: time.Minute})
	f.applyFloor([]base.ExchangePosition{pos("BTC/USDT:USDT", "0.1")}, t0)
	f.applyFloor(nil, t0.Add(15*time.Second))
	back := f.applyFloor([]base.ExchangePosition{pos("BTC/USDT:USDT", "0.1")}, t0.Add(30*time.Second))
	again := f.applyFloor(nil, t0.Add(45*time.Second))

	if got := symbols(back); len(got) != 1 || got[0] != "BTC/USDT:USDT" {
		t.Errorf("when listed again: %v", got)
	}
	if got := symbols(again); len(got) != 0 {
		t.Errorf("one miss after a read that listed it reported %v", got)
	}
}

// What was reported once and not acted on is reported again, for a while.
func TestAClosureIsRepeatedForClosedForAndThenForgotten(t *testing.T) {
	f := newFeedAt(Config{Confirm: 1, ClosedFor: time.Minute})
	f.applyFloor([]base.ExchangePosition{pos("BTC/USDT:USDT", "0.1")}, t0)

	for _, sec := range []int{15, 30, 45, 60} {
		if got := symbols(f.applyFloor(nil, t0.Add(time.Duration(sec)*time.Second))); len(got) != 1 || got[0] != "BTC/USDT:USDT (closed)" {
			t.Errorf("at +%ds: %v, want the closure again", sec, got)
		}
	}
	if got := symbols(f.applyFloor(nil, t0.Add(76*time.Second))); len(got) != 0 {
		t.Errorf("after ClosedFor: %v, want it forgotten", got)
	}
	if len(f.tracks) != 0 {
		t.Errorf("%d symbols still tracked", len(f.tracks))
	}
}

// A venue that reports a closed position on the stream (Binance, OKX) has said so
// once. The floor says it again while the position is absent.
func TestAClosureTheStreamReportedIsRepeatedByTheFloor(t *testing.T) {
	f := newFeedAt(Config{Confirm: 2, ClosedFor: time.Minute})
	f.mu.Lock()
	f.noteStream(pos("BTC/USDT:USDT", "0.1"), t0)
	f.noteStream(base.ExchangePosition{Symbol: "BTC/USDT:USDT"}, t0.Add(5*time.Second)) // zero contracts
	f.mu.Unlock()

	got := f.applyFloor(nil, t0.Add(10*time.Second))

	if s := symbols(got); len(s) != 1 || s[0] != "BTC/USDT:USDT (closed)" {
		t.Errorf("floor after the stream's closure: %v", s)
	}
}

// If the floor still lists it, the stream's closure was wrong or stale.
func TestAPositionTheFloorStillListsIsNotReportedClosed(t *testing.T) {
	f := newFeedAt(Config{Confirm: 2, ClosedFor: time.Minute})
	f.mu.Lock()
	f.noteStream(base.ExchangePosition{Symbol: "BTC/USDT:USDT"}, t0)
	f.mu.Unlock()

	got := f.applyFloor([]base.ExchangePosition{pos("BTC/USDT:USDT", "0.1")}, t0.Add(time.Second))

	if s := symbols(got); len(s) != 1 || s[0] != "BTC/USDT:USDT" {
		t.Errorf("got %v, want the open position only", s)
	}
}

func TestAStreamMessageWithoutASymbolIsNotTracked(t *testing.T) {
	f := newFeedAt(Config{})
	f.mu.Lock()
	f.noteStream(base.ExchangePosition{}, t0)
	f.mu.Unlock()
	if len(f.tracks) != 0 {
		t.Errorf("tracked %d symbols", len(f.tracks))
	}
}

func TestAnEmptyFloorReadOfAnUntouchedFeedEmitsNothing(t *testing.T) {
	ex := newFake()
	_, got, _ := run(t, ex, quick())
	waitFor(t, "reads", func() bool { return ex.readCount() >= 4 })
	if n := len(got.from(SourceREST)); n != 0 {
		t.Errorf("%d REST updates for an account with nothing open", n)
	}
}

func TestConfigDefaults(t *testing.T) {
	c := Config{}.withDefaults()
	if c.FloorInterval != DefaultFloorInterval || c.FloorTimeout != DefaultFloorTimeout ||
		c.Confirm != DefaultConfirm || c.ClosedFor != DefaultClosedFor {
		t.Errorf("defaults %+v", c)
	}
	if got := (Config{Confirm: 1, FloorInterval: time.Second}).withDefaults(); got.Confirm != 1 || got.FloorInterval != time.Second {
		t.Errorf("set fields changed: %+v", got)
	}
}

func TestStateAtIsTheLaterOfTheTwo(t *testing.T) {
	if !(State{}).At().IsZero() {
		t.Error("a state with no read has an age")
	}
	if got := (State{StreamAt: t0, FloorAt: t0.Add(time.Second)}).At(); !got.Equal(t0.Add(time.Second)) {
		t.Errorf("got %s", got)
	}
	if got := (State{StreamAt: t0.Add(time.Second), FloorAt: t0}).At(); !got.Equal(t0.Add(time.Second)) {
		t.Errorf("got %s", got)
	}
}
