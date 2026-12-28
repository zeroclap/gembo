package wsfeed

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/gorilla/websocket"
)

const (
	pace    = 2 * time.Millisecond // between a healthy stream's updates
	waitMax = 5 * time.Second
	never   = time.Hour
	// quietWait is how long something is given to happen that should not.
	quietWait = 40 * time.Millisecond
)

// quickTiming shortens every wait and switches the watchdog's two judgements
// off; a test turns on the one it is about.
func quickTiming() Timing {
	return Timing{
		Warmup:       20 * time.Millisecond,
		Idle:         never,
		Stall:        never,
		StallRestart: never,
		BusyUpdates:  5,
		BusyInterval: 100 * time.Millisecond,
		Reconnect:    time.Millisecond,
		ReconnectMax: 5 * time.Millisecond,
		Healthy:      never,
		Retry:        time.Millisecond,
		Rejected:     time.Millisecond,
		RejectedMax:  5 * time.Millisecond,
		Check:        5 * time.Millisecond,
	}
}

// call is what one Watch call of a scripted venue knows.
type call struct {
	session int // from 1
	stream  string
	n       int // this stream's call number within the session, from 1
	stop    <-chan struct{}
}

// hang is a CCXT call that never returns, until the test is over.
func (c call) hang() (ccxt.Tickers, error) {
	<-c.stop
	return ccxt.Tickers{}, ccxt.ExchangeClosedByUser("test over")
}

func (c call) update() (ccxt.Tickers, error) {
	time.Sleep(pace)
	return ccxt.Tickers{}, nil
}

type venue struct {
	mu        sync.Mutex
	opened    int
	closed    int
	calls     map[string]int // "session/stream"
	delivered map[string]int
	logs      strings.Builder
}

func (v *venue) Write(p []byte) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.logs.Write(p)
}

func (v *venue) logged(msg string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return strings.Count(v.logs.String(), msg)
}

func (v *venue) key(session int, stream string) string {
	return string(rune('0'+session)) + "/" + stream
}

func (v *venue) count(m *map[string]int, session int, stream string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return (*m)[v.key(session, stream)]
}

func (v *venue) deliveries(session int, stream string) int {
	return v.count(&v.delivered, session, stream)
}

func (v *venue) callsOf(session int, stream string) int { return v.count(&v.calls, session, stream) }

func (v *venue) sessions() (opened, closed int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.opened, v.closed
}

// openedNow makes a session's socket open at once.
func openedNow(context.Context) <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// start runs a feed over streams that behave as script says. stop ends it and
// fails the test if Run does not return.
func start(t *testing.T, timing Timing, streams []string, script func(call) (ccxt.Tickers, error), consumer ...chan struct{}) (v *venue, stop func()) {
	t.Helper()
	var block chan struct{}
	if len(consumer) > 0 {
		block = consumer[0]
	}
	v = &venue{calls: map[string]int{}, delivered: map[string]int{}}
	over := make(chan struct{})
	open := func() Session {
		v.mu.Lock()
		v.opened++
		session := v.opened
		v.mu.Unlock()
		s := Session{Close: func() {
			v.mu.Lock()
			v.closed++
			v.mu.Unlock()
		}}
		for _, name := range streams {
			s.Streams = append(s.Streams, Stream{
				Name: name,
				Watch: func() (ccxt.Tickers, error) {
					v.mu.Lock()
					v.calls[v.key(session, name)]++
					n := v.calls[v.key(session, name)]
					v.mu.Unlock()
					return script(call{session: session, stream: name, n: n, stop: over})
				},
				Deliver: func(ctx context.Context, _ ccxt.Tickers) {
					if block != nil {
						select {
						case <-block:
						case <-ctx.Done():
						}
					}
					v.mu.Lock()
					v.delivered[v.key(session, name)]++
					v.mu.Unlock()
				},
			})
		}
		return s
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, slog.New(slog.NewTextHandler(v, nil)), timing, open)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(waitMax):
				t.Error("Run did not return after cancel")
			}
			close(over)
		})
	}
	t.Cleanup(stop)
	return v, stop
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

