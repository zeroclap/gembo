package api

// The gembo commands about moves that Gembo sends (issue #384), run as the built
// CLI against the real handlers.

import (
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLIMovesInsideAVenue(t *testing.T) {
	w := newMovesWorld(t)
	w.keys["mover-key-1234"] = domain.KeyInfo{AccountUID: uidB, Kind: domain.VenueAccountMaster, Read: boolPtr(true), Trade: boolPtr(false),
		Withdraw: boolPtr(false), MoveWallets: boolPtr(true), MoveAccounts: boolPtr(true), IPRestricted: boolPtr(true)}
	srv := gemboServer(t, w.h)
	cli := func(args ...string) cliRun {
		t.Helper()
		return runGembo(t, srv.URL, "", args...)
	}
	move := []string{"wallets", "move", "-from", w.bybit + ":funding", "-to", w.bybit + ":trading", "-coin", "USDT", "-amount", "5"}

	// Nothing can be sent before there is a key and there are limits.
	cli(move...).want(t, 1, "It cannot be sent:", "Add a transfer key", "You have set no limits for USDT", "cannot be sent")
	cli("wallets", "limits").want(t, 0, "USDT", "10 / 10 / 10 / 10", "you have set no limits")
	cli("wallets", "limits", "set", "-coin", "usdt", "-per-move", "8", "-per-day", "20", "-per-account-day", "20", "-in-transit", "8").
		want(t, 0, "Set", "8 / 20 / 20 / 8", "8 / 10 / 10 / 8")
	runGembo(t, srv.URL, "mover-key-1234\nsecret\n", "accounts", "transfer-keys", "add", "-account", w.bybit, "-title", "moves", "-secrets-stdin").
		want(t, 0, "Stored transfer key", "********1234", "move between wallets yes", "withdraw no")
	cli("accounts", "set", "-venue-name", "desk@example.com", w.bybit).want(t, 0, "transfer key", "the venue calls it de")

	// -json shows the plan and sends nothing.
	plan := oneJSON[movePlanView](t, cli(append([]string{"-json"}, move...)...))
	if !plan.Possible || plan.Digest == "" || len(plan.Calls) != 1 {
		t.Fatalf("plan = %+v", plan)
	}
	if list := oneJSON[[]transferView](t, cli("-json", "transfers", "list")); len(list) != 0 {
		t.Fatalf("a plan was stored: %+v", list)
	}

	cli(append(move, "-yes", "-purpose", "margin")...).want(t, 0, "with the transfer key \"moves\"", "Confirmed", "Gembo sends it: approved", "for: margin", "Follow it:")
	list := oneJSON[[]transferView](t, cli("-json", "transfers", "list"))
	if len(list) != 1 || list[0].Send == nil {
		t.Fatalf("transfers = %+v", list)
	}
	id := list[0].ID
	cli("transfers", "show", id).want(t, 0, "Calls:", "[planned]")
	cli("transfers", "resolve", id, "-step", "1", "-sent", "-yes").want(t, 1, "move_state")
	cli("transfers", "confirm", id).want(t, 1, "sent_by_gembo")
	cli("transfers", "stop", id).want(t, 0, "Stopped", "stopped by user", "transfers continue "+id)
	cli("transfers", "continue", "-yes", id).want(t, 0, "Confirmed", "Gembo sends it: approved")

	cli("wallets", "pause").want(t, 0, "Paused", "Your moves are paused")
	cli(append(move, "-yes")...).want(t, 1, "Your moves are paused")
	cli("wallets", "resume").want(t, 0, "Resumed")
	cli("transfers", "cancel", id).want(t, 0, "Status cancelled")

	accounts := oneJSON[[]venueAccountView](t, cli("-json", "accounts", "list"))
	var key string
	for _, a := range accounts {
		if a.TransferKey != nil {
			key = a.TransferKey.ID
		}
	}
	cli("accounts", "transfer-keys", "remove", "-yes", key).want(t, 0, "Removed transfer key "+key)
	cli("wallets", "limits", "clear", "-coin", "USDT").want(t, 0, "Removed", "you have set no limits")
}
