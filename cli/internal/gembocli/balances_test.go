package gembocli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func decimalOf(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// balancesAPI serves three readings: two fresh ones (one of them zero) and a
// stale one, as of apiNow.
func balancesAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	all := []Balance{
		{CredentialID: "cred-1", ExchangeID: "bybit", Currency: "BTC", UpdatedAt: apiNow.Add(-5 * time.Second)},
		{CredentialID: "cred-1", ExchangeID: "bybit", Currency: "USDT", Free: decimalOf("120.5"), Used: decimalOf("30"), Total: decimalOf("150.5"), UpdatedAt: apiNow.Add(-5 * time.Second)},
		{CredentialID: "cred-2", ExchangeID: "okx", Currency: "USDT", Free: decimalOf("200"), Total: decimalOf("200"), UpdatedAt: apiNow.Add(-3 * time.Minute)},
	}
	f.onData("GET /v1/balances", http.StatusOK, all)
	f.onData("GET /v1/exchanges/bybit/balances", http.StatusOK, all[:2])
	return f
}

func TestBalancesShowsEachReadingWithItsAge(t *testing.T) {
	f := balancesAPI(t)
	r := f.run("", "balances", "-stale-after", "10m")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "not a live read of the venue",
		"EXCHANGE", "CREDENTIAL", "CURRENCY", "FREE", "USED", "TOTAL", "READ",
		"bybit", "cred-1", "USDT", "120.5", "30", "150.5", "5s ago",
		"okx", "cred-2", "200", "3m ago",
		"1 balance(s) of zero hidden (-all lists them)")
	mustNotContain(t, "stdout", r.stdout, "STALE")
	// The zero BTC row is the hidden one.
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.Contains(line, "BTC") && strings.HasPrefix(line, "bybit") {
			t.Errorf("a balance of zero was listed without -all: %q", line)
		}
	}
	if got := f.askedFor("GET", "/v1/balances"); len(got) != 1 {
		t.Fatalf("requests = %+v, want one read of /v1/balances", f.asked())
	}
}

func TestBalancesAllListsTheZeroOnes(t *testing.T) {
	f := balancesAPI(t)
	r := f.run("", "balances", "-all", "-stale-after", "10m")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "BTC")
	mustNotContain(t, "stdout", r.stdout, "of zero hidden")
}

func TestBalancesOfOneExchange(t *testing.T) {
	f := balancesAPI(t)
	r := f.run("", "balances", "-exchange", " Bybit ")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "bybit", "150.5")
	mustNotContain(t, "stdout", r.stdout, "okx")
	if got := f.askedFor("GET", "/v1/exchanges/bybit/balances"); len(got) != 1 {
		t.Fatalf("requests = %+v, want one read of the bybit route", f.asked())
	}
}

func TestBalancesOfAnExchangeNameCannotLeaveItsSegment(t *testing.T) {
	f := balancesAPI(t)
	f.on("GET /v1/exchanges/{exchange}/balances", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "exchange "+r.PathValue("exchange")+" not found")
	})
	r := f.run("", "balances", "-exchange", "../account")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not_found")
	got := f.asked()
	if len(got) != 1 || !strings.Contains(got[0].Path, "..%2Faccount") {
		t.Fatalf("requests = %+v, want the name escaped inside one segment", got)
	}
}

func TestBalancesMarksAStaleReadingAndExitsOne(t *testing.T) {
	f := balancesAPI(t)
	r := f.run("", "balances")
	wantCode(t, r, 1)
	// Everything is still printed: the stale row is marked, the fresh one is not.
	mustContain(t, "stdout", r.stdout, "3m ago STALE", "5s ago")
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.Contains(line, "5s ago") && strings.Contains(line, "STALE") {
			t.Errorf("a fresh reading is marked stale: %q", line)
		}
	}
	mustContain(t, "stderr", r.stderr, "1 of 3 balance reading(s) are older than 2m0s", "account-data-collector")
}

func TestBalancesStaleAfterMovesTheLimit(t *testing.T) {
	f := balancesAPI(t)
	wantCode(t, f.run("", "balances", "-stale-after", "4m"), 0)
	r := f.run("", "balances", "-stale-after", "1s")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "3 of 3")
}

// A stale reading of nothing is still the collector not running.
func TestBalancesCountsAStaleZeroRowToo(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/balances", http.StatusOK, []Balance{
		{CredentialID: "cred-1", ExchangeID: "bybit", Currency: "USDT", Total: decimalOf("5"), UpdatedAt: apiNow.Add(-time.Second)},
		{CredentialID: "cred-1", ExchangeID: "bybit", Currency: "BTC", UpdatedAt: apiNow.Add(-time.Hour)},
	})
	r := f.run("", "balances")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "1 of 2")
}

func TestBalancesWithNoTimeIsNotTakenAsCurrent(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/balances", http.StatusOK, []Balance{{CredentialID: "cred-1", ExchangeID: "bybit", Currency: "USDT", Total: decimalOf("5")}})
	r := f.run("", "balances")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "age unknown STALE")

	// The same when the API's own reply states no time to measure against.
	f = newFakeAPI(t)
	f.on("GET /v1/balances", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []Balance{{CredentialID: "cred-1", ExchangeID: "bybit", Currency: "USDT", Total: decimalOf("5"), UpdatedAt: apiNow}}, "error": nil})
	})
	r = f.run("", "balances")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "age unknown STALE")
}

func TestBalancesOfNoneSaysWhyThatMayBe(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/balances", http.StatusOK, []Balance{})
	r := f.run("", "balances")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "none stored", "credentials list", "only when it starts")
}

func TestBalancesJSONPrintsEveryRowTheAPIServes(t *testing.T) {
	f := balancesAPI(t)
	r := f.run("", "-json", "balances")
	wantCode(t, r, 1) // the okx reading is stale
	var got []Balance
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not the balances: %v\n%s", err, r.stdout)
	}
	if len(got) != 3 {
		t.Fatalf("rows = %d, want all 3, the zero one too", len(got))
	}
	mustContain(t, "stderr", r.stderr, "1 of 3 balance reading(s) are older")
	mustNotContain(t, "stdout", r.stdout, "STALE", "hidden")

	r = f.run("", "-json", "balances", "-stale-after", "10m")
	wantCode(t, r, 0)
}

func TestBalancesRefusesAWrongCommandLineBeforeAnythingIsSent(t *testing.T) {
	for name, args := range map[string][]string{
		"an empty exchange":   {"-exchange", ""},
		"a blank exchange":    {"-exchange", "  "},
		"a zero limit":        {"-stale-after", "0"},
		"a negative limit":    {"-stale-after", "-1m"},
		"an argument":         {"bybit"},
		"an unknown flag":     {"-credential", "cred-1"},
		"stale-after no unit": {"-stale-after", "5"},
	} {
		t.Run(name, func(t *testing.T) {
			f := balancesAPI(t)
			wantCode(t, f.run("", append([]string{"balances"}, args...)...), 2)
			if len(f.calls) != 0 {
				t.Fatalf("requests = %+v, want none", f.calls)
			}
		})
	}
}

func TestBalancesNeedsASession(t *testing.T) {
	f := balancesAPI(t)
	r := f.runSignedOut("", "balances")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in")
	if len(f.calls) != 0 {
		t.Fatalf("requests = %+v, want none", f.calls)
	}
}
