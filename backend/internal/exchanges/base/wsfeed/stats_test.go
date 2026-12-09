package wsfeed

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

// syncBuffer is a log destination that Run's goroutines may write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// runFeed runs open's sessions until the test is over and returns what Run
// logged.
func runFeed(t *testing.T, timing Timing, open func() Session, opts ...Option) *syncBuffer {
	t.Helper()
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, slog.New(slog.NewTextHandler(logs, nil)), timing, open, opts...)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(waitMax):
			t.Error("Run did not return after cancel")
		}
	})
	return logs
}

// Watching carries a CCXT call of any result type, WatchPositions among them.
func TestWatchingStreamsAnUpdateOfAnyType(t *testing.T) {
	type update struct{ symbols []string }
	got := make(chan update, 4)
	var n int
	stream := Watching("positions",
		func() (update, error) {
			time.Sleep(pace)
			n++ // one call at a time: the feed does not overlap a stream's calls
			return update{symbols: []string{"BTC/USDT:USDT", string(rune('0' + n))}}, nil
		},
		func(_ context.Context, u update) {
			select {
			case got <- u:
			default:
			}
		},
	)
	runFeed(t, quickTiming(), func() Session {
		return Session{Streams: []Stream{stream}, Opened: openedNow}
	})

	select {
	case u := <-got:
		if len(u.symbols) != 2 || u.symbols[0] != "BTC/USDT:USDT" {
			t.Errorf("delivered %+v", u)
		}
	case <-time.After(waitMax):
		t.Fatal("nothing was delivered")
	}
}

// A stream that has a Watching call is judged by the same rules: its failed
// session is replaced, and its blocked call abandoned.
func TestWatchingStreamIsReplacedWithItsSession(t *testing.T) {
	var mu sync.Mutex
	sessions := 0
	delivered := make(chan int, 8)
	over := make(chan struct{})
	t.Cleanup(func() { close(over) })

	timing := quickTiming()
	timing.Idle = 50 * time.Millisecond
	runFeed(t, timing, func() Session {
		mu.Lock()
		sessions++
		number := sessions
		mu.Unlock()
		return Session{Streams: []Stream{Watching("positions",
			func() (int, error) {
				if number == 1 {
					<-over // a call that never returns
					return 0, ccxt.ExchangeClosedByUser("test over")
				}
				time.Sleep(pace)
				return number, nil
			},
			func(_ context.Context, n int) {
				select {
				case delivered <- n:
				default:
				}
			},
		)}}
	})

	select {
	case n := <-delivered:
		if n != 2 {
			t.Errorf("delivered by session %d, want 2", n)
		}
	case <-time.After(waitMax):
		t.Fatal("the stalled session was not replaced")
	}
}

func TestStatsCountSessionsAndSayWhyOneEnded(t *testing.T) {
	var stats Stats
	var mu sync.Mutex
	sessions := 0
	delivered := make(chan struct{}, 64)

	runFeed(t, quickTiming(), func() Session {
		mu.Lock()
		sessions++
		number := sessions
		mu.Unlock()
		calls := 0
		return Session{
			Opened: openedNow,
			Streams: []Stream{Watching("positions",
				func() (int, error) {
					time.Sleep(pace)
					calls++
					if number == 1 && calls > 3 {
						return 0, ccxt.NetworkError("connection closed")
					}
					return calls, nil
				},
				func(context.Context, int) {
					select {
					case delivered <- struct{}{}:
					default:
					}
				},
			)},
		}
	}, WithStats(&stats))

	waitFor(t, "a second session delivering", func() bool {
		s := stats.Snapshot()
		return s.Sessions >= 2 && s.Ended >= 1 && !s.Opened.IsZero() && len(delivered) > 4
	})
	s := stats.Snapshot()
	if !strings.Contains(s.EndCause, "connection closed") {
		t.Errorf("end cause %q, want the connection error", s.EndCause)
	}
	if s.Started.IsZero() || s.Delivered.IsZero() || s.EndedAt.IsZero() {
		t.Errorf("times not recorded: %+v", s)
	}
	if s.Opened.Before(s.Started) {
		t.Errorf("the socket of the current session opened at %s, before the session started at %s", s.Opened, s.Started)
	}
}

// An open that is reported late must not be taken for the next session's.
func TestStatsIgnoreAnOpenOfASessionThatEnded(t *testing.T) {
	var stats Stats
	first := stats.started(time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	opened := make(chan struct{})
	close(opened)
	second := stats.started(time.Now())

	stats.watchOpened(ctx, first, opened)

	if second != 2 || !stats.Snapshot().Opened.IsZero() {
		t.Errorf("session %d, opened at %v; want 2 and never", second, stats.Snapshot().Opened)
	}
}

func TestANilStatsRecordsNothing(t *testing.T) {
	var stats *Stats
	number := stats.started(time.Now())
	stats.delivered(time.Now())
	stats.ended(number, time.Now(), "x")
	stats.watchOpened(context.Background(), number, nil)
	if got := stats.Snapshot(); got != (Snapshot{}) {
		t.Errorf("snapshot %+v", got)
	}
}

// A CCXT error names the URL it failed on, and Binance's private one holds the
// listen key.
func TestRedactorKeepsSecretsOutOfLogsAndStats(t *testing.T) {
	const secret = "LISTENKEY-0123456789"
	cause := errors.New("Connection to wss://fstream.example/ws/" + secret + " timed out due to a ping-pong keepalive missing on time")
	redact := func(s string) string { return strings.ReplaceAll(s, secret, "<redacted>") }

	var stats Stats
	var mu sync.Mutex
	sessions := 0
	logs := runFeed(t, quickTiming(), func() Session {
		mu.Lock()
		sessions++
		number := sessions
		mu.Unlock()
		return Session{Streams: []Stream{
			Watching("positions", func() (int, error) {
				if number == 1 {
					return 0, ccxt.RequestTimeout(cause.Error()) // loses the connection
				}
				return 0, ccxt.RateLimitExceeded(cause.Error()) // is retried, and logged
			}, func(context.Context, int) {}),
		}}
	}, WithStats(&stats), WithRedactor(redact))

	waitFor(t, "a session to end and a retry", func() bool {
		return stats.Snapshot().Ended >= 1 && strings.Contains(logs.String(), "watch error, retrying")
	})
	if strings.Contains(logs.String(), secret) {
		t.Errorf("the log holds the secret:\n%s", logs.String())
	}
	if end := stats.Snapshot().EndCause; strings.Contains(end, secret) || !strings.Contains(end, "<redacted>") {
		t.Errorf("end cause %q", end)
	}
}
