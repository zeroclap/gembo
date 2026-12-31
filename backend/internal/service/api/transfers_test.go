package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/moveplan"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// transfersWorld is a user with an account at binance and one at bybit, whose
// wallets and networks were read, and another user with an account of their own.
type transfersWorld struct {
	*accountsWorld
	transfers            *storetest.Transfers
	positions            *mockPositionStore
	binance, bybit, them string
}

const tronContract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

func newTransfersWorld(t *testing.T) *transfersWorld {
	t.Helper()
	w := &transfersWorld{accountsWorld: newAccountsWorld(t), transfers: storetest.NewTransfers(), positions: newMockPositionStore()}
	WithTransfers(w.transfers)(w.h)
	WithPositionStore(w.positions)(w.h)
	WithDealStore(w.positions)(w.h)
	WithWorkOrderStore(&fakeWorkStore{ps: w.positions})(w.h)

	ctx := context.Background()
	account := func(user, venue, uid, usdt string) string {
		a, err := w.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: user, ExchangeID: venue, VenueUID: uid, Kind: domain.VenueAccountMaster})
		if err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC()
		if err := w.stored.SetAccountSnapshot(ctx, domain.AccountSnapshot{AccountID: a.ID, ExchangeID: venue,
			Wallets: []domain.Wallet{{Name: domain.WalletFunding, ReadAt: &at, Amounts: []domain.WalletAmount{
				{Coin: "USDT", Total: decimal.RequireFromString(usdt), Free: decimal.NewNullDecimal(decimal.RequireFromString(usdt))}}}},
		}); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	w.binance = account("test-user-id", "binance", uidA, "1000")
	w.bybit = account("test-user-id", "bybit", uidB, "0")
	w.them = account("someone-else", "bybit", "700000009999", "500")
	for _, venue := range []string{"binance", "bybit"} {
		if err := w.stored.SetVenueNetworks(ctx, domain.VenueNetworks{ExchangeID: venue, ReadAt: time.Now().UTC(), Networks: []domain.CoinNetwork{{
			Coin: "USDT", Chain: "TRX", Contract: tronContract, Deposit: true, Withdraw: true,
			WithdrawFee: decimal.NewNullDecimal(decimal.NewFromInt(1)), WithdrawMin: decimal.NewNullDecimal(decimal.NewFromInt(10)),
		}}}); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func (w *transfersWorld) declare(amount, purpose string) string {
	return `{"from":"` + w.binance + `","to":"` + w.bybit + `","coin":"usdt","amount":"` + amount + `","purpose":"` + purpose + `"}`
}

func (w *transfersWorld) movement(m domain.Movement) domain.Movement {
	w.t.Helper()
	m.UserID, m.Coin, m.Status = "test-user-id", "USDT", domain.MovementDone
	if m.At.IsZero() {
		m.At = time.Now().UTC()
	}
	if err := w.stored.SaveMovements(context.Background(), []domain.Movement{m}); err != nil {
		w.t.Fatal(err)
	}
	all, err := w.stored.ListMovements(context.Background(), m.UserID, domain.MovementFilter{From: m.At.Add(-time.Second)})
	if err != nil {
		w.t.Fatal(err)
	}
	for _, got := range all {
		if got.VenueID == m.VenueID {
			return got
		}
	}
	w.t.Fatal("the movement was not stored")
	return m
}

func (w *transfersWorld) withdrawal(venueID, amount string) domain.Movement {
	return w.movement(domain.Movement{AccountID: w.binance, ExchangeID: "binance", VenueID: venueID, Kind: domain.MovementWithdrawal,
		Amount: decimal.RequireFromString(amount), Fee: decimal.NewNullDecimal(decimal.NewFromInt(1)), FeeCoin: "USDT", TxID: "tx-" + venueID})
}

func TestPlanningAMove(t *testing.T) {
	w := newTransfersWorld(t)
	query := func(from, to, amount string) string {
		return "/v1/transfers/plan?from=" + from + "&to=" + to + "&coin=USDT&amount=" + amount
	}
	p := read[moveplan.Plan](w.accountsWorld, 200, "GET", query(w.binance, w.bybit, "500"), "")
	if !p.Possible || p.Network != "tron" || p.Fee.Decimal.String() != "1" || p.Arrives.Decimal.String() != "499" || len(p.Steps) == 0 || len(p.After) != 2 {
		t.Fatalf("plan = %+v", p)
	}
	// No address of bybit was read, so the coin is asked for.
	if wanted, _ := w.stored.WantedCoins(context.Background(), "test-user-id"); !p.AddressMissing || len(wanted) != 1 || wanted[0] != "USDT" {
		t.Errorf("address missing %v, wanted %v", p.AddressMissing, wanted)
	}
	if p := read[moveplan.Plan](w.accountsWorld, 200, "GET", query(w.binance, w.bybit, "5000"), ""); p.Possible || len(p.Blockers) == 0 {
		t.Errorf("more than is held: %+v", p)
	}
	// An account of another user is not found, either way.
	w.refused(404, "not_found", "GET", query(w.binance, w.them, "5"), "")
	w.refused(404, "not_found", "GET", query(w.them, w.binance, "5"), "")
	w.refused(400, "invalid_query", "GET", query(w.binance, w.bybit, "nothing"), "")
	w.refused(400, "invalid_query", "GET", query(w.binance, w.bybit, "-1"), "")
	w.refused(400, "invalid_query", "GET", query(w.binance, w.bybit, "5")+"&network=nowhere", "")
	w.refused(400, "invalid_query", "GET", query(w.binance, w.bybit, "5")+"&to_wallet=pocket", "")
}

func TestAMoveIsDeclaredAndFollowed(t *testing.T) {
	w := newTransfersWorld(t)
	declared := read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers", w.declare("500", "margin for bybit"))
	if declared.Status != domain.TransferWaiting || declared.Origin != domain.OriginPlanned || declared.Purpose != "margin for bybit" ||
		declared.Network != "tron" || declared.PlannedFee.Decimal.String() != "1" || declared.FromName == "" || len(declared.Movements) != 0 {
		t.Fatalf("declared = %+v", declared)
	}
	id := declared.ID

	// The withdrawal is seen, then the deposit.
	sent := w.withdrawal("w1", "499")
	got := read[transferView](w.accountsWorld, 200, "GET", "/v1/transfers/"+id, "")
	if got.Status != domain.TransferSent || len(got.Movements) != 1 || got.Movements[0].ID != sent.ID {
		t.Fatalf("after the withdrawal: %+v", got)
	}
	arrived := w.movement(domain.Movement{AccountID: w.bybit, ExchangeID: "bybit", VenueID: "d1", Kind: domain.MovementDeposit,
		Amount: decimal.NewFromInt(499), TxID: sent.TxID})
	list := read[[]transferView](w.accountsWorld, 200, "GET", "/v1/transfers", "")
	if len(list) != 1 || list[0].Status != domain.TransferCredited || list[0].ActualFee.Decimal.String() != "1" ||
		list[0].Arrived.Decimal.String() != "499" || list[0].Proof != domain.ProofVenue {
		t.Fatalf("after the deposit: %+v", list)
	}
	w.refused(409, "transfer_ended", "POST", "/v1/transfers/"+id+"/cancel", "")
	w.refused(409, "transfer_ended", "POST", "/v1/transfers/"+id+"/match", `{"movement_ids":["`+arrived.ID+`"]}`)

	// The activity list names the transfer on the row it is, with what it was
	// for.
	activity := read[activityView](w.accountsWorld, 200, "GET", "/v1/wallets/activity", "")
	if len(activity.Rows) != 1 || activity.Rows[0].TransferID != id || activity.Rows[0].Origin != domain.OriginPlanned ||
		activity.Rows[0].Purpose != "margin for bybit" {
		t.Errorf("activity = %+v", activity.Rows)
	}
}

// Two records that fit are matched with nothing until the operator says which,
// and a record is one transfer's only.
func TestSayingWhichRecordItWas(t *testing.T) {
	w := newTransfersWorld(t)
	first, second := w.withdrawal("w1", "499"), w.withdrawal("w2", "499")
	declared := read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers", w.declare("500", ""))
	if declared.Status != domain.TransferWaiting || len(declared.Candidates) != 2 || len(declared.Movements) != 2 {
		t.Fatalf("declared = %+v", declared)
	}
	path := "/v1/transfers/" + declared.ID + "/match"
	got := read[transferView](w.accountsWorld, 200, "POST", path, `{"movement_ids":["`+second.ID+`"]}`)
	if got.Status != domain.TransferSent || len(got.Candidates) != 0 || len(got.Movements) != 1 || got.Movements[0].ID != second.ID {
		t.Fatalf("matched = %+v", got)
	}
	other := read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers", w.declare("500", "another"))
	w.refused(409, "movement_taken", "POST", "/v1/transfers/"+other.ID+"/match", `{"movement_ids":["`+second.ID+`"]}`)
	// The first is the only one left, so it is the other's without being told.
	if other.Status != domain.TransferSent || other.Movements[0].ID != first.ID {
		t.Errorf("the other = %+v", other)
	}
	w.refused(404, "not_found", "POST", path, `{"movement_ids":["none"]}`)
	w.refused(400, "invalid_body", "POST", path, `{"movement_ids":[]}`)
	// A record that is no step of it.
	stray := w.movement(domain.Movement{AccountID: w.bybit, ExchangeID: "bybit", VenueID: "x", Kind: domain.MovementWithdrawal, Amount: decimal.NewFromInt(3)})
	w.refused(422, "not_a_step", "POST", path, `{"movement_ids":["`+stray.ID+`"]}`)
	// One the venue says failed moved nothing.
	failed := w.withdrawal("w3", "499")
	failed.Status = domain.MovementFailed
	if err := w.stored.SaveMovements(context.Background(), []domain.Movement{failed}); err != nil {
		t.Fatal(err)
	}
	w.refused(422, "not_a_step", "POST", path, `{"movement_ids":["`+failed.ID+`"]}`)
}

func TestConfirmingAndCancelling(t *testing.T) {
	w := newTransfersWorld(t)
	one := read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers", w.declare("500", ""))
	two := read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers", w.declare("20", ""))
	got := read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers/"+one.ID+"/confirm", "")
	if got.Status != domain.TransferCredited || got.Proof != domain.ProofOperator {
		t.Errorf("confirmed = %+v", got)
	}
	got = read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers/"+two.ID+"/cancel", "")
	if got.Status != domain.TransferCancelled {
		t.Errorf("cancelled = %+v", got)
	}
	w.refused(409, "transfer_ended", "POST", "/v1/transfers/"+two.ID+"/confirm", "")
	w.refused(404, "not_found", "POST", "/v1/transfers/none/confirm", "")
	w.refused(404, "not_found", "GET", "/v1/transfers/none", "")
}

func TestWhatCannotBeFollowed(t *testing.T) {
	w := newTransfersWorld(t)
	w.refused(422, "cannot_follow", "POST", "/v1/transfers",
		`{"from":"`+w.binance+`","to":"`+w.binance+`","coin":"USDT","amount":"5"}`)
	w.refused(404, "not_found", "POST", "/v1/transfers", `{"from":"`+w.them+`","to":"`+w.bybit+`","coin":"USDT","amount":"5"}`)
	w.refused(400, "invalid_request", "POST", "/v1/transfers", w.declare("5", "")[:len(w.declare("5", ""))-1]+`,"origin":"exchange"}`)
	w.refused(400, "invalid_purpose", "POST", "/v1/transfers", w.declare("5", `two\nlines`))
	w.refused(400, "invalid_purpose", "POST", "/v1/transfers", w.declare("5", strings.Repeat("a", maxPurpose+1)))
	for range maxOpenTransfers {
		read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers", w.declare("5", ""))
	}
	w.refused(409, "too_many_transfers", "POST", "/v1/transfers", w.declare("5", ""))
}

// What one user declared, another cannot see or change.
func TestTransfersAreEachUsersOwn(t *testing.T) {
	w := newTransfersWorld(t)
	theirs, err := w.transfers.ChangeTransfers(context.Background(), "someone-else", func([]domain.Transfer) ([]domain.Transfer, error) {
		return []domain.Transfer{{UserID: "someone-else", Coin: "USDT", Status: domain.TransferWaiting}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	id := theirs[0].ID
	if list := read[[]transferView](w.accountsWorld, 200, "GET", "/v1/transfers?all=true", ""); len(list) != 0 {
		t.Errorf("list = %+v", list)
	}
	w.refused(404, "not_found", "GET", "/v1/transfers/"+id, "")
	for _, change := range []string{"confirm", "cancel"} {
		w.refused(404, "not_found", "POST", "/v1/transfers/"+id+"/"+change, "")
	}
	mine := w.withdrawal("w1", "499")
	w.refused(404, "not_found", "POST", "/v1/transfers/"+id+"/match", `{"movement_ids":["`+mine.ID+`"]}`)
}

func TestRebalancing(t *testing.T) {
	w := newTransfersWorld(t)
	if got := read[[]rebalanceReportView](w.accountsWorld, 200, "GET", "/v1/rebalance", ""); len(got) != 0 {
		t.Errorf("with no targets: %+v", got)
	}
	set := read[domain.RebalanceSettings](w.accountsWorld, 200, "PUT", "/v1/rebalance/settings/usdt", `{"targets":{"binance":"50","bybit":"50"}}`)
	if set.Coin != "USDT" || set.DriftPct.String() != "10" || set.DriftAmount.String() != "100" || !set.BufferAmount.IsZero() {
		t.Errorf("settings = %+v", set)
	}
	got := read[[]rebalanceReportView](w.accountsWorld, 200, "GET", "/v1/rebalance", "")
	if len(got) != 1 || !got[0].Report.Complete || got[0].Report.Total.Decimal.String() != "1000" || len(got[0].Moves) != 1 {
		t.Fatalf("report = %+v", got)
	}
	m := got[0].Moves[0]
	if m.From.AccountID != w.binance || m.To.AccountID != w.bybit || m.Amount.String() != "500" || !m.Possible || m.Network != "tron" || m.Fee.Decimal.String() != "1" {
		t.Errorf("move = %+v", m)
	}
	// What is declared to be on the way is not suggested again.
	read[transferView](w.accountsWorld, 200, "POST", "/v1/transfers", w.declare("500", ""))
	got = read[[]rebalanceReportView](w.accountsWorld, 200, "GET", "/v1/rebalance?coin=USDT", "")
	if len(got) != 1 || len(got[0].Moves) != 0 {
		t.Errorf("with the move on its way: %+v", got)
	}

	for _, body := range []string{
		`{}`, `{"targets":{}}`, `{"targets":{"binance":"60","bybit":"60"}}`, `{"targets":{"kraken":"100"}}`,
		`{"targets":{"binance":"100","bybit":"0"}}`, `{"targets":{"binance":"100"},"drift_pct":"101"}`,
		`{"targets":{"binance":"100"},"buffer_amount":"-1"}`,
	} {
		w.refused(400, "invalid_request", "PUT", "/v1/rebalance/settings/USDT", body)
	}
	read[map[string]string](w.accountsWorld, 200, "DELETE", "/v1/rebalance/settings/USDT", "")
	w.refused(404, "not_found", "DELETE", "/v1/rebalance/settings/USDT", "")
}

func TestTransfersNeedTheirStores(t *testing.T) {
	w := newAccountsWorld(t)
	for _, path := range []string{"/v1/transfers", "/v1/rebalance"} {
		w.refused(503, "transfers_unavailable", "GET", path, "")
	}
}
