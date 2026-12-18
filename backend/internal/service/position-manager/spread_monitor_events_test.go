package positionmanager

// The spread monitor evaluates a position on the quotes of its legs (issue #251):
// what it subscribes to, when a quote is evaluated, and what the poll still does.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// fakeQuotes is a subscription whose messages a test sends, and whose channels it
// reads.
type fakeQuotes struct {
	mu     sync.Mutex
	msgs   chan *goredis.Message
	held   map[string]bool
	failed int // how many of the next Subscribe calls fail
}

func newFakeQuotes() *fakeQuotes {
	return &fakeQuotes{msgs: make(chan *goredis.Message, 1024), held: make(map[string]bool)}
}

func (f *fakeQuotes) Subscribe(_ context.Context, channels ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failed > 0 {
		f.failed--
		return errors.New("redis is not answering")
	}
	for _, ch := range channels {
		f.held[ch] = true
	}
	return nil
}

func (f *fakeQuotes) Unsubscribe(_ context.Context, channels ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range channels {
		delete(f.held, ch)
	}
	return nil
}

func (f *fakeQuotes) Channel(...goredis.ChannelOption) <-chan *goredis.Message { return f.msgs }
func (f *fakeQuotes) Close() error                                             { return nil }

// send is a ticker published on channel.
func (f *fakeQuotes) send(channel string) {
	f.msgs <- &goredis.Message{Channel: channel, Payload: "{}"}
}

// channels is what is subscribed to, in order.
func (f *fakeQuotes) channels() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.held))
	for ch := range f.held {
		out = append(out, ch)
	}
	slices.Sort(out)
	return out
}

// waitFor returns once cond holds, and fails the test if it does not within 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// channelsOf is the ticker channels of both legs of a spread position on the
// symbol, as the monitor subscribes to them, in order.
func channelsOf(symbol string, venues ...string) []string {
	var out []string
	for _, v := range venues {
		out = append(out, rediskey.TickerSymbolPubSub(v, symbol))
	}
	slices.Sort(out)
	return out
}

// countingMarket counts how often a ticker is read: an evaluation reads two.
type countingMarket struct {
	*mockMarketStore
	reads atomic.Int64
}

func (c *countingMarket) GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error) {
	c.reads.Add(1)
	return c.mockMarketStore.GetTicker(ctx, exchangeID, symbol)
}

// stepClock is a clock a test moves.
type stepClock struct{ t time.Time }

