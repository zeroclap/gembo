package accountdatacollector

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/zeroclap/gembo/internal/pkg/positionfeed"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const waitMax = 5 * time.Second

// venue is the calls of a private adapter that the position loop makes.
type venue struct {
	base.PrivateExchange

	stream   chan []base.ExchangePosition
	startErr error
	snapshot wsfeed.Snapshot

	mu   sync.Mutex
	rest []base.ExchangePosition
}

func (v *venue) Positions(context.Context) (<-chan []base.ExchangePosition, error) {
	return v.stream, v.startErr
}

func (v *venue) FetchPositions(context.Context) ([]base.ExchangePosition, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.rest, nil
}

func (v *venue) PositionStream() wsfeed.Snapshot { return v.snapshot }

func position(symbol, contracts string) base.ExchangePosition {
	return base.ExchangePosition{
		Symbol:    symbol,
		Side:      domain.PositionSideLong,
		Contracts: decimal.RequireFromString(contracts),
		MarkPrice: decimal.RequireFromString("50000"),
	}
}

// published is what reached Redis.
type published struct {
	mu         sync.Mutex
	events     []domain.ExchangePositionEvent
	channels   []string
	heartbeats []positionfeed.Heartbeat
	publishErr error
	setErr     error
}

func (p *published) publish(_ context.Context, channel string, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.publishErr != nil {
		return p.publishErr
	}
	var ev domain.ExchangePositionEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return err
	}
	p.events = append(p.events, ev)
	p.channels = append(p.channels, channel)
	return nil
}

func (p *published) set(_ context.Context, h positionfeed.Heartbeat) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.setErr != nil {
		return p.setErr
	}
	p.heartbeats = append(p.heartbeats, h)
	return nil
}

func (p *published) eventsFrom(source string) []domain.ExchangePositionEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []domain.ExchangePositionEvent
	for _, ev := range p.events {
		if ev.Source == source {
			out = append(out, ev)
		}
	}
	return out
}

func (p *published) lastHeartbeat() (positionfeed.Heartbeat, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.heartbeats) == 0 {
		return positionfeed.Heartbeat{}, false
	}
	return p.heartbeats[len(p.heartbeats)-1], true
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

func newCollector(out *published, logs *logBuffer) *Collector {
	return &Collector{
		logger:         slog.New(slog.NewTextHandler(logs, nil)),
		publish:        out.publish,
		setHeartbeat:   out.set,
		heartbeatEvery: 5 * time.Millisecond,
		feedConfig: positionfeed.Config{
			FloorInterval: 5 * time.Millisecond,
			FloorTimeout:  time.Second,
			Confirm:       2,
			ClosedFor:     time.Minute,
		},
	}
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

// runLoop starts the position loop of one credential; the test ends it.
func runLoop(t *testing.T, c *Collector, v *venue) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.positionLoop(ctx, "user-1", "cred-1", "bybit", v) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("positionLoop returned %v, want the cancellation", err)
			}
		case <-time.After(waitMax):
			t.Error("positionLoop did not return after cancel")
		}
	})
}

func TestPositionLoopPublishesStreamAndRESTEventsWithTheirSource(t *testing.T) {
	out := &published{}
	v := &venue{stream: make(chan []base.ExchangePosition, 4)}
	v.rest = []base.ExchangePosition{position("ETH/USDT:USDT", "2")}
	runLoop(t, newCollector(out, &logBuffer{}), v)

	v.stream <- []base.ExchangePosition{position("BTC/USDT:USDT", "0.1")}

	waitFor(t, "one event of each source", func() bool {
		return len(out.eventsFrom("stream")) >= 1 && len(out.eventsFrom("rest")) >= 1
	})
	stream, rest := out.eventsFrom("stream")[0], out.eventsFrom("rest")[0]
	if stream.Symbol != "BTC/USDT:USDT" || rest.Symbol != "ETH/USDT:USDT" {
		t.Errorf("stream event for %s, REST event for %s", stream.Symbol, rest.Symbol)
	}
	for _, ev := range []domain.ExchangePositionEvent{stream, rest} {
		if ev.UserID != "user-1" || ev.CredentialID != "cred-1" || ev.ExchangeID != "bybit" {
			t.Errorf("event identifies %q/%q/%q", ev.UserID, ev.CredentialID, ev.ExchangeID)
		}
		if age := time.Since(ev.Timestamp); ev.Timestamp.IsZero() || age > waitMax {
			t.Errorf("event timestamp %s", ev.Timestamp)
		}
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	for _, ch := range out.channels {
		if ch != rediskey.UserPositionStatePubSub("user-1", "bybit") {
			t.Errorf("published to %q", ch)
		}
	}
}

// The event's timestamp is when the positions were read, so that a consumer can
// tell an old reading from a new one however long it sat in Redis.
func TestAnEventCarriesTheTimeOfTheReadNotOfThePublish(t *testing.T) {
	readAt := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	u := positionfeed.Update{Source: positionfeed.SourceREST, At: readAt, Positions: []base.ExchangePosition{position("BTC/USDT:USDT", "1")}}

	ev := positionEvent("u", "c", "okx", u.Positions[0], u)

	if !ev.Timestamp.Equal(readAt) || ev.Source != "rest" {
		t.Errorf("timestamp %s, source %q", ev.Timestamp, ev.Source)
	}
	if ev.ExchangeID != "okx" || !ev.MarkPrice.Equal(decimal.RequireFromString("50000")) || !ev.Contracts.Equal(decimal.NewFromInt(1)) {
		t.Errorf("event %+v", ev)
	}
}

func TestAClosedPositionIsPublishedWithZeroContracts(t *testing.T) {
	out := &published{}
	c := newCollector(out, &logBuffer{})
	u := positionfeed.Update{
		Source:    positionfeed.SourceREST,
		At:        time.Now(),
		Positions: []base.ExchangePosition{{Symbol: "BTC/USDT:USDT", Side: domain.PositionSideNone}},
	}

	c.publishPositions(context.Background(), c.logger, "u", "c", "bybit", u)

	if len(out.events) != 1 || !out.events[0].Contracts.IsZero() || out.events[0].Side != domain.PositionSideNone {
		t.Errorf("events %+v", out.events)
	}
}

// One failed publish must not hold back the positions after it.
func TestAFailedPublishIsLoggedWithTheCredentialAndTheRestGoOn(t *testing.T) {
	logs := &logBuffer{}
	var mu sync.Mutex
	var sent []string
	c := newCollector(&published{}, logs)
	c.publish = func(_ context.Context, _ string, payload []byte) error {
		var ev domain.ExchangePositionEvent
		_ = json.Unmarshal(payload, &ev)
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, ev.Symbol)
		if ev.Symbol == "A/USDT:USDT" {
			return errors.New("redis down")
		}
		return nil
	}
	logger := c.logger.With("credential_id", "cred-1")

	c.publishPositions(context.Background(), logger, "u", "cred-1", "bybit", positionfeed.Update{
		Source: positionfeed.SourceStream, At: time.Now(),
		Positions: []base.ExchangePosition{position("A/USDT:USDT", "1"), position("B/USDT:USDT", "1")},
	})

	if len(sent) != 2 {
		t.Errorf("sent %v, want both", sent)
	}
	if got := logs.String(); !strings.Contains(got, "publish position event") || !strings.Contains(got, "credential_id=cred-1") {
		t.Errorf("log %q", got)
	}
}

