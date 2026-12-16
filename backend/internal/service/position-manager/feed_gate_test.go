package positionmanager

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/positionfeed"
)

// These tests are for issue #68: no automatic order is started from a position
// feed that is not current, and the hold is warned about.

// feedFunc is a feedSource written as a function.
type feedFunc func(ctx context.Context, userID, credentialID string) (positionfeed.Heartbeat, bool, error)

func (f feedFunc) Heartbeat(ctx context.Context, userID, credentialID string) (positionfeed.Heartbeat, bool, error) {
	return f(ctx, userID, credentialID)
}

// currentFeeds is a gate to which every credential's feed is current. It is what
// the tests that are not about the feed run under.
func currentFeeds(logger *slog.Logger) *feedGate {
	return newFeedGate(feedFunc(func(_ context.Context, _, credentialID string) (positionfeed.Heartbeat, bool, error) {
		return positionfeed.Heartbeat{CredentialID: credentialID, FloorAt: time.Now()}, true, nil
	}), maxFeedAge, logger)
}

// staleFeeds is a gate to which no credential has a heartbeat: the collector is
// down, or has not started.
func staleFeeds(logger *slog.Logger) *feedGate {
	return newFeedGate(feedFunc(func(context.Context, string, string) (positionfeed.Heartbeat, bool, error) {
		return positionfeed.Heartbeat{}, false, nil
	}), maxFeedAge, logger)
}

type warnings struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *warnings) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *warnings) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *warnings) count() int {
	return strings.Count(w.String(), "position feed is not current")
}

func (w *warnings) logger() *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) }

var feedNow = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// gateAt is a gate on a clock the test moves. beats says what each credential's
// heartbeat is, by credential; a credential that is not in it has none.
func gateAt(w *warnings, now *time.Time, beats map[string]positionfeed.Heartbeat, err error) *feedGate {
	g := newFeedGate(feedFunc(func(_ context.Context, _, credentialID string) (positionfeed.Heartbeat, bool, error) {
		if err != nil {
			return positionfeed.Heartbeat{}, false, err
		}
		h, ok := beats[credentialID]
		return h, ok, nil
	}), maxFeedAge, w.logger())
	g.now = func() time.Time { return *now }
	return g
}

func beat(at time.Time) positionfeed.Heartbeat { return positionfeed.Heartbeat{FloorAt: at} }

func TestAPositionWhoseLegsHaveCurrentFeedsIsReady(t *testing.T) {
	w := &warnings{}
	now := feedNow
	g := gateAt(w, &now, map[string]positionfeed.Heartbeat{
		"cred-long":  beat(feedNow.Add(-10 * time.Second)),
		"cred-short": {StreamAt: feedNow.Add(-5 * time.Second)}, // the stream alone counts too
	}, nil)

	if !g.ready(context.Background(), newOpenPosition(), orderguard.PathAutoClose) {
		t.Error("held although both feeds are current")
	}
	if w.count() != 0 {
		t.Errorf("warned:\n%s", w.String())
	}
}

func TestAFeedThatIsNotCurrentHoldsThePositionAndIsWarnedAbout(t *testing.T) {
	tests := []struct {
		name   string
		beats  map[string]positionfeed.Heartbeat
		err    error
		mutate func(*domain.Position)
		venue  string
		cred   string
		reason string
	}{
		{
			name:   "no heartbeat for the short leg",
			beats:  map[string]positionfeed.Heartbeat{"cred-long": beat(feedNow)},
			venue:  "okx",
			cred:   "cred-short",
			reason: "nothing is reporting the feed",
		},
		{
			name: "the long leg's positions are too old",
			beats: map[string]positionfeed.Heartbeat{
				"cred-long":  beat(feedNow.Add(-maxFeedAge - time.Second)),
				"cred-short": beat(feedNow),
			},
			venue:  "bybit",
			cred:   "cred-long",
			reason: "older than",
		},
		{
			name: "a heartbeat that has read nothing",
			beats: map[string]positionfeed.Heartbeat{
				"cred-long":  {},
				"cred-short": beat(feedNow),
			},
			venue:  "bybit",
			cred:   "cred-long",
			reason: "no positions yet",
		},
		{
			name:   "redis cannot be read",
			err:    errors.New("connection refused"),
			venue:  "bybit",
			cred:   "cred-long",
			reason: "could not be read",
		},
		{
			name:   "a leg with no credential",
			beats:  map[string]positionfeed.Heartbeat{"cred-long": beat(feedNow), "cred-short": beat(feedNow)},
			mutate: func(p *domain.Position) { p.ShortCredentialID = "" },
			venue:  "okx",
			cred:   "",
			reason: "names no credential",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := &warnings{}
			now := feedNow
			g := gateAt(w, &now, tt.beats, tt.err)
			p := newOpenPosition()
			if tt.mutate != nil {
				tt.mutate(p)
			}

			if g.ready(context.Background(), p, orderguard.PathRebalance) {
				t.Fatal("ready although a feed is not current")
			}

			got := w.String()
			for _, want := range []string{"level=WARN", "exchange=" + tt.venue, "credential_id=" + tt.cred, tt.reason, "held=rebalance"} {
				if !strings.Contains(got, want) {
					t.Errorf("warning %q does not contain %q", got, want)
				}
			}
		})
	}
}

