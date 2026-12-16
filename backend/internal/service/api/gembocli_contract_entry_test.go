package api

// Entering and cancelling a deal (issue #214), from the built CLI to the real
// handlers. See gembocli_contract_test.go for why.

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// recordRequests is h, noting the method and path of everything asked of it.
func recordRequests(h http.Handler) (http.Handler, func() []string) {
	var mu sync.Mutex
	var asked []string
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			asked = append(asked, r.Method+" "+r.URL.Path)
			mu.Unlock()
			h.ServeHTTP(w, r)
		}), func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), asked...)
		}
}

func TestGemboCLIEntersADeal(t *testing.T) {
	for _, command := range []string{"deals enter", "positions open"} {
		t.Run(command, func(t *testing.T) {
			h, ps := newGuardHandler(&fakeGuardStore{})
			served, asked := recordRequests(h)
			cli := gembo(t, served)
			args := append([]string{"deals", "enter"}, openHalfBTC[2:]...)
			if command == "positions open" {
				args = openHalfBTC
			}

			r := cli(args...)

			p := storedPosition(t, ps)
			r.want(t, 0, "Created position", "deal "+p.DealID)
			entered := 0
			for _, a := range asked() {
				if a == "POST /v1/deals" {
					entered++
				}
				if a == "POST /v1/positions" {
					t.Error("the open went to POST /v1/positions")
				}
			}
			if entered != 1 {
				t.Errorf("requests = %v, want one POST /v1/deals", asked())
			}
			if d := ps.deals[p.DealID]; d == nil || d.State != domain.DealStateEntering || d.Origin != domain.DealOriginOperator {
				t.Errorf("deal = %+v", ps.deals[p.DealID])
			}
		})
	}
}

// What the API refuses is said as it was for a position create.
func TestGemboCLIDealsEnterIsRefusedAsAnOpenIs(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	cli := gembo(t, h)
	r := cli(append(append([]string{"-json", "deals", "enter"}, openHalfBTC[2:]...), "-max-impact", "0.001")...)
	r.want(t, 1)
	if storedPositions(ps) != 0 {
		t.Errorf("%d positions stored", storedPositions(ps))
	}
}

func TestGemboCLICancelsAWaitingDeal(t *testing.T) {
	ps := newMockPositionStore()
	h := newTestHandler(ps, &mockStore{})
	waitingDeal(ps, domain.DealStateArmed)
	ps.deals[waitingID].CreatedAt = time.Now().UTC()
	cli := gembo(t, h)

	cli("deals", "list", "-state", "armed").want(t, 0, waitingID, "armed")

	r := cli("-json", "deals", "cancel", "-yes", waitingID)
	r.want(t, 0)
	got := hasKeys(t, "cancel", oneJSON[any](t, r), "id", "state", "end_reason", "ended_at", "opportunity_key")
	if got["state"] != "cancelled" {
		t.Errorf("state = %v", got["state"])
	}
	wantKinds(t, ps, domain.EventCancelled)

	cli("deals", "show", waitingID).want(t, 0, "Deal "+waitingID+" (cancelled, operator)", "position    none",
		"the deal was cancelled before it entered", "cancelled", "operator (gembo/")
	cli("deals", "cancel", "-yes", waitingID).want(t, 1, "invalid_status", "this one is cancelled")
}

func TestGemboCLIDoesNotCancelADealWithAPosition(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	cli := gembo(t, h)
	cli(openHalfBTC...).want(t, 0, "Created position")
	p := storedPosition(t, ps)

	cli("deals", "cancel", "-yes", p.DealID).want(t, 1, "deal_has_position", p.ID)

	wantKinds(t, ps, domain.EventCreated)
}

// An open the API refuses is a deal that the operator can read afterwards
// (issue #215). The age of the quotes is a bound only the API checks.
func TestGemboCLIShowsARefusedDeal(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	st := h.store.(*mockStore)
	st.arbitrages = []domain.Arbitrage{contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", 2*time.Second)}
	h.store = &offerStore{marketDataStore: &marketDataStore{mockStore: st}, failing: map[domain.ArbitrageType]bool{}}
	cli := gembo(t, h)
	open := append(append([]string{"deals", "enter"}, openHalfBTC[2:]...), "-max-offer-age", "1s")

	cli(open...).want(t, 1, "nothing was created", "offer_stale", "no position was created")
	cli(open...).want(t, 1, "offer_stale")

	kept := keptDeals(ps)
	if len(kept) != 1 || storedPositions(ps) != 0 {
		t.Fatalf("%d deals and %d positions", len(kept), storedPositions(ps))
	}
	id := kept[0].ID
	cli("deals", "list", "-state", "failed").want(t, 0, id, "failed (refused)", "refused")
	cli("deals", "show", id).want(t, 0, "Deal "+id+" (failed, operator)", "position    none", "(refused)",
		"not sent: open (offer: the older quote of the opportunity is", "the open was refused, so it never had a position")
	cli("deals", "report", "-by", "close_reason").want(t, 0, "refused 1", id+"  refused: the older quote")
}
