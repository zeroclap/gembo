package gembocli

// The REF of an opportunity, and the open that sends back what it showed (issue
// #209).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The REF of openArgs' pair, for each strategy, computed outside this code.
const (
	btcFundingRef = "EHS69J" // funding|BTC/USDT:USDT|bybit|okx
	btcSpreadRef  = "TD3HGQ" // spread|BTC/USDT:USDT|bybit|okx
)

func refOpen(ref string, more ...string) []string {
	return append([]string{"positions", "open", ref, "-size", "0.002"}, more...)
}

func TestRefIsPinnedAndReadAsTyped(t *testing.T) {
	// It names rows in scripts and in what an operator copies, so it does not
	// change between builds.
	for key, want := range map[string]string{
		"funding|BTC/USDT:USDT|bybit|okx": btcFundingRef,
		"spread|BTC/USDT:USDT|bybit|okx":  btcSpreadRef,
		"":                                "",
	} {
		if got := refOf(key); got != want {
			t.Errorf("refOf(%q) = %q, want %q", key, got, want)
		}
	}
	for typed, want := range map[string]string{
		"EHS69J": "EHS69J", "ehs69j": "EHS69J", " Ehs69j ": "EHS69J",
		"Oil100": "011100", // O is 0, I and L are 1
	} {
		if got, ok := parseRef(typed); !ok || got != want {
			t.Errorf("parseRef(%q) = %q, %v; want %q", typed, got, ok, want)
		}
	}
	for _, typed := range []string{"", "EHS69", "EHS69JJ", "EHS69U", "EHS-9J", "BTC/USDT"} {
		if got, ok := parseRef(typed); ok {
			t.Errorf("parseRef(%q) = %q, want it refused", typed, got)
		}
	}
}

func TestOpportunitiesShowTheRefOfEachRow(t *testing.T) {
	f := opportunitiesAPI(t)
	for _, tc := range []struct{ kind, ref string }{{"funding", btcFundingRef}, {"spread", btcSpreadRef}} {
		r := f.run("", "opportunities", tc.kind, "-symbol", "BTC/USDT:USDT")
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, "REF "+tc.ref+"\n")
		r = f.run("", "opportunities", tc.kind, "-symbol", "BTC/USDT:USDT", "-short")
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, "REF", tc.ref)
		if cells := strings.Fields(lineWith(t, r.stdout, "BTC/USDT:USDT")); cells[0] != tc.ref {
			t.Errorf("%s: cells = %q, want the REF %s first", tc.kind, cells, tc.ref)
		}
		// -json has the identity the REF comes from.
		r = f.run("", "-json", "opportunities", tc.kind, "-symbol", "BTC/USDT:USDT")
		wantCode(t, r, 0)
		mustContain(t, "stdout", r.stdout, `"key": "`+tc.kind+`|BTC/USDT:USDT|bybit|okx"`, `"version": "v1:`)
	}
}

func TestOpenByRefOpensTheTradeItNames(t *testing.T) {
	for name, args := range map[string][]string{
		"before the flags": refOpen(btcFundingRef),
		"after the flags":  {"positions", "open", "-size", "0.002", btcFundingRef},
		"among the flags":  {"positions", "open", "-size", "0.002", strings.ToLower(btcFundingRef), "-leverage", "2"},
	} {
		f := edgeAPI(t)
		r := f.run("y\n", args...)
		wantCode(t, r, 0)
		if len(createCalls(f)) != 1 {
			t.Fatalf("%s: create calls = %d, want 1\n%s", name, len(createCalls(f)), r.stderr)
		}
		body := decodeBody(t, createCalls(f)[0])
		if body["symbol"] != "BTC/USDT:USDT" || body["long_exchange_id"] != "bybit" || body["short_exchange_id"] != "okx" ||
			body["long_credential_id"] != "cred-bybit" || body["short_credential_id"] != "cred-okx" {
			t.Errorf("%s: create request = %v", name, body)
		}
		if name == "among the flags" && body["leverage"] != float64(2) {
			t.Errorf("%s: the flag after the REF was lost: %v", name, body)
		}
	}

	f := edgeAPI(t)
	r := f.run("y\n", refOpen(btcSpreadRef, "-target-spread", "0.05")...)
	wantCode(t, r, 0)
	body := decodeBody(t, createCalls(f)[0])
	if body["symbol"] != "BTC/USDT:USDT" || body["long_exchange_id"] != "bybit" || body["target_spread_pct"] != "0.05" {
		t.Errorf("spread: create request = %v", body)
	}
}

