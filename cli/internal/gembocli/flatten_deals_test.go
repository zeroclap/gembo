package gembocli

import (
	"encoding/json"
	"net/http"
	"testing"
)

// flatten cancels what is waiting to enter before it closes (issue #362).

func waitingDeal(id string, state DealState) DealSummary {
	return DealSummary{ID: id, Symbol: "ETH/USDT:USDT", State: state, LongExchangeID: "bybit", ShortExchangeID: "okx"}
}

func withWaiting(f *fakeAPI, deals ...DealSummary) {
	f.onData("GET /v1/deals", http.StatusOK, deals)
	f.on("POST /v1/deals/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, Deal{ID: r.PathValue("id"), State: "cancelled"})
	})
}

func TestFlattenCancelsWaitingDealsBeforeItCloses(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen)
	withWaiting(f, waitingDeal("d1", dealArmed), waitingDeal("d2", dealProposed))

	r := f.run("y\n", "flatten")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, "Cancel 2 waiting deal(s) and ask position-manager to close 1 position(s) on "+f.srv.URL+"?")
	mustContain(t, "stdout", r.stdout, "Waiting to enter:", "deal d1 ETH/USDT:USDT: cancelled", "deal d2 ETH/USDT:USDT: cancelled",
		"pos-a BTC/USDT:USDT: close requested", "3 waiting deal(s) and position(s): 0 needing attention")
	mustContain(t, "deals query", f.askedFor("GET", "/v1/deals")[0].Path, "state=proposed%2Carmed")

	// The deals are cancelled first, and the positions are listed again after.
	var order []string
	for _, c := range f.asked() {
		switch {
		case c.Method == http.MethodPost:
			order = append(order, c.Path)
		case c.Method == http.MethodGet && len(c.Path) >= len("/v1/positions?") && c.Path[:len("/v1/positions?")] == "/v1/positions?":
			order = append(order, "list")
		}
	}
	want := []string{"list", "/v1/deals/d1/cancel", "/v1/deals/d2/cancel", "list", "/v1/positions/pos-a/close"}
	if len(order) != len(want) {
		t.Fatalf("requests = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("requests = %v, want %v", order, want)
		}
	}
}

func TestFlattenCancelsWaitingDealsWithNoPosition(t *testing.T) {
	f := positionsAPI(t)
	withWaiting(f, waitingDeal("d1", dealArmed))

	r := f.run("", "-json", "flatten", "-yes")
	wantCode(t, r, 0)
	var out []flattenResult
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	if len(out) != 1 || out[0].DealID != "d1" || out[0].PositionID != "" || out[0].Result != flattenCancelled {
		t.Fatalf("results = %+v", out)
	}
}

func TestFlattenReportsADealItCouldNotCancel(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen)
	withWaiting(f, waitingDeal("d1", dealArmed))
	f.on("POST /v1/deals/{id}/cancel", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "not_cancellable", "the deal has entered")
	})

	r := f.run("", "flatten", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "deal d1 ETH/USDT:USDT: not cancelled", "not_cancellable",
		"pos-a BTC/USDT:USDT: close requested", "1 needing attention")
}

func TestFlattenClosesPositionsWhenDealsCannotBeListed(t *testing.T) {
	f := positionsAPI(t, PositionStatusOpen)
	f.on("GET /v1/deals", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "deals_unavailable", "no database")
	})

	r := f.run("", "flatten", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "waiting deals could not be listed")
	mustContain(t, "stdout", r.stdout, "pos-a BTC/USDT:USDT: close requested", "waiting deals could not be listed")
	if got := closeCalls(f); len(got) != 1 {
		t.Fatalf("close calls = %v", got)
	}
}

func TestFlattenNotConfirmedCancelsNothing(t *testing.T) {
	f := positionsAPI(t)
	withWaiting(f, waitingDeal("d1", dealArmed))

	r := f.run("n\n", "flatten")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "Cancel 1 waiting deal(s) on", "not confirmed, nothing was sent")
	if got := f.askedFor("POST", "/v1/deals"); len(got) != 0 {
		t.Fatalf("cancelled anyway: %v", got)
	}
}
