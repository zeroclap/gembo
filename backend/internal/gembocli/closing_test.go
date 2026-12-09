package gembocli

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// closingPosition has been closing for age by the fake API's clock.
func closingPosition(id string, age time.Duration) domain.Position {
	return domain.Position{
		ID: id, Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusClosing,
		LongExchangeID: "bybit", ShortExchangeID: "okx", UpdatedAt: apiNow.Add(-age),
	}
}

func closingAPI(t *testing.T, ps ...domain.Position) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/positions", http.StatusOK, ps)
	f.onData("GET /v1/order-guard", http.StatusOK, guardData("live", false))
	return f
}

func TestFlattenPassesACloseUnderWayAndSaysHowLong(t *testing.T) {
	for _, age := range []time.Duration{0, 30 * time.Second, 5 * time.Minute} {
		f := closingAPI(t, closingPosition("pos-a", age))
		r := f.run("", "flatten")
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, "pos-a BTC/USDT:USDT: already closing for "+age.String()+"\n", "0 needing attention")
		mustNotContain(t, "stdout", r.stdout, "stale", "Restarting position-manager")
	}
}

// The database stamps the position and the API the reply, and their clocks can
// differ a little: a close seen as starting after the reply is new, not negative.
func TestFlattenReadsACloseStampedAfterTheReplyAsNew(t *testing.T) {
	f := closingAPI(t, closingPosition("pos-a", -2*time.Second))
	r := f.run("", "flatten")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "already closing for 0s")
}

func TestFlattenFailsOnAStaleClose(t *testing.T) {
	f := positionsAPI(t)
	open := closingPosition("pos-b", 0)
	open.Status = domain.PositionStatusOpen
	f.onData("GET /v1/positions", http.StatusOK, []domain.Position{closingPosition("pos-a", 12*time.Minute), open})

	r := f.run("", "flatten", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"pos-a BTC/USDT:USDT: stale closing (closing for 12m0s, longer than 5m0s)",
		"pos-b BTC/USDT:USDT: close requested",
		"2 position(s): 1 needing attention",
		"takes no second close", "Restarting position-manager")
	if got := closeCalls(f); len(got) != 1 || got[0] != "/v1/positions/pos-b/close" {
		t.Fatalf("close calls = %v, want only pos-b", got)
	}
}

func TestFlattenStaleAfterMovesTheLine(t *testing.T) {
	for _, tc := range []struct {
		age   time.Duration
		after string
		code  int
	}{
		{5*time.Minute + time.Second, "5m", 1},
		{12 * time.Minute, "15m", 0},
		{30 * time.Second, "10s", 1},
	} {
		f := closingAPI(t, closingPosition("pos-a", tc.age))
		r := f.run("", "flatten", "-stale-after", tc.after)
		if r.code != tc.code {
			t.Errorf("closing for %s with -stale-after %s: exit %d, want %d\n%s", tc.age, tc.after, r.code, tc.code, r.stdout)
		}
	}
}

func TestFlattenRefusesAStaleAfterThatIsNotPositive(t *testing.T) {
	for _, v := range []string{"0", "-1m", "soon"} {
		f := closingAPI(t, closingPosition("pos-a", time.Hour))
		r := f.run("", "flatten", "-stale-after", v)
		wantCode(t, r, 2)
		if got := f.asked(); len(got) != 0 {
			t.Errorf("-stale-after %s: asked the API %v", v, got)
		}
	}
}

// What cannot be dated is never reported as fine.
func TestFlattenTreatsAnUnknownAgeAsStale(t *testing.T) {
	undated := closingPosition("pos-a", 0)
	undated.UpdatedAt = time.Time{}
	noPositionTime := closingAPI(t, undated)

	noReplyTime := newFakeAPI(t)
	noReplyTime.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []domain.Position{closingPosition("pos-a", 0)}, "error": nil})
	})

	for name, f := range map[string]*fakeAPI{"no updated_at": noPositionTime, "no ts": noReplyTime} {
		r := f.run("", "flatten")
		if r.code != 1 {
			t.Errorf("%s: exit %d, want 1\n%s", name, r.code, r.stdout)
		}
		mustContain(t, name, r.stdout, "stale closing (closing for an unknown time)")
	}
}