// The failure of issue #40: the connection drops, and one stream's call never
// returns at all. Both streams must be served again.
func TestFailedConnectionReplacesSessionAndAbandonsHungCalls(t *testing.T) {
	v, _ := start(t, quickTiming(), []string{"a", "b"}, func(c call) (ccxt.Tickers, error) {
		switch {
		case c.session == 1 && c.stream == "b":
			return c.hang()
		case c.session == 1 && c.n > 20:
			return ccxt.Tickers{}, ccxt.NetworkError("connection closed")
		}
		return c.update()
	})

	waitFor(t, "both streams on a second session", func() bool {
		return v.deliveries(2, "a") > 0 && v.deliveries(2, "b") > 0
	})
	if _, closed := v.sessions(); closed != 1 {
		t.Errorf("closed %d sessions, want the failed one", closed)
	}
	if v.logged("websocket session ended, reconnecting") != 1 || v.logged("level=WARN") == 0 {
		t.Error("the replaced session was not logged at Warn")
	}
}

func TestQuietSessionIsReplaced(t *testing.T) {
	timing := quickTiming()
	timing.Idle = 100 * time.Millisecond
	v, _ := start(t, timing, []string{"a", "b"}, func(c call) (ccxt.Tickers, error) {
		if c.session == 1 {
			return c.hang()
		}
		return c.update()
	})

	waitFor(t, "a second session delivering", func() bool { return v.deliveries(2, "a") > 0 })
	if v.logged("no data for") != 1 {
		t.Error("the quiet session was not logged")
	}
}

// A consumer that stops taking updates must not look like a dead connection.
func TestBlockedConsumerDoesNotReplaceTheSession(t *testing.T) {
	timing := quickTiming()
	timing.Idle = 50 * time.Millisecond
	consumer := make(chan struct{})
	v, _ := start(t, timing, []string{"a", "b"}, func(c call) (ccxt.Tickers, error) { return c.update() }, consumer)

	time.Sleep(4 * timing.Idle)
	if opened, _ := v.sessions(); opened != 1 {
		t.Fatalf("opened %d sessions while the consumer was blocked, want 1", opened)
	}
	close(consumer)
	waitFor(t, "deliveries after the consumer returns", func() bool { return v.deliveries(1, "a") > 1 && v.deliveries(1, "b") > 1 })
}

