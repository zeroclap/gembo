package api

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// movesWorld is a user who may move money, with a bybit account that holds 100
// USDT in its funding wallet, and a wallet-manager that sends.
type movesWorld struct {
	*transfersWorld
	moves *storetest.Moves
	guard *fakeGuardStore
}

func newMovesWorld(t *testing.T) *movesWorld {
	t.Helper()
	w := &movesWorld{transfersWorld: newTransfersWorld(t), moves: storetest.NewMoves(), guard: &fakeGuardStore{}}
	w.moves.Transfers, w.moves.VenueAccounts = w.transfers, w.stored
	WithMoves(w.moves)(w.h)
	WithOrderGuardStore(w.guard)(w.h)
	public, _, err := transferkey.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := transferkey.NewSealer(public)
	if err != nil {
		t.Fatal(err)
	}
	WithTransferKeySealer(sealer)(w.h)
	w.users.usersByID["test-user-id"].CanMoveFunds = true

	at := time.Now().UTC()
	amount := func(v string) []domain.WalletAmount {
		return []domain.WalletAmount{{Coin: "USDT", Total: decimal.RequireFromString(v), Free: decimal.NewNullDecimal(decimal.RequireFromString(v))}}
	}
	if err := w.stored.SetAccountSnapshot(context.Background(), domain.AccountSnapshot{AccountID: w.bybit, ExchangeID: "bybit",
		Wallets: []domain.Wallet{{Name: domain.WalletFunding, ReadAt: &at, Amounts: amount("100")}, {Name: domain.WalletTrading, ReadAt: &at, Amounts: amount("20")}},
	}); err != nil {
		t.Fatal(err)
	}
	w.publish(transferguard.ModeLive)
	return w
}

// publish is wallet-manager saying what it enforces.
func (w *movesWorld) publish(mode transferguard.Mode) {
	w.t.Helper()
	ten := decimal.NewFromInt(10)
	raw, err := json.Marshal(transferguard.Settings{Env: config.EnvCI, Mode: mode, InternalMoves: true,
		Ceilings: map[string]config.TransferCaps{"USDT": {PerTransfer: ten, PerDay: ten, PerDestinationPerDay: ten, InTransit: ten}}})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.moves.SaveWalletManager(context.Background(), raw); err != nil {
		w.t.Fatal(err)
	}
}

// key gives an account a transfer key.
func (w *movesWorld) key(accountID string) {
	w.t.Helper()
	if err := w.moves.CreateTransferKey(context.Background(), &domain.TransferKey{ID: "key-" + accountID, UserID: "test-user-id",
		AccountID: accountID, ExchangeID: "bybit", VenueUID: uidB, Title: "moves", KeyHint: "abcd"}); err != nil {
		w.t.Fatal(err)
	}
}

const limitsBody = `{"per_transfer":"8","per_day":"20","per_destination_per_day":"20","in_transit":"8"}`

func (w *movesWorld) toTrading(amount string) string {
	return "from=" + w.bybit + "&from_wallet=funding&to=" + w.bybit + "&to_wallet=trading&coin=usdt&amount=" + amount
}

func (w *movesWorld) plan(query string) movePlanView {
	w.t.Helper()
	return read[movePlanView](w.accountsWorld, 200, "GET", "/v1/moves/plan?"+query, "")
}

func (w *movesWorld) confirm(amount, digest string) string {
	return `{"from":"` + w.bybit + `","from_wallet":"funding","to":"` + w.bybit + `","to_wallet":"trading","coin":"usdt","amount":"` +
		amount + `","digest":"` + digest + `"}`
}

func blockedBy(p movePlanView, words string) bool {
	return !p.Possible && slices.ContainsFunc(p.Blockers, func(b string) bool { return strings.Contains(b, words) })
}