func TestOpenSendsTheOfferItShowedAndTheBounds(t *testing.T) {
	type sent struct {
		Offer *struct {
			Key     string    `json:"key"`
			Version string    `json:"version"`
			Shown   Arbitrage `json:"shown"`
		} `json:"offer"`
		MinNetAPR     string `json:"min_net_apr"`
		MinNetSpread  string `json:"min_net_spread"`
		MaxOfferAgeMs int64  `json:"max_offer_age_ms"`
	}
	create := func(f *fakeAPI, args ...string) sent {
		t.Helper()
		r := f.run("y\n", args...)
		wantCode(t, r, 0)
		var out sent
		if err := json.Unmarshal([]byte(createCalls(f)[0].Body), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	got := create(edgeAPI(t), with("-min-net-apr", "10", "-max-offer-age", "1500ms")...)
	if got.Offer == nil || got.Offer.Key != "funding|BTC/USDT:USDT|bybit|okx" || got.Offer.Version != "v1:18.2" ||
		got.Offer.Shown.Funding == nil || got.Offer.Shown.Funding.APR.String() != "20.5" {
		t.Errorf("offer = %+v, want the BTC row that was shown", got.Offer)
	}
	if got.MinNetAPR != "10" || got.MinNetSpread != "" || got.MaxOfferAgeMs != 1500 {
		t.Errorf("bounds = %q, %q, %d; want 10, none, 1500", got.MinNetAPR, got.MinNetSpread, got.MaxOfferAgeMs)
	}

	got = create(edgeAPI(t), with("-target-spread", "0.05", "-min-net-spread", "0.09")...)
	if got.Offer == nil || got.Offer.Key != "spread|BTC/USDT:USDT|bybit|okx" || got.MinNetSpread != "0.09" || got.MinNetAPR != "" || got.MaxOfferAgeMs != 0 {
		t.Errorf("spread: offer %+v, bounds %q %q %d", got.Offer, got.MinNetAPR, got.MinNetSpread, got.MaxOfferAgeMs)
	}

	// With no opportunity nothing was shown, so none is sent.
	got = create(edgeAPI(t), "positions", "open", "-symbol", "DOGE/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "1")
	if got.Offer != nil {
		t.Errorf("offer = %+v, want none", got.Offer)
	}

	// What was shown is what was read before the question, not after it.
	f := edgeAPI(t)
	reads := 0
	f.on("GET /v1/arbitrage/funding", func(w http.ResponseWriter, _ *http.Request) {
		reads++
		netAPR := "18.2"
		if reads > 1 {
			netAPR = "17"
		}
		reply(w, http.StatusOK, []Arbitrage{fundingOpp("BTC/USDT:USDT", "bybit", "okx", "20.5", netAPR, true, time.Second)})
	})
	if got = create(f, with("-min-net-apr", "10")...); got.Offer.Version != "v1:18.2" {
		t.Errorf("version sent = %s, want the one shown before the question", got.Offer.Version)
	}
}

// The API's refusal of the offer is said, with that nothing was created.
func TestOpenSaysNothingWasCreatedWhenTheAPIRefusesTheOffer(t *testing.T) {
	for _, code := range []string{CodeOfferGone, CodeOfferUnavailable, CodeOfferStale, CodeEdgeBelowMinimum} {
		f := edgeAPI(t)
		f.on("POST /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusConflict, code, "the API read something else; nothing was stored")
		})
		r := f.run("", with("-min-net-apr", "10", "-yes")...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "nothing was created", code, "the API read something else")

		r = f.run("", append([]string{"-json"}, with("-min-net-apr", "10", "-yes")...)...)
		wantCode(t, r, 1)
		var out struct {
			Error struct {
				Code   string `json:"code"`
				Status int    `json:"status"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.Error.Code != code || out.Error.Status != http.StatusConflict {
			t.Errorf("stdout = %s (%v), want the error %s", r.stdout, err, code)
		}
	}
}

func TestOpenByRefRefusesWhatItCannotName(t *testing.T) {
	// The two keys have the same REF.
	const collision = "SVST7V"
	collides := []Arbitrage{
		fundingOpp("C24046/USDT:USDT", "bybit", "okx", "20", "18", true, time.Second),
		fundingOpp("C39980/USDT:USDT", "bybit", "okx", "20", "18", true, time.Second),
	}
	for _, row := range collides {
		if got := refOf(row.Key); got != collision {
			t.Fatalf("refOf(%q) = %s, want %s", row.Key, got, collision)
		}
	}
	for name, tc := range map[string]struct {
		args []string
		rows []Arbitrage // of the funding list, when not the usual one
		want string
	}{
		"ambiguous":   {args: refOpen(collision), rows: collides, want: "ambiguous REF SVST7V"},
		"not listed":  {args: refOpen("ZZZZZZ"), want: "no funding opportunity has REF ZZZZZZ now"},
		"of a spread": {args: refOpen(btcSpreadRef), want: "REF TD3HGQ is a spread opportunity: add -target-spread or -stop-loss-spread"},
		"of funding":  {args: refOpen(btcFundingRef, "-stop-loss-spread", "1"), want: "REF EHS69J is a funding opportunity: leave out -target-spread"},
	} {
		f := edgeAPI(t)
		if tc.rows != nil {
			f.onData("GET /v1/arbitrage/funding", http.StatusOK, tc.rows)
		}
		r := f.run("y\n", tc.args...)
		wantCode(t, r, 1)
		mustContain(t, name+" stderr", r.stderr, tc.want)
		if len(createCalls(f)) != 0 {
			t.Errorf("%s: a position was created", name)
		}
	}

	f := edgeAPI(t)
	for _, args := range [][]string{
		refOpen(btcFundingRef, "-symbol", "BTC/USDT:USDT"),
		refOpen(btcFundingRef, "-long", "bybit"),
		refOpen("BTC"),
		refOpen(btcFundingRef, btcSpreadRef),
		{"positions", "open", btcFundingRef}, // no -size
		with("-max-offer-age", "0"),
		with("-max-offer-age", "-1s"),
		with("-max-offer-age", "500us"),
		with("-max-offer-age", ""),
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-offer-age", "1s"},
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
