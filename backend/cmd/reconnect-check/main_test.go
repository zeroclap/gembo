package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// echoServer answers every line it reads with the same line.
func echoServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
			}()
		}
	}()
	return l.Addr().String()
}

func connect(t *testing.T, p *proxy, target string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(p.url(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return conn, r, resp.StatusCode
}

func echo(conn net.Conn, r *bufio.Reader) error {
	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		return err
	}
	_, err := r.ReadString('\n')
	return err
}

func TestProxyCutsAndRefusesDuringAnOutage(t *testing.T) {
	target := echoServer(t)
	p, err := startProxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.close)

	conn, r, status := connect(t, p, target)
	if status != http.StatusOK {
		t.Fatalf("CONNECT status = %d", status)
	}
	if err := echo(conn, r); err != nil {
		t.Fatalf("through the tunnel: %v", err)
	}

	const outage = 200 * time.Millisecond
	if cut := p.outage(outage); cut != 1 {
		t.Errorf("cut %d tunnels, want 1", cut)
	}
	if err := echo(conn, r); err == nil {
		t.Error("the tunnel survived the outage")
	}
	if _, _, status := connect(t, p, target); status != http.StatusServiceUnavailable {
		t.Errorf("CONNECT status during the outage = %d, want 503", status)
	}

	time.Sleep(outage)
	conn, r, status = connect(t, p, target)
	if status != http.StatusOK {
		t.Fatalf("CONNECT status after the outage = %d", status)
	}
	if err := echo(conn, r); err != nil {
		t.Errorf("through the tunnel after the outage: %v", err)
	}
}

// scenario feeds a tracker the way a venue with separate price and book streams
// would.
type scenario struct {
	tr    *tracker
	quote time.Time
}

func (s *scenario) book(symbol string, at time.Time) { // an update that moves the quote's time
	s.quote = s.quote.Add(time.Millisecond)
	s.tr.observe(domain.Ticker{Symbol: symbol, QuoteReceivedAt: s.quote}, at)
}

func (s *scenario) price(symbol string, at time.Time) { // one that leaves it
	s.tr.observe(domain.Ticker{Symbol: symbol, QuoteReceivedAt: s.tr.quoted[symbol]}, at)
}

func TestTrackerJudgesPriceAndQuoteStreamsApart(t *testing.T) {
	start := time.Now()
	s := &scenario{tr: newTracker(), quote: start}

	s.book("BTC", start)
	s.book("ETH", start)
	s.tr.setPhase(baseline, start)
	for range busyUpdates {
		s.book("BTC", start)
		s.price("BTC", start)
		s.book("ETH", start)
	}
	s.book("XRP", start) // too quiet to be judged alone
	s.tr.setPhase(control, start)
	for range busyUpdates {
		s.book("BTC", start)
		s.price("BTC", start)
		s.book("ETH", start)
	}
	s.book("XRP", start)
	s.tr.setPhase(outages, start)
	s.book("ETH", start) // not counted as a resumption

	over := start.Add(time.Minute)
	s.tr.setPhase(recovering, over)
	// BTC's price comes back, its book does not; ETH's book does.
	s.price("BTC", over.Add(3*time.Second))
	s.book("ETH", over.Add(7*time.Second))

	results := s.tr.results()
	if len(results) != 2 {
		t.Fatalf("results = %v, want quote and price", results)
	}
	q, p := results[0], results[1]
	if q.kind != quote || q.streams != 3 || q.before != 3 || q.after != 1 || q.busy != 2 {
		t.Errorf("quote = %+v", q)
	}
	if want := []string{"BTC"}; !slices.Equal(q.stuck, want) {
		t.Errorf("stuck = %v, want %v", q.stuck, want)
	}
	if q.slowest != 7*time.Second || q.median != 7*time.Second {
		t.Errorf("median %s, slowest %s, want 7s", q.median, q.slowest)
	}
	if q.failure() != "1 busy quote streams did not resume" {
		t.Errorf("failure = %q", q.failure())
	}
	if p.kind != price || p.busy != 1 || len(p.stuck) != 0 || p.failure() != "" {
		t.Errorf("price = %+v, failure %q", p, p.failure())
	}
	if !strings.Contains(q.String(), "2 busy, 1 not resumed") || !strings.Contains(q.String(), "BTC") {
		t.Errorf("report = %q", q)
	}
}

// A stream that was busy only in a burst is not judged alone.
func TestBusyHoldsThroughBothWindows(t *testing.T) {
	start := time.Now()
	s := &scenario{tr: newTracker(), quote: start}
	s.tr.setPhase(baseline, start)
	for range busyUpdates {
		s.book("BURST", start)
	}
	s.tr.setPhase(control, start)
	s.book("BURST", start)

	if got := s.tr.results()[0]; got.busy != 0 || len(got.stuck) != 0 {
		t.Errorf("busy = %d, stuck = %v, want none", got.busy, got.stuck)
	}
}

