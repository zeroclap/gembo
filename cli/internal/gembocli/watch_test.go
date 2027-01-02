package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const tickerRoute = "GET /v1/exchanges/{exchange}/tickers/{symbol}"

var watchTicker = []string{"tickers", "-watch", "-interval", "1ms", "bybit", "BTC/USDT:USDT"}

// answer is one reply of a watched route.
func answer(status int, data any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if status == http.StatusOK {
			reply(w, status, data)
			return
		}
		fail(w, status, "error", data.(string))
	}
}

func quoteAt(bid string) http.HandlerFunc {
	return answer(http.StatusOK, tickerOf("bybit", "BTC/USDT:USDT", bid, "70000", time.Second))
}

// watch runs a watch whose route gives the answers in turn, and interrupts it,
// as Ctrl-C does, on the read after the last of them. It fails the test if the
// watch ends in any other way without the caller expecting it to: reads is how
// many reads were made.
func watch(t *testing.T, terminal bool, route string, answers []http.HandlerFunc, args ...string) (r result, reads int, f *fakeAPI) {
	t.Helper()
	f = newFakeAPI(t)
	r, reads = watchOn(t, f, terminal, route, answers, args...)
	return r, reads, f
}

// watchOn is watch against an API that already serves the other routes a reading
// needs.
func watchOn(t *testing.T, f *fakeAPI, terminal bool, route string, answers []http.HandlerFunc, args ...string) (r result, reads int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var asked atomic.Int32
	f.on(route, func(w http.ResponseWriter, req *http.Request) {
		i := int(asked.Add(1)) - 1
		if i >= len(answers) {
			cancel()
			return
		}
		answers[i](w, req)
	})
	dir := signedInDir(t, f.srv.URL)
	var stdout, stderr bytes.Buffer
	code := Run(ctx, f.against(args...), Process{
		Stdin:            strings.NewReader(""),
		Stdout:           &stdout,
		Stderr:           &stderr,
		Getenv:           func(k string) string { return map[string]string{envConfigDir: dir}[k] },
		StdoutIsTerminal: terminal,
	})
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("the watch did not end\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}, int(asked.Load())
}

func TestWatchShowsAChangeAndEndsWith0WhenInterrupted(t *testing.T) {
	r, reads, f := watch(t, false, tickerRoute, []http.HandlerFunc{quoteAt("61000"), quoteAt("61555")}, watchTicker...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "--- "+f.srv.URL+", read at ", "bid         61000", "bid         61555")
	if n := strings.Count(r.stdout, "--- "+f.srv.URL); n != 2 {
		t.Errorf("readings shown = %d, want 2:\n%s", n, r.stdout)
	}
	// Appended, since nothing may be redrawn in a file or a pipe.
	mustNotContain(t, "stdout", r.stdout, "\x1b")
	if reads != 3 {
		t.Errorf("reads = %d, want the two answered and the one interrupted", reads)
	}
	onlyGets(t, f)
}

func TestWatchRedrawsATerminal(t *testing.T) {
	r, _, f := watch(t, true, tickerRoute, []http.HandlerFunc{
		quoteAt("61000"), answer(http.StatusBadGateway, "restarting"),
	}, watchTicker...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, clearScreen+"Watching "+f.srv.URL+", read at ", "(every 1ms; Ctrl-C stops)",
		clearScreen+"Watching "+f.srv.URL+": STALE, nothing read since ", "restarting")
	// The last reading stays on the screen, under what says that it is old.
	after := r.stdout[strings.Index(r.stdout, "STALE"):]
	mustContain(t, "stale screen", after, "bid         61000")
}

func TestWatchMarksAFailedReadStaleAndRecovers(t *testing.T) {
	for name, failure := range map[string]http.HandlerFunc{
		"500": answer(http.StatusInternalServerError, "store is down"),
		"429": answer(http.StatusTooManyRequests, "slow down"),
		"503": answer(http.StatusServiceUnavailable, "unavailable"),
		"not the API": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>maintenance</html>"))
		},
	} {
		r, reads, _ := watch(t, false, tickerRoute, []http.HandlerFunc{quoteAt("61000"), failure, quoteAt("61555")}, watchTicker...)
		wantCode(t, r, 0)
		mustContain(t, name+" stdout", r.stdout, "bid         61000", "STALE, nothing read since ", "bid         61555")
		if strings.Index(r.stdout, "STALE") > strings.Index(r.stdout, "61555") {
			t.Errorf("%s: the reading after the failure is not shown after it:\n%s", name, r.stdout)
		}
		if reads != 4 {
			t.Errorf("%s: reads = %d, want 4", name, reads)
		}
	}
}