func TestPositionLoopPublishesTheFeedsAgePerCredential(t *testing.T) {
	out := &published{}
	v := &venue{stream: make(chan []base.ExchangePosition, 4)}
	v.snapshot = wsfeed.Snapshot{Sessions: 2, Ended: 1, EndCause: "no data for 30m"}
	runLoop(t, newCollector(out, &logBuffer{}), v)

	v.stream <- nil // a message with no position: the stream is alive
	waitFor(t, "a heartbeat with both ages", func() bool {
		h, ok := out.lastHeartbeat()
		return ok && !h.StreamAt.IsZero() && !h.FloorAt.IsZero()
	})

	h, _ := out.lastHeartbeat()
	if h.UserID != "user-1" || h.CredentialID != "cred-1" || h.ExchangeID != "bybit" {
		t.Errorf("heartbeat identifies %q/%q/%q", h.UserID, h.CredentialID, h.ExchangeID)
	}
	if h.Stream.Sessions != 2 || h.Stream.EndCause != "no data for 30m" {
		t.Errorf("stream %+v, want what the adapter reported", h.Stream)
	}
	if age, ok := h.Age(time.Now()); !ok || age > waitMax {
		t.Errorf("age %s, %v", age, ok)
	}
}

// Before the first read the heartbeat is there and says never, which a reader
// takes as stale.
func TestTheFirstHeartbeatSaysNothingHasBeenRead(t *testing.T) {
	out := &published{}
	c := newCollector(out, &logBuffer{})
	c.heartbeatEvery = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.heartbeatLoop(ctx, c.logger, "u", "c", "okx", func() positionfeed.State { return positionfeed.State{} })
	}()
	waitFor(t, "the first heartbeat", func() bool { _, ok := out.lastHeartbeat(); return ok })
	cancel()
	<-done

	h, _ := out.lastHeartbeat()
	if _, ok := h.Age(time.Now()); ok {
		t.Errorf("heartbeat %+v has an age before any read", h)
	}
}

func TestAFailingHeartbeatWriteIsLoggedOnceAndTheLoopGoesOn(t *testing.T) {
	out := &published{setErr: errors.New("redis down")}
	logs := &logBuffer{}
	c := newCollector(out, logs)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	go func() {
		defer close(done)
		_ = c.heartbeatLoop(ctx, c.logger, "u", "c", "okx", func() positionfeed.State {
			mu.Lock()
			defer mu.Unlock()
			calls++
			return positionfeed.State{}
		})
	}()
	waitFor(t, "several attempts", func() bool { mu.Lock(); defer mu.Unlock(); return calls >= 5 })
	out.mu.Lock()
	out.setErr = nil
	out.mu.Unlock()
	waitFor(t, "a heartbeat once Redis is back", func() bool { _, ok := out.lastHeartbeat(); return ok })
	cancel()
	<-done

	if n := strings.Count(logs.String(), "publish position feed heartbeat"); n != 1 {
		t.Errorf("logged %d times, want once:\n%s", n, logs.String())
	}
}

func TestPositionLoopFailsWhenTheStreamCannotStart(t *testing.T) {
	out := &published{}
	v := &venue{stream: make(chan []base.ExchangePosition), startErr: errors.New("credentials required")}
	c := newCollector(out, &logBuffer{})

	err := c.positionLoop(context.Background(), "u", "c", "bybit", v)

	if err == nil || !strings.Contains(err.Error(), "start position watcher for bybit") ||
		!strings.Contains(err.Error(), "credentials required") {
		t.Errorf("err %v", err)
	}
}
