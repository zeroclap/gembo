package positionstream

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

const waitMax = 5 * time.Second

func quick() wsfeed.Timing {
	return wsfeed.Timing{
		Warmup:       20 * time.Millisecond,
		Idle:         time.Hour,
		Stall:        time.Hour,
		StallRestart: time.Hour,
		Reconnect:    time.Millisecond,
		ReconnectMax: 5 * time.Millisecond,
		Healthy:      time.Hour,
		Retry:        time.Millisecond,
		Rejected:     time.Millisecond,
		RejectedMax:  5 * time.Millisecond,
		Check:        5 * time.Millisecond,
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

func position(symbol, side string, contracts float64) ccxt.Position {
	return ccxt.Position{Symbol: &symbol, Side: &side, Contracts: &contracts}
}

// session is one scripted CCXT session: what its WatchPositions does, call by
// call. A fresh instance backs each, as it does in production.
type venue struct {
	mu       sync.Mutex
	sessions int
	script   func(session, call int) ([]ccxt.Position, error)
	over     chan struct{}
}

func (v *venue) open() Source {
	v.mu.Lock()
	v.sessions++
	session := v.sessions
	v.mu.Unlock()
	calls := 0
	api := ccxtpro.NewBybit(nil)
	return Source{
		API: &api.BaseExchange,
		Watch: func() ([]ccxt.Position, error) {
			calls++
			return v.script(session, calls)
		},
	}
}

func (v *venue) opened() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.sessions
}

// hang is a call that never returns until the test is over.
func (v *venue) hang() ([]ccxt.Position, error) {
	<-v.over
	return nil, ccxt.ExchangeClosedByUser("test over")
}

func start(t *testing.T, timing wsfeed.Timing, v *venue, out chan []base.ExchangePosition, stats *wsfeed.Stats) *logBuffer {
	t.Helper()
	v.over = make(chan struct{})
	logs := &logBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, slog.New(slog.NewTextHandler(logs, nil)), timing, stats, v.open, out)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(waitMax):
			t.Error("Run did not return after cancel")
		}
		close(v.over)
	})
	return logs
}

func receive(t *testing.T, out <-chan []base.ExchangePosition) []base.ExchangePosition {
	t.Helper()
	select {
	case ps := <-out:
		return ps
	case <-time.After(waitMax):
		t.Fatal("no positions delivered")
		return nil
	}
}

// Issue #68: a position stream that stops delivering is replaced by a fresh
// session, not waited on.
func TestAStalledSessionIsReplacedByAFreshOne(t *testing.T) {
	v := &venue{}
	v.script = func(session, call int) ([]ccxt.Position, error) {
		if session == 1 {
			return v.hang()
		}
		time.Sleep(2 * time.Millisecond)
		return []ccxt.Position{position("BTC/USDT:USDT", "long", 0.5)}, nil
	}
	timing := quick()
	timing.Idle = 50 * time.Millisecond
	out := make(chan []base.ExchangePosition, 8)
	var stats wsfeed.Stats
	start(t, timing, v, out, &stats)

	got := receive(t, out)

	if v.opened() < 2 {
		t.Errorf("%d sessions opened, want the stalled one replaced", v.opened())
	}
	if len(got) != 1 || got[0].Symbol != "BTC/USDT:USDT" || got[0].Side != domain.PositionSideLong || got[0].Contracts.String() != "0.5" {
		t.Errorf("delivered %+v", got)
	}
	if s := stats.Snapshot(); s.Sessions < 2 || s.Ended < 1 || !strings.Contains(s.EndCause, "no data for") {
		t.Errorf("stats %+v, want the stalled session counted and its cause recorded", s)
	}
}

func TestAFailedConnectionIsReplacedAndItsURLNeverLogged(t *testing.T) {
	const secret = "LISTENKEYSECRET0123456789"
	v := &venue{}
	v.script = func(session, call int) ([]ccxt.Position, error) {
		if session == 1 {
			return nil, ccxt.RequestTimeout("Connection to wss://fstream.example/ws/" + secret + " timed out due to a ping-pong keepalive missing on time")
		}
		time.Sleep(2 * time.Millisecond)
		return []ccxt.Position{position("ETH/USDT:USDT", "short", 2)}, nil
	}
	out := make(chan []base.ExchangePosition, 8)
	var stats wsfeed.Stats
	logs := start(t, quick(), v, out, &stats)

	got := receive(t, out)

	if len(got) != 1 || got[0].Side != domain.PositionSideShort {
		t.Errorf("delivered %+v", got)
	}
	if strings.Contains(logs.String(), secret) || strings.Contains(stats.Snapshot().EndCause, secret) {
		t.Errorf("the stream's URL leaked:\nlog: %s\ncause: %s", logs.String(), stats.Snapshot().EndCause)
	}
	if !strings.Contains(logs.String(), "websocket session ended, reconnecting") {
		t.Errorf("the replaced session was not logged:\n%s", logs.String())
	}
}

// A message that holds no position is the venue saying there are none: it must
// reach the consumer as an empty set, not be dropped.
func TestAnEmptyMessageIsDelivered(t *testing.T) {
	v := &venue{}
	v.script = func(session, call int) ([]ccxt.Position, error) {
		time.Sleep(2 * time.Millisecond)
		return nil, nil
	}
	out := make(chan []base.ExchangePosition, 8)
	start(t, quick(), v, out, nil)

	if got := receive(t, out); len(got) != 0 {
		t.Errorf("delivered %+v", got)
	}
}

// A consumer that has stopped reading must not keep Run from returning.
func TestRunReturnsWhileTheConsumerIsBlocked(t *testing.T) {
	v := &venue{}
	v.script = func(session, call int) ([]ccxt.Position, error) {
		time.Sleep(time.Millisecond)
		return []ccxt.Position{position("BTC/USDT:USDT", "long", 1)}, nil
	}
	out := make(chan []base.ExchangePosition) // nobody receives
	start(t, quick(), v, out, nil)
	time.Sleep(30 * time.Millisecond)
	// The cleanup fails the test if Run does not return.
}

func TestTheStreamsIdleIsLongWhereNoneIsSet(t *testing.T) {
	if got := withIdle(wsfeed.Timing{}).Idle; got != Idle {
		t.Errorf("Idle %s, want %s", got, Idle)
	}
	if got := withIdle(wsfeed.Timing{Idle: time.Second}).Idle; got != time.Second {
		t.Errorf("Idle %s, want the 1s that was set", got)
	}
	// A quiet account is no failed stream: the idle limit must be far longer than
	// the 30 s that suits a ticker stream.
	if Idle < 10*time.Minute {
		t.Errorf("Idle %s is short enough to replace the session of a quiet account", Idle)
	}
}