func TestWatchThatHasReadNothingSaysSo(t *testing.T) {
	r, _, _ := watch(t, false, tickerRoute, []http.HandlerFunc{answer(http.StatusInternalServerError, "store is down")}, watchTicker...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "nothing has been read yet", "store is down")
}

func TestWatchStopsWhenTheAPIRefusesTheRead(t *testing.T) {
	for status, message := range map[int]string{
		http.StatusUnauthorized: "token expired",
		http.StatusForbidden:    "not allowed",
		http.StatusNotFound:     "ticker not found",
	} {
		r, reads, _ := watch(t, false, tickerRoute, []http.HandlerFunc{quoteAt("61000"), answer(status, message), quoteAt("61555")}, watchTicker...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, message)
		mustNotContain(t, "stdout", r.stdout, "61555")
		if reads != 2 {
			t.Errorf("%d: reads = %d, want it to stop at the second", status, reads)
		}
	}
}

func TestWatchWithJSONPrintsOneDocumentALine(t *testing.T) {
	r, _, _ := watch(t, true, tickerRoute, []http.HandlerFunc{
		quoteAt("61000"), answer(http.StatusInternalServerError, "store is down"), quoteAt("61555"),
	}, append([]string{"-json"}, watchTicker...)...)
	wantCode(t, r, 0)
	lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want one for each reading that succeeded:\n%s", len(lines), r.stdout)
	}
	for i, bid := range []string{"61000", "61555"} {
		var got map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &got); err != nil || got["bid"] != bid {
			t.Errorf("line %d = %s (%v), want bid %s", i+1, lines[i], err, bid)
		}
	}
	// A failed read is not a reading, so it goes to stderr.
	mustContain(t, "stderr", r.stderr, "STALE", "store is down")
	mustNotContain(t, "stdout", r.stdout, "\x1b")
}

func TestFundingRatesCanBeWatched(t *testing.T) {
	r, reads, f := watch(t, false, "GET /v1/exchanges/{exchange}/funding-rates", []http.HandlerFunc{
		answer(http.StatusOK, []FundingRateView{fundingRateOf("bybit", "BTC/USDT:USDT", "0.0001", time.Second)}),
		answer(http.StatusOK, []FundingRateView{fundingRateOf("bybit", "BTC/USDT:USDT", "0.0007", time.Second)}),
	}, "funding-rates", "-watch", "-interval", "1ms", "bybit")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "0.01%", "0.07%")
	if reads != 3 {
		t.Errorf("reads = %d, want 3", reads)
	}
	onlyGets(t, f)
}

func TestWatchWithoutASignInDoesNotKeepTrying(t *testing.T) {
	f := newFakeAPI(t)
	r := f.runSignedOut("", watchTicker...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "auth login")
	if len(f.asked()) != 0 {
		t.Errorf("requests = %+v, want none", f.asked())
	}
}

// watchedCommand is a command that opted into -watch, with two answers of its
// route that differ.
type watchedCommand struct {
	command []string
	args    []string // after the flags
	route   string
	// orders is that a reading also asks for the position's orders.
	orders        bool
	first, second any
	// text and data are what only the first, then only the second, reading
	// shows: as text and with -json.
	text, data [2]string
}

func (c watchedCommand) line(flags ...string) []string {
	return slices.Concat(c.command, flags, c.args)
}

