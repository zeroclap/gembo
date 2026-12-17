package gembocli

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// edgeAPI is openAPI with opportunities: for openArgs, a funding one with a net
// APR after fees of 18.2% and a spread one with a net spread of 0.09%.
func edgeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := openAPI(t, "live", true)
	f.onData("GET /v1/arbitrage/funding", http.StatusOK, fundingRows())
	f.onData("GET /v1/arbitrage/spread", http.StatusOK, spreadRows())
	return f
}

// with is openArgs and more, in a slice of its own.
func with(more ...string) []string {
	return append(append([]string{}, openArgs...), more...)
}

// openingNothing checks that a run created nothing and never asked.
func openingNothing(t *testing.T, f *fakeAPI, r result) {
	t.Helper()
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "nothing was created")
	mustNotContain(t, "stderr", r.stderr, "Create this position")
	if len(createCalls(f)) != 0 {
		t.Fatal("a position was created")
	}
}

func TestOpenShowsTheFundingEdgeBeforeItAsks(t *testing.T) {
	f := edgeAPI(t)
	r := f.run("n\n", openArgs...)
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout,
		"edge      net APR after fees 18.2% (APR 20.5%, net rate 0.03% per 8h, open spread 0.0311%, exit spread —, book round trip —)",
		"payment   next 2020-03-01T12:00:00Z (in 2h 0m), on both legs together: +0.01% of the size",
		"quotes    the older is 2s old; computed 3s ago")
	mustNotContain(t, "stdout", r.stdout, "nothing is compared")
	mustContain(t, "stderr", r.stderr, "Create this position")
	if len(f.askedFor("GET", "/v1/arbitrage/spread")) != 0 {
		t.Error("a funding position read the spread opportunities")
	}
}

func TestOpenShowsTheSpreadEdge(t *testing.T) {
	for _, flag := range []string{"-target-spread", "-stop-loss-spread"} {
		f := edgeAPI(t)
		r := f.run("n\n", with(flag, "0.05")...)
		wantCode(t, r, 1)
		mustContain(t, "stdout", r.stdout, "edge      net spread 0.09% (spread 0.31% less round-trip fees 0.22%)")
		mustNotContain(t, "stdout", r.stdout, "net APR")
		if len(f.askedFor("GET", "/v1/arbitrage/funding")) != 0 {
			t.Errorf("%s: a spread position read the funding opportunities", flag)
		}
	}
}

func TestOpenCreatesNothingWhenTheEdgeIsBelowTheMinimum(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{with("-min-net-apr", "18.3"), "the net APR after fees is 18.2%, below -min-net-apr 18.3"},
		{with("-target-spread", "0.05", "-min-net-spread", "0.1"), "the net spread is 0.09%, below -min-net-spread 0.1"},
		{with("-stop-loss-spread", "1", "-min-net-spread", "0.1"), "the net spread is 0.09%, below -min-net-spread 0.1"},
	} {
		// -yes answers the question; it does not lower the minimum.
		for _, yes := range [][]string{nil, {"-yes"}} {
			f := edgeAPI(t)
			r := f.run("y\n", append(tc.args[:len(tc.args):len(tc.args)], yes...)...)
			openingNothing(t, f, r)
			mustContain(t, "stderr", r.stderr, tc.want)
			mustContain(t, "stdout", r.stdout, "edge      ")
		}
	}
}

func TestOpenGoesOnWhenTheEdgeIsAtLeastTheMinimum(t *testing.T) {
	for _, args := range [][]string{
		with("-min-net-apr", "18.2"),
		with("-min-net-apr", "-5"),
		with("-target-spread", "0.05", "-min-net-spread", "0.09"),
	} {
		f := edgeAPI(t)
		r := f.run("y\n", args...)
		wantCode(t, r, 0)
		if len(createCalls(f)) != 1 {
			t.Errorf("gembo %v: create calls = %d, want 1", args, len(createCalls(f)))
		}
		// The API is sent the minimum too, to hold against its own read.
		body := decodeBody(t, createCalls(f)[0])
		sent := body["min_net_apr"]
		if body["min_net_spread"] != nil {
			sent = body["min_net_spread"]
		}
		flag := len(args) - 1
		if sent != args[flag] {
			t.Errorf("gembo %v: create request = %v, want the minimum %s", args, body, args[flag])
		}
	}
}

