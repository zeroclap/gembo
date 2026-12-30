package api

// Entering and cancelling a deal (issue #214), from the built CLI to the real
// handlers. See gembocli_contract_test.go for why.

import (
	"encoding/json"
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

// An armed deal (issue #216), from the built CLI to the real handlers: armed,
// listed and shown with what it waits for, and cancelled.
func TestGemboCLIArmsADeal(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	st := h.store.(*mockStore)
	st.arbitrages = []domain.Arbitrage{contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)}
	h.store = &offerStore{marketDataStore: &marketDataStore{mockStore: st}, failing: map[domain.ArbitrageType]bool{}}
	cli := gembo(t, h)
	args := append(append([]string{"deals", "arm", "-yes"}, openHalfBTC[3:]...),
		"-min-net-apr", "20", "-max-impact", "0.5", "-min-top-usd", "100", "-expires-in", "2h")

	r := cli(args...)
	r.want(t, 0, "waits for net APR after fees at least 20%", "below the minimum", "Armed deal ", "No order was sent.")

	deals := keptDeals(ps)
	if len(deals) != 1 || storedPositions(ps) != 0 {
		t.Fatalf("%d deals and %d positions", len(deals), storedPositions(ps))
	}
	d := deals[0]
	if d.State != domain.DealStateArmed || d.ExpiresAt == nil || time.Until(*d.ExpiresAt) < time.Hour {
		t.Errorf("deal %+v", d)
	}
	cli("deals", "list", "-state", "armed").want(t, 0, d.ID, "armed until ")
	cli("deals", "show", d.ID).want(t, 0, "armed: waits for its conditions until ", "required min net APR 20%",
		"min 100 USD at the quoted prices", "the deal has not entered", "armed")

	r = cli("-json", "deals", "show", d.ID)
	r.want(t, 0)
	var got domain.DealTrace
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.Deal.ExpiresAt == nil || len(got.Events) != 1 {
		t.Errorf("trace %v: %s", err, r.stdout)
	}

	// What the API refuses is said as the API said it.
	cli(append(args, "-expires-in", "48h")...).want(t, 1, "invalid_expires_at")

	cli("deals", "cancel", "-yes", d.ID).want(t, 0, "Cancelled deal "+d.ID)
	wantKinds(t, ps, domain.EventArmed, domain.EventCancelled)
}

// Entry and exit by rules (issue #362), from the built CLI to the real
// handlers: armed with rules, listed, shown, changed and cancelled; and exit
// rules given to an open position.
func TestGemboCLIKeepsRules(t *testing.T) {
	f := newWorkFixture(t)
	f.h.guardStore = &fakeGuardStore{}
	cli := gembo(t, f.h)
	args := append(append([]string{"deals", "arm", "-yes"}, openHalfBTC[3:]...),
		"-max-impact", "0.5", "-expires-in", "2h",
		"-enter", "funding_apr > 5 and spread > 0", "-chunk", "0.1",
		"-exit", "spread < 0", "-exit-all", "funding_apr < -50",
		"-stop-loss-spread", "5", "-max-hold", "2d", "-at-max-hold", "close")
	cli(args...).want(t, 0, "Armed deal ", "with work order ", "No order was sent.",
		"entry rule 1 does not hold", "funding_apr > 5: now 43.8, met", "spread > 0: now -", "entry expires in ")
	// Rules that could both hold are refused, as the API says it.
	cli(append(args, "-enter", "spread > -1")...).want(t, 1, "invalid_rules", "can both hold")

	r := cli("-json", "rules", "list")
	r.want(t, 0)
	orders := oneJSON[[]workOrderView](t, r)
	if len(orders) != 1 || orders[0].Entry == nil || orders[0].Exit == nil || len(orders[0].Exit.Rules) != 2 {
		t.Fatalf("orders %s", r.stdout)
	}
	id := orders[0].ID
	cli("rules", "list").want(t, 0, id, "waiting", "0 of 0.5")
	cli("rules", "show", id).want(t, 0, "work order "+id, "enter     funding_apr > 5 and spread > 0",
		"in chunks of 0.1", "funding_apr < -50  (all at once)", "stop-loss exit spread 5% closes all")
	cli("rules", "change", id, "-yes", "-exit", "spread < -1", "-max-hold", "3d").want(t, 0,
		"Changed the work order", "exit      spread < -1", "max hold  72h0m0s")
	cli("rules", "cancel", id, "-yes", "-side", "exit").want(t, 0, "Cancelled", "exit      no rules")
	cli("rules", "cancel", id, "-yes").want(t, 0, "Cancelled", "ended: cancelled")
	cli("rules", "list").want(t, 0, "no work orders")

	f = newWorkFixture(t)
	f.h.guardStore = &fakeGuardStore{}
	f.openWorkPosition(nil)
	cli = gembo(t, f.h)
	cli("rules", "add", workPositionID, "-yes", "-exit", "funding_apr < 0", "-chunk", "0.1",
		"-max-hold", "1d", "-at-max-hold", "keep").want(t, 0, "Added exit rules", "exit      funding_apr < 0",
		"then ends the exit rules and keeps the position")
	cli("rules", "add", workPositionID, "-yes", "-exit", "spread < 0", "-max-hold", "1d",
		"-at-max-hold", "keep").want(t, 1, codeWorkOrderExists)
}
