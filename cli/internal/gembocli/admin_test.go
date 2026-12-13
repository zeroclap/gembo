package gembocli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthSaysTheAPIAnswersAndNeedsNoSignIn(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/health", http.StatusOK, map[string]string{"status": "ok"})
	r := f.runSignedOut("", "health")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "The API "+f.srv.URL+" answers.")

	// Signed in, it still sends no token.
	wantCode(t, f.run("", "health"), 0)
	for _, c := range f.asked() {
		if c.Auth != "" {
			t.Errorf("health sent a token: %+v", c)
		}
	}

	r = f.runSignedOut("", "-json", "health")
	wantCode(t, r, 0)
	var got map[string]string
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got["status"] != "ok" {
		t.Errorf("stdout = %s (%v)", r.stdout, err)
	}
}

func TestHealthShowsTheFundingHistoryOfEachVenue(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/health", http.StatusOK, map[string]any{
		"status": "ok",
		"funding_history": []map[string]any{
			{"exchange_id": "bybit", "reported": true, "tracked": 842, "complete": 840, "pending": 1, "errors": 1, "newest_settlement_age_seconds": 185},
			{"exchange_id": "gate", "reported": true, "tracked": 3, "pending": 3, "newest_settlement_age_seconds": nil},
			{"exchange_id": "okx\x1b[2J", "reported": false},
		},
	})
	r := f.runSignedOut("", "health")
	wantCode(t, r, 0)
	for _, want := range []string{
		"The API " + f.srv.URL + " answers.",
		"Funding history of the last 7 days:",
		"VENUE    CONTRACTS  COMPLETE  PENDING  ERRORS  NEWEST SETTLEMENT",
		"bybit    842        840       1        1       3m ago",
		"gate     3          0         3        0       none",
		"okx?[2J  not reported by market-data-collector",
	} {
		mustContain(t, "stdout", r.stdout, want)
	}
}

// What cannot be read is said, and the API still answers.
func TestHealthWhenTheFundingHistoryCannotBeRead(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/health", http.StatusOK, map[string]string{"status": "ok", "funding_history_error": "unavailable"})
	r := f.runSignedOut("", "health")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "could not be read: unavailable.")
}

func TestHealthOfAnAPIThatIsDownExitsOne(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	r := runCLI(t, "", map[string]string{envConfigDir: t.TempDir()}, "-api", down.URL, "health")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "the API "+down.URL+" does not answer")
	mustNotContain(t, "stdout", r.stdout, "answers")
}

func TestHealthTakesNothingElseForAnAnswer(t *testing.T) {
	for name, tt := range map[string]struct {
		handler http.HandlerFunc
		want    string
	}{
		"a proxy with nothing behind it": {func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "bad gateway", http.StatusBadGateway)
		}, "does not answer"},
		"another service": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>hello</html>"))
		}, "does not answer"},
		"not ok": {func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]string{"status": "starting"})
		}, "not that it is ok"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t)
			f.on("GET /v1/health", tt.handler)
			r := f.run("", "health")
			wantCode(t, r, 1)
			mustContain(t, "stderr", r.stderr, tt.want)
		})
	}
}

func flushAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("DELETE /v1/flush", http.StatusOK, map[string]int{"deleted_keys": 4217})
	return f
}

func TestFlushWithoutAYesSendsNothing(t *testing.T) {
	for _, answer := range []string{"n\n", "\n", ""} {
		f := flushAPI(t)
		r := f.run(answer, "flush")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, f.srv.URL, "market data", "not confirmed")
		if got := f.asked(); len(got) != 0 {
			t.Errorf("sent %+v, want nothing", got)
		}
	}
	f := flushAPI(t)
	wantCode(t, f.run("", "-json", "flush"), 2)
	wantCode(t, f.run("", "flush", "extra"), 2)
	// With no session there is nothing to ask about.
	r := f.runSignedOut("y\n", "flush")
	wantCode(t, r, 1)
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	if got := f.asked(); len(got) != 0 {
		t.Errorf("sent %+v, want nothing", got)
	}
}

func TestFlushSaysHowManyKeysWereDeleted(t *testing.T) {
	f := flushAPI(t)
	r := f.run("y\n", "flush")
	wantCode(t, r, 0)
	oneChange(t, f, "DELETE", "/v1/flush")
	mustContain(t, "stdout", r.stdout, "Deleted 4217 key(s)", f.srv.URL)

	r = f.run("", "-json", "flush", "-yes")
	wantCode(t, r, 0)
	var got map[string]int
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got["deleted_keys"] != 4217 {
		t.Errorf("stdout = %s (%v)", r.stdout, err)
	}
}