func TestOpenCreatesNothingWhenTheOpportunityIsGone(t *testing.T) {
	gone := []string{"positions", "open", "-symbol", "DOGE/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "1", "-yes"}
	f := edgeAPI(t)
	r := f.run("", append(gone, "-min-net-apr", "0")...)
	openingNothing(t, f, r)
	mustContain(t, "stderr", r.stderr, "-min-net-apr cannot be met, because there is no funding opportunity for DOGE/USDT:USDT, long bybit, short okx")

	// The same two exchanges the other way round are a different trade.
	f = edgeAPI(t)
	r = f.run("", "positions", "open", "-symbol", "BTC/USDT:USDT", "-long", "okx", "-short", "bybit", "-size", "1",
		"-target-spread", "0.05", "-min-net-spread", "0", "-yes")
	openingNothing(t, f, r)
	mustContain(t, "stderr", r.stderr, "there is one the other way round: buy (long) bybit, sell (short) okx")
}

func TestOpenCreatesNothingWhenTheEdgeCannotBeRead(t *testing.T) {
	f := edgeAPI(t)
	f.on("GET /v1/arbitrage/funding", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal_error", "store is down")
	})
	r := f.run("", with("-min-net-apr", "1", "-yes")...)
	openingNothing(t, f, r)
	mustContain(t, "stderr", r.stderr, "-min-net-apr cannot be checked", "store is down")

	// With nothing to compare, it is said and the open goes on.
	r = f.run("", with("-yes")...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "edge      the funding opportunities could not be read", "store is down", "so nothing is compared", "Created position pos-1")
}

func TestOpenWithoutAMinimumSaysThereIsNoOpportunityAndGoesOn(t *testing.T) {
	f := edgeAPI(t)
	r := f.run("y\n", "positions", "open", "-symbol", "DOGE/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "edge      there is no funding opportunity for DOGE/USDT:USDT, long bybit, short okx, so nothing is compared", "Created position pos-1")
	if len(createCalls(f)) != 1 {
		t.Errorf("create calls = %d, want 1", len(createCalls(f)))
	}
}

func TestOpenReadsTheEdgeAgainAfterTheAnswer(t *testing.T) {
	f := edgeAPI(t)
	var reads atomic.Int32
	f.on("GET /v1/arbitrage/funding", func(w http.ResponseWriter, _ *http.Request) {
		netAPR := "18.2"
		if reads.Add(1) > 1 {
			netAPR = "4.5"
		}
		reply(w, http.StatusOK, []Arbitrage{fundingOpp("BTC/USDT:USDT", "bybit", "okx", "20.5", netAPR, true, time.Second)})
	})
	r := f.run("y\n", with("-min-net-apr", "10")...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "Create this position", "read again after your answer: the net APR after fees is 4.5%, below -min-net-apr 10: nothing was created")
	if len(createCalls(f)) != 0 {
		t.Fatal("a position was created although the edge had gone")
	}
}

func TestOpenRefusesAMinimumThatDoesNotFitTheStrategy(t *testing.T) {
	f := edgeAPI(t)
	for _, args := range [][]string{
		with("-min-net-spread", "0.1"),
		with("-target-spread", "0.05", "-min-net-apr", "10"),
		with("-stop-loss-spread", "1", "-min-net-apr", "10"),
		with("-min-net-apr", "ten"),
		// An unset variable in a script is not "no minimum".
		with("-min-net-apr", ""),
		with("-target-spread", "0.05", "-min-net-spread", ""),
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-min-net-apr", "1"},
	} {
		r := f.run("y\n", args...)
		if r.code != 2 {
			t.Errorf("gembo %v: exit status = %d, want 2\nstderr:\n%s", args, r.code, r.stderr)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a usage error reached the API: %+v", f.calls)
	}
}

func TestOpenJSONCarriesTheOpportunityThatWasRead(t *testing.T) {
	type output struct {
		Preflight   map[string]any `json:"preflight"`
		Opportunity *Arbitrage     `json:"opportunity"`
		Position    map[string]any `json:"position"`
	}
	run := func(f *fakeAPI, code int, args ...string) output {
		t.Helper()
		r := f.run("", append([]string{"-json"}, args...)...)
		wantCode(t, r, code)
		var out output
		if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
			t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
		}
		return out
	}

	out := run(edgeAPI(t), 0, with("-yes")...)
	if out.Opportunity == nil || out.Opportunity.Funding == nil || out.Opportunity.Funding.Fees.NetAPRAfterFees.String() != "18.2" || out.Position["id"] != "pos-1" {
		t.Errorf("created: json = %+v", out)
	}

	f := edgeAPI(t)
	out = run(f, 1, with("-yes", "-min-net-apr", "50")...)
	if out.Opportunity == nil || out.Position != nil || out.Preflight["can_open"] != true {
		t.Errorf("below the minimum: json = %+v", out)
	}
	if len(createCalls(f)) != 0 {
		t.Error("a position was created")
	}

	out = run(edgeAPI(t), 0, "positions", "open", "-symbol", "DOGE/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "1", "-yes")
	if out.Opportunity != nil || out.Position["id"] != "pos-1" {
		t.Errorf("no opportunity: json = %+v", out)
	}
}