// The warning names the venue and the credential. Of the account it says nothing:
// not whose it is, nor what is held.
func TestTheWarningHoldsNoAccountData(t *testing.T) {
	w := &warnings{}
	now := feedNow
	g := gateAt(w, &now, nil, nil)
	p := newOpenPosition()
	p.LongFilledQty = dec("0.123456")

	g.ready(context.Background(), p, orderguard.PathAutoClose)

	for _, private := range []string{p.UserID, p.ID, p.Symbol, "0.123456", "50000"} {
		if strings.Contains(w.String(), private) {
			t.Errorf("warning holds %q:\n%s", private, w.String())
		}
	}
}

// The spread monitor asks every two seconds.
func TestAStaleFeedIsWarnedAboutOncePerMinutePerCredential(t *testing.T) {
	w := &warnings{}
	now := feedNow
	g := gateAt(w, &now, nil, nil)
	p := newOpenPosition()

	for range 20 {
		g.ready(context.Background(), p, orderguard.PathSpreadMonitor)
		now = now.Add(2 * time.Second)
	}
	// Two credentials, 40 s: one warning each.
	if got := w.count(); got != 2 {
		t.Errorf("%d warnings in 40 s for two credentials, want 2:\n%s", got, w.String())
	}

	now = now.Add(feedWarnEvery)
	g.ready(context.Background(), p, orderguard.PathSpreadMonitor)
	if got := w.count(); got != 4 {
		t.Errorf("%d warnings after a minute more, want 4", got)
	}
}

func TestOnlyTheStaleLegsCredentialIsWarnedAbout(t *testing.T) {
	w := &warnings{}
	now := feedNow
	g := gateAt(w, &now, map[string]positionfeed.Heartbeat{"cred-long": beat(feedNow)}, nil)

	g.ready(context.Background(), newOpenPosition(), orderguard.PathAutoClose)

	if w.count() != 1 || !strings.Contains(w.String(), "credential_id=cred-short") || strings.Contains(w.String(), "credential_id=cred-long") {
		t.Errorf("warnings:\n%s", w.String())
	}
}

func TestAnEventIsRecentWhileItIsNoOlderThanTheLimit(t *testing.T) {
	w := &warnings{}
	now := feedNow
	g := gateAt(w, &now, nil, nil)
	event := func(age time.Duration, source string) *domain.ExchangePositionEvent {
		return &domain.ExchangePositionEvent{
			ExchangeID: "bybit", CredentialID: "cred-long", Timestamp: feedNow.Add(-age), Source: source,
		}
	}

	if !g.recent(event(maxFeedAge, "stream")) {
		t.Error("an event of exactly the limit is not recent")
	}
	if g.recent(event(maxFeedAge+time.Second, "stream")) {
		t.Error("an event past the limit is recent")
	}
	if got := w.String(); !strings.Contains(got, "exchange=bybit") || !strings.Contains(got, "credential_id=cred-long") {
		t.Errorf("the old event was not warned about by venue and credential:\n%s", got)
	}
	// Made by position-manager's own REST read at startup: whatever its stamp, it
	// is not the collector's.
	if !g.recent(event(time.Hour, domain.PositionEventSourceReconcile)) {
		t.Error("a reconciliation event was held for its age")
	}
	// No stamp: of unknown age, and left to the feed check.
	if !g.recent(&domain.ExchangePositionEvent{}) {
		t.Error("an event with no time was held for its age")
	}
}

func TestANilGateHoldsEverythingItIsAskedAbout(t *testing.T) {
	var g *feedGate
	if g.ready(context.Background(), newOpenPosition(), orderguard.PathAutoClose) {
		t.Error("ready without a gate")
	}
	stamped := &domain.ExchangePositionEvent{Timestamp: feedNow}
	if g.recent(stamped) {
		t.Error("an event with a time was recent without a gate")
	}
	// What reconciliation read is not the feed's to hold.
	reconciled := &domain.ExchangePositionEvent{Timestamp: feedNow, Source: domain.PositionEventSourceReconcile}
	if !g.recent(reconciled) {
		t.Error("a reconciliation event was held without a gate")
	}
}