func (c *stepClock) now() time.Time          { return c.t }
func (c *stepClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// quotedFixture is a spreadFixture whose monitor holds a fake subscription, reads
// a clock the test moves, and counts its evaluations. It is not running: the test
// calls what the loop calls.
type quotedFixture struct {
	*spreadFixture
	feed   *fakeQuotes
	reads  *countingMarket
	clock  *stepClock
	starts time.Time
}

// the exit spread of a long on binance and a short on bybit.
var (
	targetMet    = []quote{{bid: "50000", ask: "50010"}, {bid: "50000", ask: "50010"}} // 0.02 %
	targetNotMet = []quote{{bid: "50000", ask: "50010"}, {bid: "50500", ask: "50510"}} // 1.01 %
)

func newQuotedFixture(target, stopLoss string, quotes []quote) *quotedFixture {
	f := newSpreadFixture(target, stopLoss)
	q := &quotedFixture{
		spreadFixture: f,
		feed:          newFakeQuotes(),
		reads:         &countingMarket{mockMarketStore: f.market},
		starts:        time.Now(),
	}
	q.clock = &stepClock{t: q.starts}
	f.monitor.store = q.reads
	f.monitor.sub = q.feed
	f.monitor.now = q.clock.now
	f.quotes(quotes[0], quotes[1])
	return q
}

// quotes moves the market.
func (q *quotedFixture) moveMarket(quotes []quote) { q.quotes(quotes[0], quotes[1]) }

// arrive is a quote of one of the venues, as the subscription delivers it.
func (q *quotedFixture) arrive(venue string) {
	q.monitor.quote(rediskey.TickerSymbolPubSub(venue, spreadSymbol))
}

// evaluations is how many times the monitor has read both quotes of a position.
func (q *quotedFixture) evaluations() int { return int(q.reads.reads.Load()) / 2 }

func (q *quotedFixture) evaluateQuoted() time.Time {
	return q.monitor.evaluateQuoted(context.Background())
}

func (q *quotedFixture) watch(p domain.Position) {
	q.monitor.apply(context.Background(), p)
}

// A quote of a leg is all it takes: no poll runs, and the position is closed
// because the message arrived.
func TestAQuoteThatReachesTheTargetClosesOnTheEventWithoutThePoll(t *testing.T) {
	ps := &closeSignaller{mockPositionStore: newMockPositionStore(), closing: make(chan domain.CloseReason, 1)}
	p := newSpreadPosition("pos-event")
	ps.positions[p.ID] = p
	tr := newTestTrader(ps)
	ms := newMockMarketStore()
	ms.setTicker("binance", spreadSymbol, dec("50000"), dec("50010"))
	ms.setTicker("bybit", spreadSymbol, dec("50500"), dec("50510")) // exit spread 1.01 %: not met
	sm := newSpreadMonitor(tr, ms)
	tr.spreadMonitor = sm
	sm.interval = time.Hour // the poll never comes
	feed := newFakeQuotes()
	sm.open = func(context.Context) channelSubscription { return feed }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.run(ctx) }()

	// The executor tells the monitor of a position that opened.
	sm.note(p)
	waitFor(t, "the legs' channels are subscribed", func() bool {
		return slices.Equal(feed.channels(), channelsOf(spreadSymbol, "binance", "bybit"))
	})
	time.Sleep(20 * time.Millisecond)
	select {
	case reason := <-ps.closing:
		t.Fatalf("closed on %s before any quote", reason)
	default:
	}

	// The market reaches the target, and the venue's ticker is published.
	ms.setTicker("bybit", spreadSymbol, dec("50000"), dec("50010"))
	feed.send(rediskey.TickerSymbolPubSub("bybit", spreadSymbol))

	select {
	case reason := <-ps.closing:
		if reason != domain.CloseReasonTargetReached {
			t.Errorf("reason %s, want target_reached", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the quote was never acted on")
	}
	waitFor(t, "the closed position's subscriptions are dropped", func() bool { return len(feed.channels()) == 0 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}

// Both legs quote at once, and a leg quotes again: that is one reading of the
// store, not three.
func TestTwoQuickQuotesAreOneEvaluation(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetNotMet)
	q.watch(*q.position)

	q.arrive("binance")
	q.arrive("bybit")
	q.arrive("binance")
	if next := q.evaluateQuoted(); !next.IsZero() {
		t.Errorf("something is still waiting, due %v", next.Sub(q.starts))
	}
	if got := q.evaluations(); got != 1 {
		t.Errorf("%d evaluations, want 1", got)
	}

	// Nothing is waiting any more: no quote, no evaluation.
	q.clock.advance(time.Second)
	q.evaluateQuoted()
	if got := q.evaluations(); got != 1 {
		t.Errorf("%d evaluations with no quote, want 1", got)
	}
}

// A position is evaluated at most once per interval. The quote that comes inside
// it is not dropped: it is read when the interval is over, so that the quote that
// crosses a threshold is never left to the poll.
func TestAQuoteInsideTheIntervalWaitsForItAndIsNotLost(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetNotMet)
	q.watch(*q.position)
	interval := q.monitor.minEval

	q.arrive("binance")
	q.evaluateQuoted()
	q.clock.advance(10 * time.Millisecond)
	q.arrive("bybit")
	q.moveMarket(targetMet) // what the second quote carries

	next := q.evaluateQuoted()
	if got := q.evaluations(); got != 1 {
		t.Fatalf("%d evaluations inside the interval, want 1", got)
	}
	if want := q.starts.Add(interval); !next.Equal(want) {
		t.Errorf("next due at +%v, want +%v", next.Sub(q.starts), interval)
	}
	q.wantOpen(t)

	q.clock.advance(interval)
	q.evaluateQuoted()
	if got := q.evaluations(); got != 2 {
		t.Errorf("%d evaluations once the interval is over, want 2", got)
	}
	q.wantClosing(t, domain.CloseReasonTargetReached)
}

func TestAQuoteOfAnotherSymbolEvaluatesNothing(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetMet)
	q.watch(*q.position)

	q.monitor.quote(rediskey.TickerSymbolPubSub("binance", "ETH/USDT:USDT"))
	q.monitor.quote(rediskey.TickerSymbolPubSub("okx", spreadSymbol))
	q.evaluateQuoted()

	if got := q.evaluations(); got != 0 {
		t.Errorf("%d evaluations, want none", got)
	}
	q.wantOpen(t)
}

// Both the target and the stop-loss are judged on the quote, by the function the
// poll uses.
func TestAQuoteReachingTheStopLossClosesWithItsReason(t *testing.T) {
	q := newQuotedFixture("0", "0.9", targetNotMet) // the exit spread is 1.01 %
	q.watch(*q.position)

	q.arrive("bybit")
	q.evaluateQuoted()

	q.wantClosing(t, domain.CloseReasonStopLoss)
}

// A quote the monitor cannot judge leaves the position open and says so, once.
func TestAQuoteOfAStaleLegLeavesThePositionOpenAndWarnsOnce(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetMet)
	q.quotes(quote{bid: "50000", ask: "50010", age: 11 * time.Second}, quote{bid: "50000", ask: "50010"})
	q.watch(*q.position)

	for range 3 {
		q.clock.advance(q.monitor.minEval)
		q.arrive("binance")
		q.evaluateQuoted()
	}

	q.wantOpen(t)
	if got := len(q.warnings(t)); got != 1 {
		t.Errorf("%d warnings, want 1", got)
	}
}

