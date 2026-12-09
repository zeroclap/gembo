package outagecheck

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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

func connect(t *testing.T, p *Proxy, target string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(p.URL(), "http://"))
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
	p, err := StartProxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	conn, r, status := connect(t, p, target)
	if status != http.StatusOK {
		t.Fatalf("CONNECT status = %d", status)
	}
	if err := echo(conn, r); err != nil {
		t.Fatalf("through the tunnel: %v", err)
	}

	const outage = 200 * time.Millisecond
	if cut := p.Outage(outage); cut != 1 {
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

	summary := SummarizeRaces(reports)
	if summary.Total != 3 || summary.Guarded != 2 {
		t.Errorf("summary = %d total, %d guarded, want 3 and 2", summary.Total, summary.Guarded)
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
	if got := GoraceLogPath("halt_on_error=0 exitcode=0 log_path=" + path); got != path {
		t.Errorf("log_path = %q, want %q", got, path)
	}
	if got := GoraceLogPath("halt_on_error=0"); got != "" {
		t.Errorf("log_path = %q, want none", got)
	}

	if reports, err := ReadRaceLog(path, 7); err != nil || len(reports) != 0 {
		t.Errorf("no log file: %d reports, %v", len(reports), err)
	}
	if err := os.WriteFile(path+"."+strconv.Itoa(7), []byte(sampleRaces), 0o600); err != nil {
		t.Fatal(err)
	}
	if reports, err := ReadRaceLog(path, 7); err != nil || len(reports) != 3 {
		t.Errorf("reports = %d, %v, want 3", len(reports), err)
	}
}