// One refused subscription must neither end its stream nor disturb the others.
func TestStreamErrorsAreRetriedOnTheSameSession(t *testing.T) {
	tests := []struct {
		name string
		err  error
		log  string
	}{
		{"transient", ccxt.RateLimitExceeded("slow down"), `level=WARN msg="watch error, retrying"`},
		{"refused", ccxt.ExchangeError("no such contract"), `level=ERROR msg="watch failed, retrying later"`},
		{"panic inside CCXT", ccxt.Exception("interface conversion"), `level=ERROR msg="watch failed, retrying later"`},
		{"runtime panic", runtimePanic(), `level=ERROR msg="watch failed, retrying later"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, _ := start(t, quickTiming(), []string{"a", "b"}, func(c call) (ccxt.Tickers, error) {
				if c.stream == "b" && c.n <= 3 {
					return ccxt.Tickers{}, tt.err
				}
				return c.update()
			})

			waitFor(t, "the failing stream to deliver", func() bool { return v.deliveries(1, "b") > 0 })
			if opened, _ := v.sessions(); opened != 1 {
				t.Errorf("opened %d sessions, want 1", opened)
			}
			if got := v.logged(tt.log); got != 3 {
				t.Errorf("logged %q %d times, want 3", tt.log, got)
			}
		})
	}
}

func TestConnectionLost(t *testing.T) {
	lost := []error{
		ccxt.NetworkError("closed"),
		ccxt.RequestTimeout("ping-pong timeout"),
		ccxt.ExchangeClosedByUser("closed"),
		errors.New("websocket: bad handshake"), // a failed dial
	}
	for _, err := range lost {
		if !connectionLost(err) {
			t.Errorf("connectionLost(%v) = false, want true", err)
		}
	}
	kept := []error{
		ccxt.ExchangeError("refused"),
		ccxt.BadSymbol("unknown"),
		ccxt.RateLimitExceeded("slow down"),
		ccxt.Exception("boom"),
		runtimePanic(),
	}
	for _, err := range kept {
		if connectionLost(err) {
			t.Errorf("connectionLost(%v) = true, want false", err)
		}
	}
}

func runtimePanic() (err error) {
	defer func() { err = recover().(error) }()
	var empty []int
	_ = empty[len(empty)]
	return nil
}

// A stream that stops while its neighbours deliver is one the connection's
// health does not show. The session is replaced once for it, not again and
// again if it stays silent.
func TestStalledStreamReplacesSessionOnce(t *testing.T) {
	timing := quickTiming()
	timing.Stall = 150 * time.Millisecond
	timing.StallRestart = time.Millisecond
	v, _ := start(t, timing, []string{"a", "b"}, func(c call) (ccxt.Tickers, error) {
		if c.stream == "b" && (c.session > 1 || c.n > 20) {
			return c.hang()
		}
		return c.update()
	})

	waitFor(t, "a second session", func() bool { return v.deliveries(2, "a") > 0 })
	time.Sleep(3 * timing.Stall)

	if opened, _ := v.sessions(); opened != 2 {
		t.Errorf("opened %d sessions, want 2", opened)
	}
	if got := v.logged(`level=WARN msg="streams stalled" count=1 streams=[b]`); got != 1 {
		t.Errorf("logged the stall %d times, want 1", got)
	}
}

func TestStalledStreamIsLoggedWhenItResumes(t *testing.T) {
	timing := quickTiming()
	timing.Stall = 150 * time.Millisecond
	timing.StallRestart = time.Millisecond
	v, _ := start(t, timing, []string{"a", "b"}, func(c call) (ccxt.Tickers, error) {
		if c.stream == "b" && c.session == 1 && c.n > 20 {
			return c.hang()
		}
		return c.update()
	})

	waitFor(t, "the stream to resume", func() bool { return v.logged(`msg="stream resumed" stream=b`) == 1 })
}

// Most contracts of a venue are quiet; their silence means nothing.
func TestSilenceOfAQuietStreamIsNotAStall(t *testing.T) {
	timing := quickTiming()
	timing.Stall = 50 * time.Millisecond
	timing.StallRestart = time.Millisecond
	v, _ := start(t, timing, []string{"a", "b"}, func(c call) (ccxt.Tickers, error) {
		if c.stream == "b" && c.n > 2 {
			return c.hang()
		}
		return c.update()
	})

	time.Sleep(6 * timing.Stall)
	if opened, _ := v.sessions(); opened != 1 || v.logged("streams stalled") != 0 {
		t.Errorf("opened %d sessions and logged %d stalls, want 1 and 0", opened, v.logged("streams stalled"))
	}
}

func TestStreamThatNeverDeliversIsLoggedOnce(t *testing.T) {
	timing := quickTiming()
	timing.Stall = 50 * time.Millisecond
	v, _ := start(t, timing, []string{"a", "b"}, func(c call) (ccxt.Tickers, error) {
		if c.stream == "b" {
			return c.hang()
		}
		return c.update()
	})

	waitFor(t, "the report", func() bool { return v.logged("streams have delivered nothing") > 0 })
	time.Sleep(4 * timing.Stall)
	if got := v.logged(`level=WARN msg="streams have delivered nothing since subscribing" count=1 streams=[b]`); got != 1 {
		t.Errorf("logged %d times, want 1", got)
	}
}

// A connection that cannot be opened must fail one call, not one per stream:
// CCXT never returns the calls that join a failed dial.
func TestOtherStreamsWaitForTheConnection(t *testing.T) {
	timing := quickTiming()
	timing.Warmup = never
	v, _ := start(t, timing, []string{"a", "b", "c"}, func(c call) (ccxt.Tickers, error) {
		if c.session == 1 {
			return ccxt.Tickers{}, errors.New("dial tcp: connection refused")
		}
		return c.update()
	})

	waitFor(t, "every stream on a later session", func() bool {
		return v.deliveries(2, "a") > 0 && v.deliveries(2, "b") > 0 && v.deliveries(2, "c") > 0
	})
	if b, c := v.callsOf(1, "b"), v.callsOf(1, "c"); b != 0 || c != 0 {
		t.Errorf("streams called %d and %d times on a connection that never opened", b, c)
	}
}

// The first stream's contract may have nothing to say for minutes: an open
// socket is enough to start the rest.
func TestOpenSocketStartsTheOtherStreams(t *testing.T) {
	timing := quickTiming()
	timing.Warmup = never
	over := make(chan struct{})
	delivered := make(chan struct{})
	var once sync.Once
	open := func() Session {
		return Session{
			Opened: openedNow,
			Streams: []Stream{{
				Name: "quiet",
				Watch: func() (ccxt.Tickers, error) {
					<-over
					return ccxt.Tickers{}, ccxt.ExchangeClosedByUser("test over")
				},
				Deliver: func(context.Context, ccxt.Tickers) {},
			}, {
				Name: "busy",
				Watch: func() (ccxt.Tickers, error) {
					time.Sleep(pace)
					return ccxt.Tickers{}, nil
				},
				Deliver: func(context.Context, ccxt.Tickers) { once.Do(func() { close(delivered) }) },
			}},
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, slog.New(slog.DiscardHandler), timing, open)
	}()
	defer func() {
		cancel()
		<-done
		close(over)
	}()

	select {
	case <-delivered:
	case <-time.After(waitMax):
		t.Fatal("the second stream was not started")
	}
}

func isClosed(ch <-chan struct{}, wait time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(wait):
		return false
	}
}

// wsServer is a venue's WebSocket. It answers every message with a pong, and
// closed receives once for each connection the other side ends. A dial waits
// for admit, when there is one.
func wsServer(t *testing.T, admit <-chan struct{}) (url string, closed <-chan struct{}) {
	t.Helper()
	ended := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if admit != nil {
			<-admit
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				ended <- struct{}{}
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"id":"1","type":"pong"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), ended
}

// A session on a real CCXT instance and a real socket: it is open once the
// socket is, what the socket sends still reaches the venue's own handler, and
// closing the session closes the socket and fails the call waiting on it.
func TestSessionFollowsTheInstancesSocket(t *testing.T) {
	url, closed := wsServer(t, nil)
	api := ccxtpro.NewKucoinfutures(nil)
	api.HttpProxy = "" // CCXT dials a ws:// URL only with a proxy setting
	session := NewSession(&api.BaseExchange, nil)
	opened := session.Opened(t.Context())
	if isClosed(opened, quietWait) {
		t.Fatal("open before there is a client")
	}

	waiting := api.Watch(url, "ticker", map[string]any{"op": "subscribe"}, "ticker")
	if !isClosed(opened, waitMax) {
		t.Fatal("not open after the socket connected")
	}
	waitFor(t, "the venue's handler to get the pong", func() bool { return api.Client(url).GetLastPong() != nil })

	session.Close()
	select {
	case <-closed:
	case <-time.After(waitMax):
		t.Error("the socket was left open")
	}
	select {
	case r := <-waiting:
		if r.Err == nil {
			t.Errorf("the waiting call returned %v, want an error", r.Value)
		}
	case <-time.After(waitMax):
		t.Error("the waiting call was not failed")
	}
}

// A socket that was being dialled when the session was closed is closed as soon
// as it opens, and does not count as open.
func TestASocketThatOpensAfterTheSessionClosedIsClosed(t *testing.T) {
	admit := make(chan struct{})
	url, closed := wsServer(t, admit)
	api := ccxtpro.NewKucoinfutures(nil)
	api.HttpProxy = "" // CCXT dials a ws:// URL only with a proxy setting
	session := NewSession(&api.BaseExchange, nil)
	go api.Watch(url, "ticker", nil, "ticker")

	session.Close()
	close(admit)
	select {
	case <-closed:
	case <-time.After(waitMax):
		t.Fatal("the late socket was left open")
	}
	if isClosed(session.Opened(t.Context()), 0) {
		t.Error("a discarded session says it is open")
	}
}

// To log in to Binance's private stream, CCXT first makes a client that holds no
// socket and never connects. It is not an open socket, and the one made
// afterwards is still seen.
func TestAClientThatNeverConnectsIsNotAnOpenSocket(t *testing.T) {
	url, _ := wsServer(t, nil)
	api := ccxtpro.NewBinance(nil)
	api.HttpProxy = "" // CCXT dials a ws:// URL only with a proxy setting
	session := NewSession(&api.BaseExchange, nil)
	defer session.Close()
	api.Client("authenticationFlights")
	opened := session.Opened(t.Context())
	if isClosed(opened, quietWait) {
		t.Fatal("open with no socket")
	}
	api.Watch(url, "ticker", nil, "ticker")
	if !isClosed(opened, waitMax) {
		t.Error("not open after the socket connected")
	}
}

func TestRunReturnsWhileCallsAreBlocked(t *testing.T) {
	v, stop := start(t, quickTiming(), []string{"a", "b"}, func(c call) (ccxt.Tickers, error) {
		return c.hang()
	})
	waitFor(t, "both calls", func() bool { return v.callsOf(1, "a") == 1 && v.callsOf(1, "b") == 1 })

	stop()

	if opened, closed := v.sessions(); opened != 1 || closed != 1 {
		t.Errorf("opened %d and closed %d sessions, want 1 and 1", opened, closed)
	}
}

func TestToStopsWhenTheContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	To(make(chan ccxt.Tickers))(ctx, ccxt.Tickers{}) // nobody receives
}

func TestZeroTimingTakesTheDefaults(t *testing.T) {
	if got := (Timing{}).withDefaults(); got != defaults {
		t.Errorf("zero Timing = %+v, want %+v", got, defaults)
	}
	if got := (Timing{Idle: time.Second}).withDefaults(); got.Idle != time.Second {
		t.Errorf("Idle = %s, want the 1s that was set", got.Idle)
	}
}
