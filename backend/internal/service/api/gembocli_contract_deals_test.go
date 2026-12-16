package api

// Deals (issues #210 to #212), from the built CLI to the real handlers: an open
// and a close leave the events that deals show prints, with the CLI named as the
// operator's client, and list and report give the figures of what is stored. See
// gembocli_contract_test.go for why.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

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
	var got domain.DealTrace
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

// A closed deal with a stored P&L, through list, show and report.
func TestGemboCLIDealsListAndReportOfAClosedDeal(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	cli := gembo(t, h)
	cli(openHalfBTC...).want(t, 0, "Created position")
	p := ps.positions["pos-"+sizedBTC]

	// Still to be opened: listed, with no figure made up.
	cli("deals", "list").want(t, 0, p.DealID, "entering", "not_closed")

	opened, closed := time.Now().UTC().Add(-time.Hour), time.Now().UTC()
	p.Status, p.OpenedAt, p.ClosedAt, p.CloseReason = domain.PositionStatusClosed, &opened, &closed, domain.CloseReasonNormal
	d := ps.deals[p.DealID]
	d.State, d.EndReason, d.EndedAt = domain.DealStateClosed, "normal", &closed
	d.OfferAtCreate.Absent, d.OfferAtCreate.Arbitrage = "", &domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding, Symbol: p.Symbol,
		Funding: &domain.FundingArbitrage{Fees: domain.ArbitrageFees{NetAPRAfterFees: dec("20")}, EntryTopUSD: decimal.NewNullDecimal(dec("5000"))},
	}
	funding := dec("3")
	leg := func(price string) domain.LegSlippage {
		return domain.LegSlippage{ExpectedPrice: dec(price), FilledPrice: dec(price), BaseQty: dec("2"), SlippagePct: dec("0.01")}
	}
	ps.pnls[p.ID] = domain.PositionPnL{
		PositionID: p.ID, Status: domain.PositionStatusClosed, Currency: "USDT", Complete: true, Net: dec("1.8"),
		Long: domain.LegPnL{ExchangeID: p.LongExchangeID}, Short: domain.LegPnL{ExchangeID: p.ShortExchangeID},
		Expected: &domain.ExpectedPnL{Long: leg("100"), Short: leg("100.5"), Funding: &funding, Fees: dec("0.4")},
	}

	cli("deals", "list", "-state", "closed", "-strategy", "funding").want(t, 0, p.DealID, "APR 20%", "1.8 USDT", "3.6", "50%")
	cli("deals", "show", p.DealID).want(t, 0, "expected 3.6 · edge captured 50% · complete")

	r := cli("-json", "deals", "list")
	r.want(t, 0)
	var list []domain.DealSummary
	if err := json.Unmarshal([]byte(r.stdout), &list); err != nil || len(list) != 1 || !list[0].EdgeCaptured.Decimal.Equal(dec("0.5")) {
		t.Fatalf("list %v: %s", err, r.stdout)
	}

	today := time.Now().UTC().Format(time.DateOnly)
	cli("deals", "report", "-from", today, "-to", today, "-by", "venue").want(t, 0,
		p.LongExchangeID, p.ShortExchangeID, "50% (1)", "+1.00 bp")
	r = cli("-json", "deals", "report", "-by", "apr_band")
	r.want(t, 0)
	var report domain.DealReport
	if err := json.Unmarshal([]byte(r.stdout), &report); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if report.Total.Deals != 1 || len(report.Groups) != 1 || report.Groups[0].Key != "10-25" ||
		len(report.Total.Money) != 1 || !report.Total.Money[0].ExpectedNet.Equal(dec("3.6")) || len(report.LeftOut) != 0 {
		t.Errorf("report %+v", report)
	}

	// A day with no deal is a report of nothing, and no error.
	cli("deals", "report", "-to", "2020-01-01").want(t, 0, "no deals")
}
