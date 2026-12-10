package gembocli

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// fastPolls makes a wait read again at once.
func fastPolls(t *testing.T) {
	t.Helper()
	old := pollEvery
	pollEvery = time.Millisecond
	t.Cleanup(func() { pollEvery = old })
}

func at(status PositionStatus) Position {
	return Position{
		ID: "pos-a", Symbol: "BTC/USDT:USDT", Status: status,
		LongExchangeID: "bybit", ShortExchangeID: "okx",
	}
}

// readings answers each read of a position with the next of ps, and the last
// one from then on.
func readings(f *fakeAPI, id string, ps ...Position) {
	var mu sync.Mutex
	f.on("GET /v1/positions/"+id, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := ps[0]
		if len(ps) > 1 {
			ps = ps[1:]
		}
		reply(w, http.StatusOK, p)
	})
}

func reads(f *fakeAPI) int { return len(f.askedFor(http.MethodGet, "/v1/positions/")) }

// onlyReads fails on any request that changes something.
func onlyReads(t *testing.T, f *fakeAPI) {
	t.Helper()
	for _, c := range f.asked() {
		if c.Method != http.MethodGet {
			t.Errorf("wait sent %s %s", c.Method, c.Path)
		}
	}
}

func TestWaitReadsUntilThePositionIsThere(t *testing.T) {
	fastPolls(t)
	for name, tc := range map[string]struct {
		args []string
		seen []Position
		want string
	}{
		"closed": {nil, []Position{at("closing"), at("closing"), at("closed")}, "Position pos-a is closed."},
		"open":   {[]string{"-for", "open"}, []Position{at("pending"), at("opening"), at("open")}, "Position pos-a is open."},
		// The close is asked for by someone else while we wait.
		"closed from open": {nil, []Position{at("open"), at("closing"), at("closed")}, "Position pos-a is closed."},
		// An open that position-manager refuses.
		"failed": {[]string{"-for", "failed"}, []Position{at("pending"), at("opening"), at("failed")}, "Position pos-a is failed."},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t)
			readings(f, "pos-a", tc.seen...)
			r := f.run("", append(append([]string{"positions", "wait"}, tc.args...), "pos-a")...)
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, tc.want)
			if got := reads(f); got != len(tc.seen) {
				t.Errorf("%d reads, want %d", got, len(tc.seen))
			}
			onlyReads(t, f)
		})
	}
}

// A position that will not get there by itself is not waited for until the time
// is up.
func TestWaitGivesUpAtOnce(t *testing.T) {
	fastPolls(t)
	refused := at("open")
	refused.ErrorMessage = CloseNotSentNote + "order guard: mode_off"
	failedClose := at("partially_open")
	failedClose.CloseReason = CloseReasonFailed
	failedClose.ErrorMessage = "close failed: venue down"
	notUndone := at("open")
	notUndone.CloseReason = CloseReasonFailed

	for name, tc := range map[string]struct {
		forStatus string
		seen      []Position
		want      []string
	}{
		"close not sent":      {"closed", []Position{refused}, []string{"still held", "mode_off"}},
		"close failed":        {"closed", []Position{failedClose}, []string{"still held", "venue down"}},
		"put back":            {"closed", []Position{at("closing"), at("open")}, []string{"still held"}},
		"failed position":     {"closed", []Position{at("failed")}, []string{"it failed"}},
		"open failed":         {"open", []Position{at("opening"), at("failed")}, []string{"will not open"}},
		"opened in part":      {"open", []Position{at("partially_open")}, []string{"will not open"}},
		"open not undone":     {"open", []Position{notUndone}, []string{"will not open"}},
		"closed, not opening": {"open", []Position{at("closed")}, []string{"will not open"}},
		"opened, not failed":  {"failed", []Position{at("opening"), at("open")}, []string{"will not fail"}},
		"held in part":        {"failed", []Position{at("partially_open")}, []string{"will not fail"}},
		"closing, not failed": {"failed", []Position{at("closing")}, []string{"will not fail"}},
		"closed, not failed":  {"failed", []Position{at("closed")}, []string{"will not fail"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t)
			readings(f, "pos-a", tc.seen...)
			r := f.run("", "positions", "wait", "-for", tc.forStatus, "-timeout", "1m", "pos-a")
			wantCode(t, r, 1)
			mustContain(t, "stdout", r.stdout, append(tc.want, "is not "+tc.forStatus)...)
			if got := reads(f); got != len(tc.seen) {
				t.Errorf("%d reads, want %d", got, len(tc.seen))
			}
		})
	}
}

// An open position with no close asked for may yet be closed: it is waited for
// until the time is up.
func TestWaitTimesOut(t *testing.T) {
	fastPolls(t)
	for _, status := range []PositionStatus{"open", "partially_open", "closing", "pending"} {
		f := newFakeAPI(t)
		readings(f, "pos-a", at(status))
		r := f.run("", "positions", "wait", "-timeout", "50ms", "pos-a")
		wantCode(t, r, 1)
		mustContain(t, "stdout", r.stdout, "still "+string(status)+" after 50ms")
		if reads(f) < 2 {
			t.Errorf("%s: %d reads, want more than one", status, reads(f))
		}
	}
}