// What the evaluation of a quote calls, the evaluation of the poll calls: the
// feed gate, the guard and the executor hold a close back from both.
func TestAHeldCloseIsAskedAgainByThePollAndNotByEveryQuote(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetMet)
	q.watch(*q.position)
	release := q.trader.holdPosition(q.position.ID) // its size is changing

	q.arrive("binance")
	q.evaluateQuoted()
	if got := q.evaluations(); got != 1 {
		t.Fatalf("%d evaluations, want 1", got)
	}
	q.wantOpen(t)

	for range 5 {
		q.clock.advance(100 * time.Millisecond)
		q.arrive("binance")
		q.arrive("bybit")
		q.evaluateQuoted()
	}
	if got := q.evaluations(); got != 1 {
		t.Errorf("%d evaluations while a close is held, want the 1 above", got)
	}

	// The poll asks again.
	release()
	q.monitor.checkPositions(context.Background())
	q.wantClosing(t, domain.CloseReasonTargetReached)
}

// Once the position is marked closing nothing about it is watched, so a second
// quote cannot ask for a second close.
func TestAPositionMarkedClosingIsNotWatchedAnyMore(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetMet)
	q.watch(*q.position)
	if got := q.feed.channels(); len(got) != 2 {
		t.Fatalf("subscribed to %v", got)
	}

	q.arrive("binance")
	q.evaluateQuoted()
	q.wantClosing(t, domain.CloseReasonTargetReached)

	if got := q.feed.channels(); len(got) != 0 {
		t.Errorf("still subscribed to %v", got)
	}
	before := q.evaluations()
	q.clock.advance(time.Second)
	q.arrive("binance")
	q.evaluateQuoted()
	if got := q.evaluations(); got != before {
		t.Errorf("%d more evaluations of a closing position", got-before)
	}
}

func TestAPositionThatClosesDropsItsSubscriptionAndANewOneAddsIt(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetNotMet)
	btc := *q.position
	eth := *newSpreadPosition("pos-eth", func(p *domain.Position) { p.Symbol = "ETH/USDT:USDT" })
	sameAsBTC := *newSpreadPosition("pos-btc-2")

	q.watch(btc)
	if got, want := q.feed.channels(), channelsOf(spreadSymbol, "binance", "bybit"); !slices.Equal(got, want) {
		t.Fatalf("subscribed to %v, want %v", got, want)
	}

	// A new position adds its own channels.
	q.watch(eth)
	want := append(channelsOf(spreadSymbol, "binance", "bybit"), channelsOf("ETH/USDT:USDT", "binance", "bybit")...)
	slices.Sort(want)
	if got := q.feed.channels(); !slices.Equal(got, want) {
		t.Fatalf("subscribed to %v, want %v", got, want)
	}

	// A position on the same symbol shares them: one that closes leaves them held.
	q.watch(sameAsBTC)
	btc.Status = domain.PositionStatusClosed
	q.watch(btc)
	if got := q.feed.channels(); !slices.Equal(got, want) {
		t.Errorf("subscribed to %v after one of two on a symbol closed, want %v", got, want)
	}
	sameAsBTC.Status = domain.PositionStatusClosed
	q.watch(sameAsBTC)
	if got, want := q.feed.channels(), channelsOf("ETH/USDT:USDT", "binance", "bybit"); !slices.Equal(got, want) {
		t.Errorf("subscribed to %v after both closed, want %v", got, want)
	}

	eth.Status = domain.PositionStatusClosed
	q.watch(eth)
	if got := q.feed.channels(); len(got) != 0 {
		t.Errorf("subscribed to %v with nothing open", got)
	}

	// A channel that was left is subscribed to again by a position that needs it.
	again := *newSpreadPosition("pos-again")
	q.watch(again)
	if got, want := q.feed.channels(), channelsOf(spreadSymbol, "binance", "bybit"); !slices.Equal(got, want) {
		t.Errorf("subscribed to %v for a new position on a symbol left earlier, want %v", got, want)
	}
}