func TestFlattenJSONSaysHowLongEachHasBeenClosing(t *testing.T) {
	undated := closingPosition("pos-c", 0)
	undated.UpdatedAt = time.Time{}
	f := closingAPI(t, closingPosition("pos-a", 0), closingPosition("pos-b", 12*time.Minute), undated)

	r := f.run("", "-json", "flatten", "-yes")
	wantCode(t, r, 1)
	var out []map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || len(out) != 3 {
		t.Fatalf("stdout is not the three results: %v\n%s", err, r.stdout)
	}
	// 0 seconds is stated, and an unknown age is not stated as 0.
	if out[0]["result"] != flattenAlreadyClosed || out[0]["closing_for_seconds"] != float64(0) {
		t.Errorf("new close = %v", out[0])
	}
	if out[1]["result"] != flattenStaleClosing || out[1]["closing_for_seconds"] != float64(720) || out[1]["error"] == nil {
		t.Errorf("old close = %v", out[1])
	}
	if _, stated := out[2]["closing_for_seconds"]; stated || out[2]["result"] != flattenStaleClosing {
		t.Errorf("undated close = %v", out[2])
	}
}

func TestListSaysHowLongAPositionHasBeenClosing(t *testing.T) {
	open := closingPosition("pos-b", time.Hour)
	open.Status = domain.PositionStatusOpen
	f := closingAPI(t, closingPosition("pos-a", 7*time.Minute+3*time.Second), open)

	r := f.run("", "positions", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "CLOSING FOR", "7m3s")
	// Only a closing position has such an age.
	mustNotContain(t, "stdout", r.stdout, "1h0m0s")
}

func TestShowSaysHowLongAPositionHasBeenClosing(t *testing.T) {
	for age, want := range map[time.Duration]string{
		20 * time.Second: "status      closing for 20s (",
		12 * time.Minute: "status      closing for 12m0s, longer than 5m0s (",
	} {
		f := newFakeAPI(t)
		f.onData("GET /v1/positions/pos-a", http.StatusOK, closingPosition("pos-a", age))
		f.onData("GET /v1/positions/pos-a/orders", http.StatusOK, []any{})
		r := f.run("", "positions", "show", "pos-a")
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, want)
	}
}

// refusingClose is an API that takes no close of pos-a and serves it as p.
func refusingClose(t *testing.T, p domain.Position) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.on("POST /v1/positions/pos-a/close", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "invalid_status", "position must be 'open' or 'partially_open' to close")
	})
	f.onData("GET /v1/positions/pos-a", http.StatusOK, p)
	return f
}

func TestCloseOfAClosingPositionFailsAndSaysHowLong(t *testing.T) {
	r := refusingClose(t, closingPosition("pos-a", 20*time.Second)).run("", "positions", "close", "pos-a")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "invalid_status", "position pos-a: closing for 20s.", "gembo positions show pos-a")
	mustNotContain(t, "stderr", r.stderr, "Restarting position-manager")

	r = refusingClose(t, closingPosition("pos-a", 12*time.Minute)).run("", "positions", "close", "pos-a")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "invalid_status", "closing for 12m0s, longer than 5m0s.", "Restarting position-manager")
}

// The refusal stands as the API gave it when there is no age to add.
func TestARefusedCloseOfAnythingElseIsLeftAsItIs(t *testing.T) {
	closed := closingPosition("pos-a", time.Hour)
	closed.Status = domain.PositionStatusClosed
	unreadable := refusingClose(t, closed)
	unreadable.on("GET /v1/positions/pos-a", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal", "database is down")
	})

	for name, f := range map[string]*fakeAPI{"not closing": refusingClose(t, closed), "cannot be read": unreadable} {
		r := f.run("", "positions", "close", "pos-a")
		if r.code != 1 {
			t.Errorf("%s: exit %d, want 1", name, r.code)
		}
		mustContain(t, name, r.stderr, "invalid_status", "HTTP 409")
		mustNotContain(t, name, r.stderr, "closing for", "database is down")
	}
}