// An API that is restarting is asked again; one that refuses is not.
func TestWaitWhenReadingFails(t *testing.T) {
	fastPolls(t)

	f := newFakeAPI(t)
	var mu sync.Mutex
	asked := 0
	f.on("GET /v1/positions/pos-a", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if asked++; asked < 3 {
			fail(w, http.StatusBadGateway, "bad_gateway", "restarting")
			return
		}
		reply(w, http.StatusOK, at("closed"))
	})
	wantCode(t, f.run("", "positions", "wait", "pos-a"), 0)

	for status, code := range map[int]string{http.StatusNotFound: "not_found", http.StatusUnauthorized: "unauthorized"} {
		f := newFakeAPI(t)
		f.on("GET /v1/positions/pos-a", func(w http.ResponseWriter, _ *http.Request) { fail(w, status, code, "no") })
		r := f.run("", "positions", "wait", "-timeout", "1m", "pos-a")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, code)
		if reads(f) != 1 {
			t.Errorf("%s: %d reads, want 1", code, reads(f))
		}
	}

	down := newFakeAPI(t)
	down.on("GET /v1/positions/pos-a", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusBadGateway, "bad_gateway", "restarting")
	})
	r := down.run("", "positions", "wait", "-timeout", "50ms", "pos-a")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "bad_gateway")
}

func TestWaitNotSignedInFailsAtOnce(t *testing.T) {
	f := newFakeAPI(t)
	start := time.Now()
	r := f.runSignedOut("", "positions", "wait", "-timeout", "1m", "pos-a")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in")
	if time.Since(start) > 10*time.Second {
		t.Error("waited although it was not signed in")
	}
}

func TestWaitJSONPrintsThePosition(t *testing.T) {
	fastPolls(t)
	for status, code := range map[PositionStatus]int{"closed": 0, "failed": 1} {
		f := newFakeAPI(t)
		readings(f, "pos-a", at(status))
		r := f.run("", "-json", "positions", "wait", "pos-a")
		wantCode(t, r, code)
		var p Position
		if err := json.Unmarshal([]byte(r.stdout), &p); err != nil || p.Status != status {
			t.Errorf("json = %s (%v)", r.stdout, err)
		}
	}
}

func TestWaitWrongUsageAsksNothing(t *testing.T) {
	for _, args := range [][]string{
		{"positions", "wait"},
		{"positions", "wait", "a", "b"},
		{"positions", "wait", "-for", "flat", "pos-a"},
		{"positions", "wait", "-timeout", "0", "pos-a"},
		{"positions", "wait", "-timeout", "-1s", "pos-a"},
		{"flatten", "-wait", "-1s"},
	} {
		f := newFakeAPI(t)
		wantCode(t, f.run("", args...), 2)
		if got := f.asked(); len(got) != 0 {
			t.Errorf("%s asked %v", strings.Join(args, " "), got)
		}
	}
}

// flattenAPI has two open positions, which read as given once closes are asked.
func flattenAPI(t *testing.T, a, b []Position) *fakeAPI {
	t.Helper()
	f := positionsAPI(t)
	first, second := at("open"), at("open")
	second.ID = "pos-b"
	f.onData("GET /v1/positions", http.StatusOK, []Position{first, second})
	for i := range b {
		b[i].ID = "pos-b"
	}
	readings(f, "pos-a", a...)
	readings(f, "pos-b", b...)
	return f
}

func TestFlattenWaitsForTheCloses(t *testing.T) {
	fastPolls(t)
	f := flattenAPI(t,
		[]Position{at("closing"), at("closed")},
		[]Position{at("closing"), at("closing"), at("closed")})
	r := f.run("", "flatten", "-yes", "-wait", "1m")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "pos-a BTC/USDT:USDT: closed\n", "pos-b BTC/USDT:USDT: closed\n", "0 needing attention")
	mustContain(t, "stderr", r.stderr, "Waiting up to 1m0s for 2 close(s)")
}

func TestFlattenWaitFailsOnWhatDoesNotClose(t *testing.T) {
	fastPolls(t)
	refused := at("open")
	refused.ErrorMessage = CloseNotSentNote + "order guard: mode_off"
	f := flattenAPI(t, []Position{refused}, []Position{at("closing")})
	r := f.run("", "-json", "flatten", "-yes", "-wait", "50ms")
	wantCode(t, r, 1)
	var results []flattenResult
	if err := json.Unmarshal([]byte(r.stdout), &results); err != nil || len(results) != 2 {
		t.Fatalf("json = %s (%v)", r.stdout, err)
	}
	for i, want := range []string{"mode_off", "still closing after 50ms"} {
		if results[i].Result != flattenNotClosed || !strings.Contains(results[i].Error, want) {
			t.Errorf("result %d = %+v, want not closed: %s", i, results[i], want)
		}
	}
}

// A close that the mode holds back will not happen, so there is nothing to wait
// for.
func TestFlattenDoesNotWaitForAHeldBackClose(t *testing.T) {
	f := flattenAPI(t, []Position{at("closing")}, []Position{at("closing")})
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("off", false))
	r := f.run("", "flatten", "-yes", "-wait", "1m")
	wantCode(t, r, 1)
	if got := reads(f); got != 0 {
		t.Errorf("%d reads, want none", got)
	}
	mustNotContain(t, "stderr", r.stderr, "Waiting")
}