func watchedCommands() []watchedCommand {
	position := func(id, note string) Position {
		return Position{ID: id, Symbol: "BTC/USDT:USDT", Status: PositionStatusOpen, ArbitrageType: "funding",
			LongExchangeID: "bybit", ShortExchangeID: "okx", ErrorMessage: note, UpdatedAt: apiNow}
	}
	balance := func(total string) []Balance {
		return []Balance{{CredentialID: "cred-1", ExchangeID: "bybit", Currency: "USDT",
			Free: decimalOf(total), Total: decimalOf(total), UpdatedAt: apiNow.Add(-5 * time.Second)}}
	}
	return []watchedCommand{
		{
			command: []string{"positions", "list"}, route: "GET /v1/positions",
			first: []Position{position("pos-first", "")}, second: []Position{position("pos-second", "")},
			text: [2]string{"pos-first", "pos-second"}, data: [2]string{"pos-first", "pos-second"},
		},
		{
			command: []string{"positions", "show"}, args: []string{"pos-1"}, route: "GET /v1/positions/{id}", orders: true,
			first: position("pos-1", "first note"), second: position("pos-1", "second note"),
			text: [2]string{"first note", "second note"}, data: [2]string{"first note", "second note"},
		},
		{
			command: []string{"notifications", "list"}, route: "GET /v1/notifications",
			first: inboxOf(time.Second, "first title"), second: inboxOf(time.Second, "second title"),
			text: [2]string{"first title", "second title"}, data: [2]string{"first title", "second title"},
		},
		{
			command: []string{"guard"}, route: "GET /v1/order-guard",
			first: guardData("live", false), second: guardData("live", true),
			text: [2]string{"platform      not halted", "platform      HALTED"}, data: [2]string{`"halted":false`, `"halted":true`},
		},
		{
			command: []string{"balances"}, route: "GET /v1/balances",
			first: balance("150.5"), second: balance("175.25"),
			text: [2]string{"150.5", "175.25"}, data: [2]string{"150.5", "175.25"},
		},
		{
			command: []string{"opportunities", "funding"}, route: "GET /v1/arbitrage/funding",
			first:  []Arbitrage{fundingOpp("AAA/USDT:USDT", "bybit", "okx", "20", "18", true, time.Second)},
			second: []Arbitrage{fundingOpp("BBB/USDT:USDT", "bybit", "okx", "20", "18", true, time.Second)},
			text:   [2]string{"AAA/USDT:USDT", "BBB/USDT:USDT"}, data: [2]string{"AAA/USDT:USDT", "BBB/USDT:USDT"},
		},
		{
			command: []string{"opportunities", "spread"}, route: "GET /v1/arbitrage/spread",
			first:  []Arbitrage{spreadOpp("AAA/USDT:USDT", "bybit", "okx", "0.31", "0.22", "0.09", time.Second)},
			second: []Arbitrage{spreadOpp("BBB/USDT:USDT", "bybit", "okx", "0.31", "0.22", "0.09", time.Second)},
			text:   [2]string{"AAA/USDT:USDT", "BBB/USDT:USDT"}, data: [2]string{"AAA/USDT:USDT", "BBB/USDT:USDT"},
		},
	}
}

func (c watchedCommand) watch(t *testing.T, flags ...string) (result, *fakeAPI) {
	t.Helper()
	f := newFakeAPI(t)
	if c.orders {
		f.onData("GET /v1/positions/{id}/orders", http.StatusOK, []ExchangeOrder{})
	}
	args := c.line("-watch", "-interval", "1ms")
	r, reads := watchOn(t, f, false, c.route,
		[]http.HandlerFunc{answer(http.StatusOK, c.first), answer(http.StatusOK, c.second)}, append(flags, args...)...)
	wantCode(t, r, 0)
	if reads != 3 {
		t.Errorf("reads = %d, want the two answered and the one interrupted", reads)
	}
	return r, f
}