func TestWhatKeepsAMoveFromBeingSent(t *testing.T) {
	w := newMovesWorld(t)
	if p := w.plan(w.toTrading("5")); !blockedBy(p, "Add a transfer key") || !blockedBy(p, "You have set no limits for USDT") || p.Digest == "" || len(p.Calls) != 1 {
		t.Fatalf("with no key and no limits: %+v", p)
	}
	w.key(w.bybit)
	read[moveLimitsView](w.accountsWorld, 200, "PUT", "/v1/move-limits/usdt", limitsBody)
	p := w.plan(w.toTrading("5"))
	if !p.Possible || len(p.Blockers) != 0 || p.Calls[0].KeyTitle != "moves" || p.Calls[0].KeyAccountID != w.bybit || p.Caps == nil ||
		p.Caps.Effective.PerTransfer.String() != "8" || p.Caps.Effective.PerDay.String() != "10" {
		t.Fatalf("plan = %+v", p)
	}
	if p := w.plan(w.toTrading("9")); !blockedBy(p, "over the limit of one move") {
		t.Errorf("over the user's limit: %+v", p)
	}

	w.users.usersByID["test-user-id"].CanMoveFunds = false
	if p := w.plan(w.toTrading("5")); !blockedBy(p, "may not move money") {
		t.Errorf("a user who may not: %+v", p)
	}
	w.refused(403, "moves_not_allowed", "POST", "/v1/moves", w.confirm("5", p.Digest))
	w.users.usersByID["test-user-id"].CanMoveFunds = true

	w.guard.kill = domain.KillSwitch{Halted: true}
	w.refused(422, "cannot_move", "POST", "/v1/moves", w.confirm("5", p.Digest))
	w.guard.kill = domain.KillSwitch{}

	read[moveLimitsView](w.accountsWorld, 200, "POST", "/v1/moves/pause", "")
	if p := w.plan(w.toTrading("5")); !blockedBy(p, "Your moves are paused") {
		t.Errorf("paused: %+v", p)
	}
	if v := read[moveLimitsView](w.accountsWorld, 200, "DELETE", "/v1/moves/pause", ""); v.PausedAt != nil {
		t.Errorf("resumed: %+v", v)
	}

	w.publish(transferguard.ModeOff)
	if p := w.plan(w.toTrading("5")); !blockedBy(p, "switched off") {
		t.Errorf("switched off: %+v", p)
	}
	w.publish(transferguard.ModeDryRun)
	if p := w.plan(w.toTrading("5")); !p.Possible || len(p.Warnings) == 0 {
		t.Errorf("dry run: %+v", p)
	}

	// Another user's account is not found, either way.
	w.refused(404, "not_found", "GET", "/v1/moves/plan?from="+w.them+"&to="+w.bybit+"&coin=USDT&amount=1", "")
	w.refused(404, "not_found", "GET", "/v1/moves/plan?from="+w.bybit+"&to="+w.them+"&coin=USDT&amount=1", "")
	w.refused(400, "invalid_query", "GET", "/v1/moves/plan?"+w.toTrading("x"), "")
}

func TestAMoveIsConfirmedStoppedAndContinued(t *testing.T) {
	w := newMovesWorld(t)
	w.key(w.bybit)
	read[moveLimitsView](w.accountsWorld, 200, "PUT", "/v1/move-limits/usdt", limitsBody)
	p := w.plan(w.toTrading("5"))

	w.refused(409, "plan_changed", "POST", "/v1/moves", w.confirm("5", "another"))
	w.refused(409, "plan_changed", "POST", "/v1/moves", w.confirm("6", p.Digest))
	v := read[transferView](w.accountsWorld, 200, "POST", "/v1/moves", w.confirm("5", p.Digest))
	if v.Send == nil || v.Send.State != domain.SendApproved || len(v.Calls) != 1 || v.Calls[0].State != string(domain.SendPlanned) || v.Digest != p.Digest {
		t.Fatalf("confirmed = %+v", v)
	}

	// What a person says of a move made by hand is not said of this one.
	w.refused(409, "sent_by_gembo", "POST", "/v1/transfers/"+v.ID+"/confirm", "")
	record := w.withdrawal("w9", "5")
	w.refused(409, "sent_by_gembo", "POST", "/v1/transfers/"+v.ID+"/match", `{"movement_ids":["`+record.ID+`"]}`)
	w.refused(409, "move_state", "POST", "/v1/moves/"+v.ID+"/resolve", `{"step":1,"sent":true}`)

	stopped := read[transferView](w.accountsWorld, 200, "POST", "/v1/moves/"+v.ID+"/stop", "")
	if stopped.Send.State != domain.SendStopped || stopped.Status != domain.TransferWaiting {
		t.Fatalf("stopped = %+v", stopped.Send)
	}
	w.refused(409, "plan_changed", "POST", "/v1/moves/"+v.ID+"/continue", `{"digest":"another"}`)
	continued := read[transferView](w.accountsWorld, 200, "POST", "/v1/moves/"+v.ID+"/continue", `{"digest":"`+stopped.Digest+`"}`)
	if continued.Send.State != domain.SendApproved {
		t.Fatalf("continued = %+v", continued.Send)
	}

	cancelled := read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers/"+v.ID+"/cancel", "")
	if cancelled.Status != domain.TransferCancelled || cancelled.Send.State != domain.SendCancelled {
		t.Fatalf("cancelled = %+v", cancelled)
	}
	w.refused(409, "transfer_ended", "POST", "/v1/moves/"+v.ID+"/stop", "")

	// A transfer made by hand is not one Gembo sends.
	byHand := read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers", w.declare("5", "by hand"))
	w.refused(409, "not_sent_by_gembo", "POST", "/v1/moves/"+byHand.ID+"/stop", "")
	w.refused(404, "not_found", "POST", "/v1/moves/none/stop", "")
}