// A trader that is built, not constructed by a test, reads the collector's
// heartbeats from Redis.
func TestNewGivesTheTraderTheRedisFeedGate(t *testing.T) {
	tr := New(nil, newMockPositionStore(), nil, slog.New(slog.DiscardHandler), config.PositionManagerConfig{})
	if tr.feeds == nil || tr.feeds.maxAge != maxFeedAge {
		t.Fatalf("feeds %+v", tr.feeds)
	}
	if _, ok := tr.feeds.source.(redisFeed); !ok {
		t.Errorf("source is %T, want redisFeed", tr.feeds.source)
	}
}

// ---------------------------------------------------------------------------
// The reactor
// ---------------------------------------------------------------------------

// feedReactor is a reactor over one open position, long on bybit and short on okx.
type feedReactor struct {
	trader *Trader
	store  *mockPositionStore
	okx    *mockTradingExchange
	warns  *warnings
	p      *domain.Position
}

// newFeedReactor is a reactor whose feeds are the ones feeds makes.
func newFeedReactor(feeds func(*slog.Logger) *feedGate) *feedReactor {
	ps := newMockPositionStore()
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	okx := &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, &mockTradingExchange{id: "bybit"}, okx)
	w := &warnings{}
	tr.logger = w.logger()
	tr.feeds = feeds(tr.logger)
	return &feedReactor{trader: tr, store: ps, okx: okx, warns: w, p: p}
}

// closedOnBybit is the collector's report that the long leg is gone, read at.
func closedOnBybit(at time.Time) *domain.ExchangePositionEvent {
	return &domain.ExchangePositionEvent{
		ExchangeID: "bybit", CredentialID: "cred-long", UserID: "test-user-id", Symbol: "BTC/USDT:USDT",
		Contracts: dec("0"), MarkPrice: dec("51000"), Timestamp: at, Source: "stream",
	}
}

// reducedOnBybit is the report that half of the long leg is gone.
func reducedOnBybit(at time.Time) *domain.ExchangePositionEvent {
	e := closedOnBybit(at)
	e.Contracts = dec("0.05")
	return e
}

func (f *feedReactor) handle(t *testing.T, event *domain.ExchangePositionEvent) {
	t.Helper()
	if err := f.trader.handlePositionEvent(context.Background(), event); err != nil {
		t.Fatalf("handle: %v", err)
	}
}

func (f *feedReactor) orders() []mockOrderCall {
	f.okx.mu.Lock()
	defer f.okx.mu.Unlock()
	return append([]mockOrderCall(nil), f.okx.createdOrders...)
}

func (f *feedReactor) position() domain.Position {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	return *f.store.positions[f.p.ID]
}

func TestTheReactorStartsNoOrderFromAFeedThatIsNotCurrent(t *testing.T) {
	events := map[string]func(time.Time) *domain.ExchangePositionEvent{
		"a closure":       closedOnBybit,
		"a partial close": reducedOnBybit,
	}
	for name, event := range events {
		t.Run(name, func(t *testing.T) {
			f := newFeedReactor(staleFeeds)

			f.handle(t, event(time.Now()))

			if got := f.orders(); len(got) != 0 {
				t.Errorf("orders %v, want none", got)
			}
			if got := f.position(); got.Status != domain.PositionStatusOpen || got.ErrorMessage != "" {
				t.Errorf("status %s, message %q: a hold leaves the position open", got.Status, got.ErrorMessage)
			}
			if f.warns.count() == 0 {
				t.Fatalf("no warning:\n%s", f.warns.String())
			}
			// The warning is the gate's, and names the credentials of both legs.
			for _, want := range []string{"credential_id=cred-long", "credential_id=cred-short", "exchange=bybit", "exchange=okx"} {
				if !strings.Contains(f.warns.String(), want) {
					t.Errorf("warnings do not contain %q:\n%s", want, f.warns.String())
				}
			}
		})
	}
}

// What the event says is still recorded: it is recent. Only the order is held.
func TestAHeldReactionStillRecordsWhatTheEventSays(t *testing.T) {
	f := newFeedReactor(staleFeeds)

	f.handle(t, closedOnBybit(time.Now()))

	if got := f.position(); !got.LongMarkPrice.Equal(dec("51000")) {
		t.Errorf("long mark price %s, want 51000", got.LongMarkPrice)
	}
}