// A position that nothing a quote says can close is not watched: one with only a
// max hold, one whose close failed, and one that is not a spread position.
func TestOnlyPositionsThatAQuoteCanCloseAreWatched(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetNotMet)
	onlyMaxHold := *newSpreadPosition("max-hold-only", func(p *domain.Position) {
		p.TargetSpreadPct, p.StopLossSpreadPct = dec("0"), dec("0")
	})
	failed := *newSpreadPosition("failed", func(p *domain.Position) { p.CloseReason = domain.CloseReasonFailed })
	funding := *newSpreadPosition("funding", func(p *domain.Position) { p.ArbitrageType = domain.ArbitrageTypeFunding })
	partial := *newSpreadPosition("partial", func(p *domain.Position) { p.Status = domain.PositionStatusPartiallyOpen })

	for _, p := range []domain.Position{onlyMaxHold, failed, funding} {
		q.watch(p)
	}
	if got := q.feed.channels(); len(got) != 0 {
		t.Errorf("subscribed to %v", got)
	}
	q.watch(partial)
	if got := q.feed.channels(); len(got) != 2 {
		t.Errorf("a partially open position is not watched: subscribed to %v", got)
	}
}

// What the executor tells the monitor is not the only thing it goes by.
func TestAMissedSubscriptionIsCorrectedByThePoll(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetNotMet)
	q.feed.failed = 1

	q.watch(*q.position) // the subscription fails
	if got := q.feed.channels(); len(got) != 0 {
		t.Fatalf("subscribed to %v although the call failed", got)
	}

	q.monitor.checkPositions(context.Background())
	if got, want := q.feed.channels(), channelsOf(spreadSymbol, "binance", "bybit"); !slices.Equal(got, want) {
		t.Errorf("subscribed to %v after the poll, want %v", got, want)
	}
}

func TestAPositionTheMonitorWasNeverToldOfIsWatchedAfterThePoll(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetNotMet)

	q.monitor.checkPositions(context.Background())

	if got, want := q.feed.channels(), channelsOf(spreadSymbol, "binance", "bybit"); !slices.Equal(got, want) {
		t.Errorf("subscribed to %v, want %v", got, want)
	}
}

func TestAPositionThatClosedUnnoticedIsDroppedByThePoll(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetNotMet)
	q.watch(*q.position)
	q.store.positions[q.position.ID] = func() *domain.Position {
		closed := *q.position
		closed.Status = domain.PositionStatusClosed
		return &closed
	}()

	q.monitor.checkPositions(context.Background())

	if got := q.feed.channels(); len(got) != 0 {
		t.Errorf("subscribed to %v for a closed position", got)
	}
	if len(q.monitor.watched) != 0 {
		t.Errorf("%d positions watched", len(q.monitor.watched))
	}
}

// A quote that is never delivered (the subscription dropped it, or was down) is
// found by the poll, which reads the store as a quote would.
func TestAQuoteThatNeverArrivesIsActedOnByThePoll(t *testing.T) {
	q := newQuotedFixture("0.5", "0", targetNotMet)
	q.watch(*q.position)
	q.moveMarket(targetMet) // and no message says so

	q.evaluateQuoted()
	q.wantOpen(t)

	q.monitor.checkPositions(context.Background())
	q.wantClosing(t, domain.CloseReasonTargetReached)
}

// Max hold depends on no price, and no quote ever arrives for it.
func TestMaxHoldStillFiresWithNoQuotes(t *testing.T) {
	ps := &closeSignaller{mockPositionStore: newMockPositionStore(), closing: make(chan domain.CloseReason, 1)}
	opened := time.Now().Add(-time.Minute)
	p := newSpreadPosition("pos-hold", func(p *domain.Position) {
		p.MaxHoldDuration, p.OpenedAt = 1, &opened
	})
	ps.positions[p.ID] = p
	tr := newTestTrader(ps)
	sm := newSpreadMonitor(tr, newMockMarketStore()) // no quote of either leg
	sm.interval = time.Millisecond
	feed := newFakeQuotes()
	sm.open = func(context.Context) channelSubscription { return feed }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.run(ctx) }()

	select {
	case reason := <-ps.closing:
		if reason != domain.CloseReasonTimeout {
			t.Errorf("reason %s, want timeout", reason)
		}
	case <-time.After(5 * time.Second):
		t.Error("the position was never closed")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}

