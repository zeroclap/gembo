package api

// Deals (issue #210), from the built CLI to the real handlers: an open and a
// close leave the events that deals show prints, with the CLI named as the
// operator's client. See gembocli_contract_test.go for why.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLIDealsShowsWhatAnOpenAndACloseLeft(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	cli := gembo(t, h)

	cli(openHalfBTC...).want(t, 0, "Created position")
	p := ps.positions["pos-"+sizedBTC]
	if p == nil || p.DealID == "" {
		t.Fatalf("stored position = %+v, want one with a deal", p)
	}
	cli("positions", "show", p.ID).want(t, 0, "deal        "+p.DealID)

	p.Status = domain.PositionStatusOpen
	cli("positions", "close", p.ID).want(t, 0, "Close requested")

	// The mock's position ids are not UUIDs, which the route takes: the deal is
	// asked for by its own here, and by a position id in the store's tests.
	cli("deals", "show", p.DealID).want(t, 0, "Deal "+p.DealID, "close_requested", "exit_snapshot", "operator (gembo/")

	r := cli("-json", "deals", "show", p.DealID)
	r.want(t, 0)
	var got domain.DealDetail
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if got.Deal.ID != p.DealID || got.Deal.OfferAtCreate.Schema != domain.OfferSchemaV1 || got.Deal.PositionID != p.ID {
		t.Errorf("deal = %+v", got.Deal)
	}
	var kinds []domain.DealEventKind
	for _, e := range got.Events {
		kinds = append(kinds, e.Kind)
		if e.Actor.Kind != domain.ActorOperator || e.Actor.TokenID == "" || !strings.HasPrefix(e.Actor.Client, "gembo/") {
			t.Errorf("%s by %+v, want the operator with a token id and the CLI's name", e.Kind, e.Actor)
		}
	}
	want := []domain.DealEventKind{domain.EventCreated, domain.EventCloseRequested, domain.EventExitSnapshot}
	if len(kinds) != len(want) || kinds[0] != want[0] || kinds[1] != want[1] || kinds[2] != want[2] {
		t.Errorf("events %v, want %v", kinds, want)
	}
}
