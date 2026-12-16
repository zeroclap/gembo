package api

// The built gembo against the real P&L summary route, for what it adds up besides
// the sums (issue #208): the P&L by close reason, how the opening fills compare
// with the offer, and how long positions were held.

import (
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLIPnLSummaryByCloseReasonAndVenue(t *testing.T) {
	h, ps, pnls := pnlHandler(t)
	openedFromAnOffer(ps, pnls)
	cli := gembo(t, h)
	cli("pnl", "recompute").want(t, 0, "Computed the P&L of 1 position(s)")

	// The default output is the one it was: no figure of a -by is in it.
	plain := cli("pnl", "summary")
	plain.want(t, 0, "By day:", "By venue:", "By strategy:")
	for _, not := range []string{"By close reason", "Hold time", "Entry slippage"} {
		if strings.Contains(plain.stdout, not) {
			t.Errorf("the default output holds %q:\n%s", not, plain.stdout)
		}
	}

	cli("pnl", "summary", "-by", "close-reason").want(t, 0,
		"By close reason:", "target_reached", "4.6",
		"Hold time of closed positions", "3h 0m")
	cli("pnl", "summary", "-by", "venue").want(t, 0,
		"By venue:", "Entry slippage by venue", "bybit", "101.01", "okx", "97.09",
		"Entry spread", "spread", "3.9600", "1.9802")

	// The days place an entry by its opening: nothing opened on 11 March.
	cli("pnl", "summary", "-by", "venue", "-from", "2026-03-11").want(t, 0,
		"Entry: no position opened in these days could be compared with its offer")
	cli("pnl", "summary", "-by", "close-reason", "-from", "2026-03-11").want(t, 0,
		"Hold time: no closed position to measure in these days")

	cli("pnl", "summary", "-by", "day").want(t, 2)
}

// -json is what the route serves, whole, and it reads into the domain's own type.
func TestGemboCLIPnLSummaryJSONHoldsTheFigures(t *testing.T) {
	h, ps, pnls := pnlHandler(t)
	openedFromAnOffer(ps, pnls)
	cli := gembo(t, h)
	cli("pnl", "recompute").want(t, 0)

	r := cli("-json", "pnl", "summary", "-by", "venue")
	r.want(t, 0)
	got := oneJSON[domain.PnLSummary](t, r)

	if len(got.ByCloseReason) != 1 || got.ByCloseReason[0].Key != "target_reached" || got.ByCloseReason[0].Net.String() != "4.6" {
		t.Errorf("by close reason = %+v", got.ByCloseReason)
	}
	if len(got.EntrySlippage) != 2 || got.EntrySlippage[0].Venue != "bybit" || got.EntrySlippage[0].SlippageBp.Round(2).String() != "101.01" {
		t.Errorf("entry slippage = %+v", got.EntrySlippage)
	}
	if len(got.EntrySpread) != 1 || got.EntrySpread[0].Strategy != domain.ArbitrageTypeSpread || got.EntrySpread[0].ExpectedPct.String() != "3.96" {
		t.Errorf("entry spread = %+v", got.EntrySpread)
	}
	if got.HoldTime == nil || got.HoldTime.MeanSecs != 3*3600 || len(got.HoldByCloseReason) != 1 {
		t.Errorf("hold time = %+v, by close reason %+v", got.HoldTime, got.HoldByCloseReason)
	}

	// A report stored before base quantities were kept is named, not counted, and
	// that is not a failure of the command.
	old := pnls.reports["pos-1"]
	old.Expected.Short.BaseQty = decimal.Zero
	pnls.reports["pos-1"] = old
	cli("pnl", "summary", "-by", "venue").want(t, 0,
		"Left out of the entry figures", "pos-1", "gembo pnl recompute stores it again")
	left := oneJSON[domain.PnLSummary](t, cli("-json", "pnl", "summary"))
	if len(left.EntrySlippage) != 0 || len(left.EntryLeftOut) != 1 || left.EntryLeftOut[0].PositionID != "pos-1" {
		t.Errorf("slippage %+v, left out %+v", left.EntrySlippage, left.EntryLeftOut)
	}
}
