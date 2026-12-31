package api

// The gembo commands about transfers and the rebalance (issue #382), run as the
// built CLI against the real handlers.

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLITransfersAndRebalance(t *testing.T) {
	w := newTransfersWorld(t)
	srv := gemboServer(t, w.h)
	cli := func(args ...string) cliRun {
		t.Helper()
		return runGembo(t, srv.URL, "", args...)
	}
	move := []string{"-from", w.binance, "-to", w.bybit, "-coin", "USDT", "-amount", "500"}

	cli(append([]string{"transfers", "plan"}, move...)...).want(t, 0, "Tron", "Fee: 1. Arrives: 499.", "Nothing was sent", "Holdings")
	cli("transfers", "plan", "-from", w.binance, "-to", w.bybit, "-coin", "USDT", "-amount", "5000").want(t, 1, "It cannot be planned:")
	cli("transfers", "plan", "-from", w.them, "-to", w.bybit, "-coin", "USDT", "-amount", "5").want(t, 1, "not_found")

	cli("rebalance").want(t, 0, "no targets are set")
	cli("rebalance", "set", "-coin", "usdt", "-target", "binance=50", "-target", "bybit=50").want(t, 0, "Targets of USDT", "binance 50%, bybit 50%")
	cli("rebalance").want(t, 0, "total 1000", "drifted", "Suggested moves", "500 USDT from")
	cli("rebalance", "set", "-coin", "USDT", "-target", "binance=70").want(t, 1, "invalid_request")

	// A move is declared, two records could be it, and the operator says which.
	first, second := w.withdrawal("w1", "499"), w.withdrawal("w2", "499")
	cli(append(append([]string{"transfers", "track"}, move...), "-purpose", "margin")...).want(t, 0, "Following it", "for: margin", "could be it", "Say which")
	list := oneJSON[[]transferView](t, cli("-json", "transfers", "list"))
	if len(list) != 1 || list[0].Status != domain.TransferWaiting {
		t.Fatalf("transfers = %+v", list)
	}
	id := list[0].ID
	cli("transfers", "match", id, second.ID).want(t, 0, "Matched", "Status sent")
	cli("transfers", "show", id).want(t, 0, second.ID, "not yet seen to arrive")
	w.movement(domain.Movement{AccountID: w.bybit, ExchangeID: "bybit", VenueID: "d1", Kind: domain.MovementDeposit,
		Amount: decimal.NewFromInt(499), TxID: second.TxID})
	cli("transfers", "show", id).want(t, 0, "Status credited", "actual 1", "actual 499")
	cli("wallets", "history").want(t, 0, "transfer "+id, "for: margin", "planned")
	cli("transfers", "cancel", id).want(t, 1, "transfer_ended")

	cli(append([]string{"transfers", "track"}, "-from", w.binance, "-to", w.bybit, "-coin", "USDT", "-amount", "20")...).want(t, 0, "Following it")
	cli("transfers", "list").want(t, 0, "credited", "margin")
	all := oneJSON[[]transferView](t, cli("-json", "transfers", "list", "-all"))
	var other string
	for _, tr := range all {
		if tr.ID != id {
			other = tr.ID
		}
	}
	stray := w.movement(domain.Movement{AccountID: w.bybit, ExchangeID: "bybit", VenueID: "x1", Kind: domain.MovementWithdrawal, Amount: decimal.NewFromInt(3)})
	cli("transfers", "match", other, stray.ID).want(t, 1, "not_a_step")
	cli("transfers", "match", other, second.ID).want(t, 1, "movement_taken")
	// The amount of a record the operator names is theirs to judge.
	cli("transfers", "match", other, first.ID).want(t, 0, "Matched", first.ID)
	cli("transfers", "confirm", other).want(t, 0, "Confirmed", "on your word")
	cli(append([]string{"transfers", "track"}, "-from", w.binance, "-to", w.bybit, "-coin", "USDT", "-amount", "30")...).want(t, 0)
	for _, tr := range oneJSON[[]transferView](t, cli("-json", "transfers", "list")) {
		if tr.Status == domain.TransferWaiting {
			cli("transfers", "cancel", tr.ID).want(t, 0, "No longer followed", "Status cancelled")
		}
	}
	for _, args := range [][]string{{"rebalance"}, append([]string{"transfers", "plan"}, move...), {"transfers", "show", id}} {
		oneJSON[any](t, cli(append([]string{"-json"}, args...)...))
	}
	cli("rebalance", "clear", "-coin", "USDT").want(t, 0, "forgotten")
}
