package gembocli

// "deals enter" and "deals cancel" (issue #214).

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
)

// "deals enter" is "positions open" under the deal's name: the same requests,
// the same question and the same body.
func TestDealsEnterIsPositionsOpen(t *testing.T) {
	flags := openArgs[2:]
	var bodies []map[string]any
	var asked [][]string
	for _, command := range [][]string{{"positions", "open"}, {"deals", "enter"}} {
		f := openAPI(t, "live", true)
		f.onData("POST /v1/deals", http.StatusCreated, Position{ID: "pos-1", DealID: "deal-1", Status: PositionStatusPending})
		r := f.run("y\n", append(append([]string{}, command...), flags...)...)
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, "Created position pos-1 (pending), deal deal-1.", "positions show pos-1")
		mustContain(t, "stderr", r.stderr, "Create this position on "+f.srv.URL+"?")

		calls := createCalls(f)
		if len(calls) != 1 {
			t.Fatalf("%v: create calls = %d, want 1", command, len(calls))
		}
		bodies = append(bodies, decodeBody(t, calls[0]))
		var paths []string
		for _, c := range f.asked() {
			paths = append(paths, c.Method+" "+c.Path)
		}
		asked = append(asked, paths)
	}
	if !reflect.DeepEqual(bodies[0], bodies[1]) || !reflect.DeepEqual(asked[0], asked[1]) {
		t.Errorf("positions open sent %v %v, deals enter %v %v", asked[0], bodies[0], asked[1], bodies[1])
	}
	if bodies[1]["enter"] != EnterNow {
		t.Errorf("enter = %v, want %q", bodies[1]["enter"], EnterNow)
	}
}

func TestDealsEnterNamesItselfInItsUsageErrors(t *testing.T) {
	f := openAPI(t, "live", true)
	r := f.run("", "deals", "enter", "not-a-ref!")
	wantCode(t, r, 2)
	mustContain(t, "stderr", r.stderr, "deals enter takes a REF")
	if len(f.asked()) != 0 {
		t.Errorf("requests = %+v", f.asked())
	}
}

// cancelAPI serves an armed deal and takes its cancel.
func cancelAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	armed := Deal{ID: "deal-9", OpportunityKey: "funding|BTC/USDT:USDT|okx|bybit", Origin: "operator", State: "armed"}
	f.onData("GET /v1/deals/deal-9", http.StatusOK, DealTrace{Deal: armed})
	cancelled := armed
	cancelled.State, cancelled.EndReason = "cancelled", "cancelled"
	f.onData("POST /v1/deals/deal-9/cancel", http.StatusOK, cancelled)
	return f
}

func TestDealsCancelAsksAndThenCancels(t *testing.T) {
	f := cancelAPI(t)
	r := f.run("y\n", "deals", "cancel", "deal-9")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, "It sends no order.",
		"Cancel deal deal-9 (funding|BTC/USDT:USDT|okx|bybit, armed) on "+f.srv.URL+"?")
	mustContain(t, "stdout", r.stdout, "Cancelled deal deal-9 on "+f.srv.URL+". No order was sent.")
	if got := f.askedFor("POST", "/v1/deals/deal-9/cancel"); len(got) != 1 {
		t.Errorf("cancel calls = %d, want 1", len(got))
	}
}

func TestDealsCancelWithoutAnAnswerCancelsNothing(t *testing.T) {
	for _, stdin := range []string{"n\n", "\n", ""} {
		f := cancelAPI(t)
		r := f.run(stdin, "deals", "cancel", "deal-9")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "not confirmed, nothing was sent")
		if got := f.askedFor("POST", "/v1/deals"); len(got) != 0 {
			t.Errorf("%q: sent %+v", stdin, got)
		}
	}
}

func TestDealsCancelForAScript(t *testing.T) {
	f := cancelAPI(t)
	r := f.run("", "-json", "deals", "cancel", "deal-9")
	wantCode(t, r, 2)
	if len(f.asked()) != 0 {
		t.Errorf("-json without -yes sent %+v", f.asked())
	}

	// -yes may follow the ID, and then nothing is read before the cancel.
	r = f.run("", "-json", "deals", "cancel", "deal-9", "-yes")
	wantCode(t, r, 0)
	var got Deal
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.ID != "deal-9" || got.State != "cancelled" {
		t.Errorf("stdout = %s (%v), want the cancelled deal", r.stdout, err)
	}
	if asked := f.asked(); len(asked) != 1 || asked[0].Method != http.MethodPost {
		t.Errorf("requests = %+v, want the cancel alone", asked)
	}
}

func TestDealsCancelSaysWhyTheAPIRefused(t *testing.T) {
	f := cancelAPI(t)
	f.on("POST /v1/deals/deal-9/cancel", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "deal_has_position", "the deal is held and has position pos-1: end it through the position")
	})
	r := f.run("", "deals", "cancel", "-yes", "deal-9")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "deal_has_position", "has position pos-1")
	mustNotContain(t, "stdout", r.stdout, "Cancelled")
}

func TestDealsCancelTakesOneDealID(t *testing.T) {
	f := cancelAPI(t)
	for _, args := range [][]string{{"deals", "cancel"}, {"deals", "cancel", "a", "b"}} {
		r := f.run("", args...)
		wantCode(t, r, 2)
		mustContain(t, "stderr", r.stderr, "deals cancel takes one deal ID")
	}
	if len(f.asked()) != 0 {
		t.Errorf("requests = %+v", f.asked())
	}
}