func TestLimitsAreTheUsers(t *testing.T) {
	w := newMovesWorld(t)
	v := read[moveLimitsView](w.accountsWorld, 200, "GET", "/v1/move-limits", "")
	if !v.CanMoveFunds || !v.Sending.On || len(v.Coins) != 1 || v.Coins[0].Limits != nil || v.Coins[0].Effective != nil || v.Coins[0].Problem == "" {
		t.Fatalf("limits = %+v", v)
	}
	w.refused(400, "invalid_body", "PUT", "/v1/move-limits/usdt", `{"per_transfer":"8","per_day":"20","per_destination_per_day":"20"}`)
	v = read[moveLimitsView](w.accountsWorld, 200, "PUT", "/v1/move-limits/usdt", limitsBody)
	if v.Coins[0].Effective == nil || v.Coins[0].Effective.PerDay.String() != "10" || v.Coins[0].Effective.PerTransfer.String() != "8" {
		t.Fatalf("limits = %+v", v.Coins[0])
	}
	// A coin with no ceiling on the platform is not moved, whatever the user sets.
	v = read[moveLimitsView](w.accountsWorld, 200, "PUT", "/v1/move-limits/btc", limitsBody)
	if v.Coins[0].Coin != "BTC" || v.Coins[0].Effective != nil {
		t.Errorf("a coin with no ceiling: %+v", v.Coins[0])
	}
	read[moveLimitsView](w.accountsWorld, 200, "DELETE", "/v1/move-limits/usdt", "")
	w.refused(404, "not_found", "DELETE", "/v1/move-limits/usdt", "")

	w.users.usersByID["test-user-id"].CanMoveFunds = false
	w.refused(403, "moves_not_allowed", "PUT", "/v1/move-limits/usdt", limitsBody)
	// Taking a right away needs none.
	read[moveLimitsView](w.accountsWorld, 200, "POST", "/v1/moves/pause", "")
	w.refused(403, "moves_not_allowed", "DELETE", "/v1/moves/pause", "")
}