// The collector says a closure again for a while; the reaction that was held is
// made when the feed is current.
func TestTheReactionThatWasHeldIsMadeOnceTheFeedIsCurrent(t *testing.T) {
	f := newFeedReactor(staleFeeds)
	f.handle(t, closedOnBybit(time.Now()))
	if got := f.orders(); len(got) != 0 {
		t.Fatalf("orders %v while the feed was stale", got)
	}

	f.trader.feeds = currentFeeds(f.trader.logger)
	f.handle(t, closedOnBybit(time.Now()))

	if got := f.orders(); len(got) != 1 || got[0].side != "buy" {
		t.Errorf("orders %v, want one buy to close the short", got)
	}
	if got := f.position(); got.Status != domain.PositionStatusClosed {
		t.Errorf("status %s, want closed", got.Status)
	}
}

func TestTheReactorActsOnARecentEventWhenTheFeedIsCurrent(t *testing.T) {
	f := newFeedReactor(currentFeeds)

	f.handle(t, closedOnBybit(time.Now()))

	if got := f.orders(); len(got) != 1 {
		t.Errorf("orders %v, want one", got)
	}
	if f.warns.count() != 0 {
		t.Errorf("warned:\n%s", f.warns.String())
	}
}

// An event that sat in a queue says what the venue held then, not now.
func TestTheReactorDoesNothingOnAnEventThatIsOldEvenWhenTheFeedIsCurrent(t *testing.T) {
	f := newFeedReactor(currentFeeds)

	f.handle(t, closedOnBybit(time.Now().Add(-10*time.Minute)))

	if got := f.orders(); len(got) != 0 {
		t.Errorf("orders %v, want none", got)
	}
	got := f.position()
	if got.Status != domain.PositionStatusOpen || !got.LongMarkPrice.IsZero() {
		t.Errorf("status %s, long mark price %s: an old event must not be applied", got.Status, got.LongMarkPrice)
	}
	if !strings.Contains(f.warns.String(), "credential_id=cred-long") || !strings.Contains(f.warns.String(), "event older than") {
		t.Errorf("the old event was not warned about:\n%s", f.warns.String())
	}
}

// Reconciliation reads the venue itself when position-manager starts, and the
// feed has no say in what it found.
func TestTheReactorActsOnWhatReconciliationFoundWhateverTheFeed(t *testing.T) {
	f := newFeedReactor(staleFeeds)
	event := closedOnBybit(time.Now().Add(-time.Hour))
	event.Source = domain.PositionEventSourceReconcile

	f.handle(t, event)

	if got := f.orders(); len(got) != 1 {
		t.Errorf("orders %v, want one", got)
	}
}

// ---------------------------------------------------------------------------
// The spread monitor
// ---------------------------------------------------------------------------

func TestTheSpreadMonitorStartsNoCloseFromAFeedThatIsNotCurrent(t *testing.T) {
	reasons := map[string]func(*spreadFixture){
		"a target reached": func(f *spreadFixture) { f.evaluate() },
		"a stop-loss or a maximum hold": func(f *spreadFixture) {
			f.monitor.triggerClose(context.Background(), f.position, domain.CloseReasonTimeout, domain.ExitSnapshot{})
		},
	}
	for name, run := range reasons {
		t.Run(name, func(t *testing.T) {
			f := newSpreadFixture("0.5", "0")
			f.quotes(quote{bid: "50000", ask: "50010"}, quote{bid: "50000", ask: "50010"})
			w := &warnings{}
			f.trader.feeds = staleFeeds(w.logger())

			run(f)

			f.wantOpen(t)
			if got := f.store.positions[f.position.ID]; got.Status != domain.PositionStatusOpen || got.CloseReason != "" {
				t.Errorf("status %s, reason %q: a hold writes nothing to the position", got.Status, got.CloseReason)
			}
			if !strings.Contains(w.String(), "held=spread_monitor") || !strings.Contains(w.String(), "credential_id=cred-long") {
				t.Errorf("warnings:\n%s", w.String())
			}
		})
	}
}

func TestTheSpreadMonitorClosesAgainOnceTheFeedIsCurrent(t *testing.T) {
	f := newSpreadFixture("0.5", "0")
	f.quotes(quote{bid: "50000", ask: "50010"}, quote{bid: "50000", ask: "50010"})
	f.trader.feeds = staleFeeds(slog.New(slog.DiscardHandler))
	f.evaluate()
	f.wantOpen(t)

	f.trader.feeds = currentFeeds(slog.New(slog.DiscardHandler))
	f.evaluate()

	f.wantClosing(t, domain.CloseReasonTargetReached)
}