// Quiet streams are judged together: about as many must be heard from after the
// outages as in an equal window before them.
func TestQuietStreamsAreComparedWithTheControlWindow(t *testing.T) {
	judge := func(lost int) string {
		start := time.Now()
		s := &scenario{tr: newTracker(), quote: start}
		symbols := make([]string, 100)
		for i := range symbols {
			symbols[i] = "S" + strconv.Itoa(i)
		}
		for _, p := range []phase{baseline, control, recovering} {
			s.tr.setPhase(p, start)
			for i, symbol := range symbols {
				if p == recovering && i < lost {
					continue
				}
				s.book(symbol, start)
			}
		}
		return s.tr.results()[0].failure()
	}

	slack := int(shareSlack * 100)
	if got := judge(slack); got != "" {
		t.Errorf("%d%% fewer: failure = %q, want none", slack, got)
	}
	if got := judge(slack + 1); got != "94 of 100 quote streams were heard from after the outages, 100 before them" {
		t.Errorf("%d%% fewer: failure = %q", slack+1, got)
	}
}

const sampleRaces = `==================
WARNING: DATA RACE
Write at 0x00c000 by goroutine 10:
  runtime.mapassign_faststr()
      /usr/local/go/src/internal/runtime/maps/runtime_faststr.go:1 +0x0
  github.com/ccxt/ccxt/go/v4.(*BaseExchange).CalculateWsBackoffDelay()
      /go/pkg/mod/github.com/ccxt/ccxt/go/v4@v4.5.92/exchange.go:1 +0x0

Previous write at 0x00c000 by goroutine 11:
  github.com/ccxt/ccxt/go/v4.(*BaseExchange).CalculateWsBackoffDelay()
      /go/pkg/mod/github.com/ccxt/ccxt/go/v4@v4.5.92/exchange.go:1 +0x0

Goroutine 10 (running) created at:
  github.com/zeroclap/gembo/internal/exchanges/base/wsfeed.Run()
      /src/wsfeed.go:1 +0x0
==================
==================
WARNING: DATA RACE
Read at 0x00c001 by goroutine 12:
  github.com/ccxt/ccxt/go/v4.(*Client).Reset()
      /go/pkg/mod/github.com/ccxt/ccxt/go/v4@v4.5.92/exchange_client.go:282 +0x38

Previous write at 0x00c001 by goroutine 13:
  github.com/ccxt/ccxt/go/v4.(*Client).ClearConnectionTimeout()
      /go/pkg/mod/github.com/ccxt/ccxt/go/v4@v4.5.92/exchange_client.go:334 +0xe0

Goroutine 12 (running) created at:
  github.com/ccxt/ccxt/go/v4.(*BaseExchange).LoadMarketsAsync()
      /go/pkg/mod/github.com/ccxt/ccxt/go/v4@v4.5.92/exchange.go:1 +0x0
==================
==================
WARNING: DATA RACE
Read at 0x00c002 by main goroutine:
  github.com/zeroclap/gembo/internal/exchanges/gate.(*Client).watch()
      /src/client.go:1 +0x0

Previous write at 0x00c002 by goroutine 14:
  github.com/zeroclap/gembo/internal/exchanges/gate.(*Client).openSession()
      /src/client.go:2 +0x0
==================
`

func TestRacesAreGuardedByAccessNotByWhereTheGoroutineStarted(t *testing.T) {
	reports := splitRaces(sampleRaces)
	if len(reports) != 3 {
		t.Fatalf("reports = %d, want 3", len(reports))
	}
	for i, want := range []bool{
		true,  // the backoff map
		false, // CCXT's own timers: LoadMarkets only started the goroutine
		true,  // this repository's code
	} {
		if got := guarded(accessStacks(reports[i])); got != want {
			t.Errorf("report %d guarded = %t, want %t", i, got, want)
		}
	}

	summary := summarizeRaces(reports)
	if summary.total != 3 || summary.guarded != 2 {
		t.Errorf("summary = %d total, %d guarded, want 3 and 2", summary.total, summary.guarded)
	}
	text := summary.String()
	for _, want := range []string{
		"races: 3 reports, 2 guarded",
		"1x (*Client).ClearConnectionTimeout <-> (*Client).Reset",
		"GUARDED (*BaseExchange).CalculateWsBackoffDelay <-> (*BaseExchange).CalculateWsBackoffDelay",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("summary misses %q:\n%s", want, text)
		}
	}
}

func TestRaceLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race")
	if got := goraceLogPath("halt_on_error=0 exitcode=0 log_path=" + path); got != path {
		t.Errorf("log_path = %q, want %q", got, path)
	}
	if got := goraceLogPath("halt_on_error=0"); got != "" {
		t.Errorf("log_path = %q, want none", got)
	}

	if reports, err := readRaceLog(path, 7); err != nil || len(reports) != 0 {
		t.Errorf("no log file: %d reports, %v", len(reports), err)
	}
	if err := os.WriteFile(path+"."+strconv.Itoa(7), []byte(sampleRaces), 0o600); err != nil {
		t.Fatal(err)
	}
	if reports, err := readRaceLog(path, 7); err != nil || len(reports) != 3 {
		t.Errorf("reports = %d, %v, want 3", len(reports), err)
	}
}

func TestRunRefusesAnUnknownExchange(t *testing.T) {
	err := run(context.Background(), config{exchanges: []string{"nope"}}, slog.New(slog.NewTextHandler(io.Discard, nil)), io.Discard)
	if err == nil || !strings.Contains(err.Error(), `unknown exchange "nope"`) {
		t.Errorf("err = %v", err)
	}
}