func TestATransferKeyIsStoredOnlyWhenTheVenueSaysWhatItMayDo(t *testing.T) {
	yes, no := boolPtr(true), boolPtr(false)
	mover := func() domain.KeyInfo {
		return domain.KeyInfo{AccountUID: uidB, Kind: domain.VenueAccountMaster, Read: yes, Trade: no, Withdraw: no,
			MoveWallets: yes, MoveAccounts: yes, IPRestricted: yes}
	}
	body := func(account, key string) string {
		return `{"account_id":"` + account + `","title":"moves","api_key":"` + key + `","api_secret":"secret"}`
	}
	for name, c := range map[string]struct {
		change func(*domain.KeyInfo)
		code   string
	}{
		"of another account":           {func(k *domain.KeyInfo) { k.AccountUID = uidA }, "key_of_another_account"},
		"that can withdraw":            {func(k *domain.KeyInfo) { k.Withdraw = yes }, "key_can_withdraw"},
		"that may or may not withdraw": {func(k *domain.KeyInfo) { k.Withdraw = nil }, "key_can_withdraw"},
		"that can move nothing":        {func(k *domain.KeyInfo) { k.MoveWallets, k.MoveAccounts = no, no }, "key_cannot_move"},
		"that can trade":               {func(k *domain.KeyInfo) { k.Trade = yes }, "key_can_trade"},
		"that may or may not trade":    {func(k *domain.KeyInfo) { k.Trade = nil }, "key_can_trade"},
		"that can trade spot":          {func(k *domain.KeyInfo) { k.Permissions = []string{"Spot:SpotTrade"} }, "key_can_trade"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newMovesWorld(t)
			info := mover()
			c.change(&info)
			w.keys["mover-key-1234"] = info
			w.refused(422, c.code, "POST", "/v1/account/transfer-keys", body(w.bybit, "mover-key-1234"))
			if keys, _ := w.moves.ListTransferKeys(context.Background(), "test-user-id"); len(keys) != 0 {
				t.Errorf("a refused key is stored: %+v", keys)
			}
		})
	}

	w := newMovesWorld(t)
	w.keys["mover-key-1234"] = mover()
	k := read[transferKeyView](w.accountsWorld, 200, "POST", "/v1/account/transfer-keys", body(w.bybit, "mover-key-1234"))
	if k.APIKey != keyMask+"1234" || k.AccountID != w.bybit || k.Check.Status != domain.KeyCheckOK {
		t.Fatalf("stored = %+v", k)
	}
	stored, _ := w.moves.ListTransferKeys(context.Background(), "test-user-id")
	if len(stored) != 1 || len(stored[0].Sealed) == 0 || strings.Contains(string(stored[0].Sealed), "mover-key-1234") ||
		strings.Contains(string(stored[0].Sealed), "secret") {
		t.Fatalf("the key is not sealed: %+v", stored)
	}
	w.refused(409, "transfer_key_exists", "POST", "/v1/account/transfer-keys", body(w.bybit, "mover-key-1234"))
	// Nor is a key that moves money one the trading processes are given.
	w.refused(409, "key_in_use", "POST", "/v1/account/credentials",
		`{"exchange_id":"bybit","title":"trading","api_key":"mover-key-1234","api_secret":"secret"}`)
	accounts := read[[]venueAccountView](w.accountsWorld, 200, "GET", "/v1/account/venue-accounts", "")
	if !slices.ContainsFunc(accounts, func(a venueAccountView) bool { return a.TransferKey != nil && a.TransferKey.ID == k.ID }) {
		t.Errorf("accounts do not show the key: %+v", accounts)
	}
	w.refused(404, "not_found", "POST", "/v1/account/transfer-keys", body(w.them, "mover-key-1234"))
	w.refused(400, "invalid_key", "POST", "/v1/account/transfer-keys", `{"account_id":"`+w.bybit+`","title":"moves","api_key":"k"}`)

	read[map[string]bool](w.accountsWorld, 200, "DELETE", "/v1/account/transfer-keys/"+k.ID, "")
	w.refused(404, "not_found", "DELETE", "/v1/account/transfer-keys/"+k.ID, "")

	// A key stored as a trading key is not one that moves money.
	w.users.credsByUser["test-user-id"] = []domain.ExchangeCredential{{ID: "c", UserID: "test-user-id", ExchangeID: "bybit", APIKey: "trading-key"}}
	w.refused(409, "key_in_use", "POST", "/v1/account/transfer-keys", body(w.bybit, "trading-key"))

	w.h.transferSealer = nil
	w.refused(503, "transfer_keys_unavailable", "POST", "/v1/account/transfer-keys", body(w.bybit, "mover-key-1234"))
	w.users.usersByID["test-user-id"].CanMoveFunds = false
	w.refused(403, "moves_not_allowed", "POST", "/v1/account/transfer-keys", body(w.bybit, "mover-key-1234"))
}
