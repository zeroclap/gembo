package gembocli

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func dealAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	at := time.Date(2020, 3, 1, 10, 0, 0, 0, time.UTC)
	ended := at.Add(time.Hour)
	f.onData("GET /v1/deals/deal-1", http.StatusOK, DealDetail{
		Deal: Deal{
			ID: "deal-1", OpportunityKey: "funding|BTC/USDT:USDT|okx|bybit", Origin: "operator", State: "closed",
			OfferAtCreate: Offer{Schema: 1, Version: "v1:aaaa", ReadAt: at, Arbitrage: &Arbitrage{
				Type: ArbitrageTypeFunding, Funding: &FundingArbitrage{Fees: ArbitrageFees{NetAPRAfterFees: decimalOf("12.5")}},
			}},
			OfferShown: &Offer{Schema: 1, Version: "v1:bbbb", Absent: "gone"},
			CreatedBy:  Actor{Kind: "operator", Client: "gembo/test"},
			CreatedAt:  at, EndedAt: &ended, EndReason: "normal", PositionID: "pos-1",
		},
		Events: []DealEvent{
			{At: at, Kind: "created", Actor: Actor{Kind: "operator", Client: "gembo/test"}, Payload: json.RawMessage(`{"position_id":"pos-1"}`)},
			{At: ended, Kind: "closed", Actor: Actor{Kind: "position_manager", Path: "operator"}, Payload: json.RawMessage(`{}`), Derived: true},
		},
	})
	return f
}

func TestDealsShowPrintsTheOfferAndTheEvents(t *testing.T) {
	f := dealAPI(t)
	r := f.run("", "deals", "show", "deal-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"Deal deal-1 (closed, operator)", "position    pos-1", "funding|BTC/USDT:USDT|okx|bybit",
		"version v1:aaaa, net APR after fees 12.5%, read 2020-03-01T10:00:00Z", "shown       none (gone)",
		"by operator (gembo/test)", "ended       2020-03-01T11:00:00Z (normal)",
		"created", `{"position_id":"pos-1"}`, "closed (derived)", "position_manager (operator)")
	got := f.asked()
	if len(got) != 1 || got[0].Method != http.MethodGet || got[0].Path != "/v1/deals/deal-1" {
		t.Fatalf("requests = %+v, want one read of the deal", got)
	}
}

func TestDealsShowWithJSONPrintsWhatTheAPIServed(t *testing.T) {
	f := dealAPI(t)
	r := f.run("", "-json", "deals", "show", "deal-1")
	wantCode(t, r, 0)
	var got DealDetail
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if got.Deal.ID != "deal-1" || len(got.Events) != 2 {
		t.Errorf("got %+v", got)
	}
}

func TestDealsNeedsASubcommandAndOneID(t *testing.T) {
	f := dealAPI(t)
	for _, args := range [][]string{{"deals"}, {"deals", "list"}, {"deals", "show"}, {"deals", "show", "a", "b"}} {
		wantCode(t, f.run("", args...), 2)
	}
	if got := f.asked(); len(got) != 0 {
		t.Errorf("requests = %+v, want none", got)
	}
}

// The API keeps the User-Agent on the events of a deal.
func TestEveryRequestNamesTheProgram(t *testing.T) {
	f := dealAPI(t)
	var agent string
	f.on("GET /v1/deals/deal-2", func(w http.ResponseWriter, r *http.Request) {
		agent = r.Header.Get("User-Agent")
		reply(w, http.StatusOK, DealDetail{Deal: Deal{ID: "deal-2"}})
	})
	wantCode(t, f.run("", "deals", "show", "deal-2"), 0)
	if len(agent) <= len("gembo/") || agent[:len("gembo/")] != "gembo/" {
		t.Errorf("User-Agent %q, want gembo/<version>", agent)
	}
}