// A subscription that ends leaves the poll running.
func TestTheEndOfTheSubscriptionLeavesThePoll(t *testing.T) {
	ps := &closeSignaller{mockPositionStore: newMockPositionStore(), closing: make(chan domain.CloseReason, 1)}
	p := newSpreadPosition("pos-poll")
	ps.positions[p.ID] = p
	tr := newTestTrader(ps)
	ms := newMockMarketStore()
	ms.setTicker("binance", spreadSymbol, dec("50000"), dec("50010"))
	ms.setTicker("bybit", spreadSymbol, dec("50000"), dec("50010"))
	sm := newSpreadMonitor(tr, ms)
	sm.interval = time.Millisecond
	feed := newFakeQuotes()
	sm.open = func(context.Context) channelSubscription { return feed }
	close(feed.msgs)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.run(ctx) }()

	select {
	case <-ps.closing:
	case <-time.After(5 * time.Second):
		t.Error("the poll stopped with the subscription")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}

// The executor tells the monitor when it writes a position as open and as closed.
func TestTheExecutorTellsTheMonitorWhenASpreadPositionOpensAndCloses(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	tr, _ := guardedTrader(ps, v, openSettings())
	sm := newSpreadMonitor(tr, tr.marketStore)
	tr.spreadMonitor = sm
	feed := newFakeQuotes()
	sm.sub = feed
	told := func(t *testing.T) domain.Position {
		t.Helper()
		select {
		case p := <-sm.notes:
			return p
		default:
			t.Fatal("the monitor was told nothing")
			return domain.Position{}
		}
	}

	opening := pendingPosition("opens", domain.SizeTypeQuantity, "0.01", "", 0)
	opening.ArbitrageType = domain.ArbitrageTypeSpread
	opening.TargetSpreadPct = dec("0.5")
	ps.positions[opening.ID] = opening
	if err := tr.executeOpen(context.Background(), opening.UserID, opening.ID); err != nil {
		t.Fatalf("open: %v", err)
	}
	got := told(t)
	if got.ID != opening.ID || got.Status != domain.PositionStatusOpen {
		t.Fatalf("told of %s as %s, want %s open", got.ID, got.Status, opening.ID)
	}
	sm.apply(context.Background(), got)
	if got, want := feed.channels(), channelsOf(limitsSymbol, "bybit", "okx"); !slices.Equal(got, want) {
		t.Errorf("subscribed to %v once open, want %v", got, want)
	}

	closing := heldPosition(domain.PositionStatusClosing)
	closing.ID = "closes"
	closing.ArbitrageType = domain.ArbitrageTypeSpread
	closing.TargetSpreadPct = dec("0.5")
	ps.positions[closing.ID] = closing
	sm.apply(context.Background(), *closing) // watched while it was open
	if err := tr.executeClose(context.Background(), closing.UserID, closing.ID); err != nil {
		t.Fatalf("close: %v", err)
	}
	got = told(t)
	if got.ID != closing.ID || got.Status != domain.PositionStatusClosed {
		t.Fatalf("told of %s as %s, want %s closed", got.ID, got.Status, closing.ID)
	}
	sm.apply(context.Background(), got)
	if _, ok := sm.watched[closing.ID]; ok {
		t.Error("the position that closed is still watched")
	}
	if _, ok := sm.watched[opening.ID]; !ok {
		t.Error("the position that opened is not watched")
	}
}

// A note that nobody has room for, or that is not about a spread position, does
// no harm, and a trader with no monitor takes none.
func TestNotesThatAreNotTakenAreLeftToThePoll(t *testing.T) {
	var none *SpreadMonitor
	none.note(newSpreadPosition("nobody"))

	tr := newTestTrader(newMockPositionStore())
	sm := newSpreadMonitor(tr, newMockMarketStore())
	funding := newSpreadPosition("funding", func(p *domain.Position) { p.ArbitrageType = domain.ArbitrageTypeFunding })
	sm.note(funding)
	if len(sm.notes) != 0 {
		t.Errorf("a funding position was noted")
	}
	for range 2 * spreadNotes {
		sm.note(newSpreadPosition("spread"))
	}
	if len(sm.notes) != spreadNotes {
		t.Errorf("%d notes held, want %d and no wait", len(sm.notes), spreadNotes)
	}
}