func TestEachWatchedCommandShowsAChange(t *testing.T) {
	for _, c := range watchedCommands() {
		t.Run(strings.Join(c.command, " "), func(t *testing.T) {
			r, f := c.watch(t)
			mustContain(t, "stdout", r.stdout, c.text[0], c.text[1])
			if strings.Index(r.stdout, c.text[0]) > strings.Index(r.stdout, c.text[1]) {
				t.Errorf("the readings are out of order:\n%s", r.stdout)
			}
			if n := strings.Count(r.stdout, "--- "+f.srv.URL+", read at "); n != 2 {
				t.Errorf("readings shown = %d, want 2:\n%s", n, r.stdout)
			}
			mustNotContain(t, "stdout", r.stdout, "\x1b")
			onlyGets(t, f)
		})
	}
}

func TestEachWatchedCommandPrintsOneJSONDocumentALine(t *testing.T) {
	for _, c := range watchedCommands() {
		t.Run(strings.Join(c.command, " "), func(t *testing.T) {
			r, _ := c.watch(t, "-json")
			lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
			if len(lines) != 2 {
				t.Fatalf("lines = %d, want 2:\n%s", len(lines), r.stdout)
			}
			for i, line := range lines {
				if !json.Valid([]byte(line)) {
					t.Errorf("line %d is not JSON: %s", i+1, line)
				}
				mustContain(t, "line", line, c.data[i])
			}
		})
	}
}

func TestIntervalNeedsWatch(t *testing.T) {
	for _, c := range watchedCommands() {
		f := newFakeAPI(t)
		r := f.run("", c.line("-interval", "1s")...)
		wantCode(t, r, 2)
		mustContain(t, "stderr", r.stderr, "-interval needs -watch")
		if len(f.asked()) != 0 {
			t.Errorf("%v: requests = %+v, want none", c.command, f.asked())
		}
	}
}

// A single run exits 1 on an old balance; a watch is there to see it come back.
func TestWatchedBalancesGoOnPastAnOldReading(t *testing.T) {
	readAt := func(age time.Duration) http.HandlerFunc {
		return answer(http.StatusOK, []Balance{{CredentialID: "cred-1", ExchangeID: "bybit", Currency: "USDT",
			Total: decimalOf("150.5"), UpdatedAt: apiNow.Add(-age)}})
	}
	r, reads, _ := watch(t, false, "GET /v1/balances", []http.HandlerFunc{readAt(3 * time.Minute), readAt(5 * time.Second)},
		"balances", "-watch", "-interval", "1ms")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "3m ago STALE", "5s ago")
	if reads != 3 {
		t.Errorf("reads = %d, want 3", reads)
	}
	// Said for the old reading, and not for the one that came back.
	if n := strings.Count(r.stderr, "1 of 1 balance reading(s) are older than 2m0s"); n != 1 {
		t.Errorf("warnings = %d, want 1:\n%s", n, r.stderr)
	}
}

// A reading of one position is two requests, and a failure of the second counts
// like one of the first.
func TestWatchedPositionWhoseOrdersCannotBeRead(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/{id}", http.StatusOK, Position{ID: "pos-1", Status: PositionStatusOpen})
	orders := answer(http.StatusOK, []ExchangeOrder{})
	r, reads := watchOn(t, f, false, "GET /v1/positions/{id}/orders", []http.HandlerFunc{
		orders, answer(http.StatusBadGateway, "restarting"), orders, answer(http.StatusUnauthorized, "token expired"), orders,
	}, "positions", "show", "-watch", "-interval", "1ms", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "STALE, nothing read since ", "list orders", "restarting")
	mustContain(t, "stderr", r.stderr, "token expired")
	if n := strings.Count(r.stdout, "Position pos-1"); n != 2 {
		t.Errorf("readings shown = %d, want the two that were whole:\n%s", n, r.stdout)
	}
	if reads != 4 {
		t.Errorf("reads = %d, want it to stop at the fourth", reads)
	}
}
