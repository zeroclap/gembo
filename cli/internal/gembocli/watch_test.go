package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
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
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}, int(asked.Load()), f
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
