package gembocli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// fundingAPI has position pos-1 and three funding payments of it, listed out of
// order: the earliest, on the short leg, is last.
func fundingAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/positions/pos-1", http.StatusOK, Position{
		ID: "pos-1", Symbol: "BTC/USDT:USDT", Status: PositionStatusOpen, LongExchangeID: "bybit", ShortExchangeID: "okx",
	})
	at := time.Date(2020, 3, 1, 10, 0, 0, 0, time.UTC)
	f.onData("GET /v1/positions/pos-1/funding", http.StatusOK, []FundingPayment{
		{ExchangeID: "bybit", Leg: "long", Symbol: "BTC/USDT:USDT", Rate: decimalOf("0.0001"), Payment: decimalOf("-0.0612"), FundedAt: at},
		{ExchangeID: "okx", Leg: "short", Symbol: "BTC/USDT:USDT", Rate: decimalOf("0.0003"), Payment: decimalOf("0.1834"), FundedAt: at},
		{ExchangeID: "okx", Leg: "short", Symbol: "BTC/USDT:USDT", Rate: decimalOf("0.0002"), Payment: decimalOf("0.1223"), FundedAt: at.Add(-8 * time.Hour)},
	})
	return f
}

func TestPositionsFundingListsEachPaymentWithTheSums(t *testing.T) {
	f := fundingAPI(t)
	r := f.run("", "positions", "funding", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Funding payments of position pos-1: BTC/USDT:USDT, open, long bybit, short okx",
		"FUNDED AT", "LEG", "EXCHANGE", "RATE", "PAYMENT",
		"2020-03-01T02:00:00Z", "short", "okx", "0.02%", "+0.1223",
		"2020-03-01T10:00:00Z", "long", "bybit", "0.01%", "-0.0612",
		"0.03%", "+0.1834",
		"long leg  -0.0612 (1 payment(s))",
		"short leg  +0.3057 (2 payment(s))",
		"total     +0.2445 (positive is received; in the settle currency)")
	// Oldest first, whatever order the API listed them in.
	if early, late := strings.Index(r.stdout, "2020-03-01T02:00:00Z"), strings.Index(r.stdout, "2020-03-01T10:00:00Z"); early < 0 || late < 0 || early > late {
		t.Errorf("payments are not oldest first:\n%s", r.stdout)
	}
	// Reads only: the position, to be sure it is one, and its payments.
	got := f.asked()
	if len(got) != 2 || got[0].Method != http.MethodGet || got[0].Path != "/v1/positions/pos-1" ||
		got[1].Method != http.MethodGet || got[1].Path != "/v1/positions/pos-1/funding" {
		t.Fatalf("requests = %+v, want a read of the position and of its funding", got)
	}
}

func TestPositionsFundingWithNoPaymentsYetSaysSo(t *testing.T) {
	f := fundingAPI(t)
	f.onData("GET /v1/positions/pos-1/funding", http.StatusOK, []FundingPayment{})
	r := f.run("", "positions", "funding", "pos-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Funding payments of position pos-1", "none recorded yet", "position-manager collects each payment some time after")
	mustNotContain(t, "stdout", r.stdout, "total")
}

// The funding route answers an empty list for any ID, which would read as
// "nothing paid yet" for a position that is not there.
func TestPositionsFundingOfAWrongIDIsAnErrorAndAsksNoFunding(t *testing.T) {
	f := fundingAPI(t)
	f.on("GET /v1/positions/{id}", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "position not found")
	})
	f.onData("GET /v1/positions/nope/funding", http.StatusOK, []FundingPayment{})
	r := f.run("", "positions", "funding", "nope")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not_found", "position not found")
	if got := f.askedFor("GET", "/v1/positions/nope/funding"); len(got) != 0 {
		t.Fatalf("the funding route was read for a position that is not there: %+v", got)
	}
}

func TestPositionsFundingJSONIsTheListOfPayments(t *testing.T) {
	f := fundingAPI(t)
	r := f.run("", "-json", "positions", "funding", "pos-1")
	wantCode(t, r, 0)
	var got []FundingPayment
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || len(got) != 3 {
		t.Fatalf("stdout is not the three payments: %v\n%s", err, r.stdout)
	}
	mustNotContain(t, "stdout", r.stdout, "Funding payments of")
}

func TestPositionsFundingShowsWhyTheFundingReadFailed(t *testing.T) {
	f := fundingAPI(t)
	f.on("GET /v1/positions/pos-1/funding", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal", "database is down")
	})
	r := f.run("", "positions", "funding", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "list funding payments", "database is down")
}

func TestPositionsFundingKeepsAnIDInOneSegment(t *testing.T) {
	f := fundingAPI(t)
	f.on("GET /v1/positions/{id}", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "position not found")
	})
	wantCode(t, f.run("", "positions", "funding", "a/b"), 1)
	got := f.asked()
	if len(got) != 1 || got[0].Path != "/v1/positions/a%2Fb" {
		t.Fatalf("requests = %+v, want the ID escaped inside one segment", got)
	}
}

func TestPositionsFundingNeedsOneID(t *testing.T) {
	for name, args := range map[string][]string{
		"none": {}, "two": {"pos-1", "pos-2"}, "a blank one": {"  "},
	} {
		t.Run(name, func(t *testing.T) {
			f := fundingAPI(t)
			wantCode(t, f.run("", append([]string{"positions", "funding"}, args...)...), 2)
			if len(f.calls) != 0 {
				t.Fatalf("requests = %+v, want none", f.calls)
			}
		})
	}
}

func TestPositionsFundingNeedsASession(t *testing.T) {
	f := fundingAPI(t)
	r := f.runSignedOut("", "positions", "funding", "pos-1")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in")
	if len(f.calls) != 0 {
		t.Fatalf("requests = %+v, want none", f.calls)
	}
}

func TestPositionsFundingPrintsNoControlCharactersFromTheAPI(t *testing.T) {
	f := fundingAPI(t)
	f.onData("GET /v1/positions/pos-1/funding", http.StatusOK, []FundingPayment{
		{ExchangeID: "ok\x1b[31mx", Leg: "sh\nort", Rate: decimalOf("0.0001"), Payment: decimalOf("1"), FundedAt: apiNow},
	})
	r := f.run("", "positions", "funding", "pos-1")
	wantCode(t, r, 0)
	mustNotContain(t, "stdout", r.stdout, "\x1b")
	mustContain(t, "stdout", r.stdout, "ok?[31mx", "sh?ort")
}
