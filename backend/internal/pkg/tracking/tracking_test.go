package tracking

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

var start = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func dec(s string) decimal.Decimal        { return decimal.RequireFromString(s) }
func figure(s string) decimal.NullDecimal { return decimal.NewNullDecimal(dec(s)) }
func end(id, venue string) domain.TransferEnd {
	return domain.TransferEnd{AccountID: id, ExchangeID: venue}
}

// chainMove is a withdrawal of 500 USDT from binance to bybit, fee 1.
func chainMove(id string) domain.Transfer {
	return domain.Transfer{
		ID: id, UserID: "u", Coin: "USDT", Amount: dec("500"), Network: "tron", Origin: domain.OriginPlanned,
		From: end("bn", "binance"), To: end("by", "bybit"), Status: domain.TransferWaiting, PlannedFee: figure("1"),
		Steps: []domain.TransferStep{{N: 1, Kind: domain.TransferStepChain, From: end("bn", "binance"), To: end("by", "bybit"),
			Address: "Tdest", Followed: true, Status: domain.StepPlanned}},
		CreatedAt: start, UpdatedAt: start, ExpiresAt: start.Add(Expiry),
	}
}

func withdrawal(id, amount string, after time.Duration) domain.Movement {
	return domain.Movement{ID: id, AccountID: "bn", ExchangeID: "binance", Kind: domain.MovementWithdrawal, Coin: "USDT",
		Amount: dec(amount), Fee: figure("1"), FeeCoin: "USDT", Address: "Tdest", TxID: "0xAA", Status: domain.MovementDone, At: start.Add(after)}
}

func deposit(id, amount string, after time.Duration) domain.Movement {
	return domain.Movement{ID: id, AccountID: "by", ExchangeID: "bybit", Kind: domain.MovementDeposit, Coin: "USDT",
		Amount: dec(amount), Address: "Tdest", TxID: "aa", Status: domain.MovementDone, At: start.Add(after)}
}

// told is one line a transfer: its status, the movements of its steps and those
// it could be.
func told(transfers []domain.Transfer) string {
	var out []string
	for _, t := range transfers {
		var ids []string
		for _, s := range t.Steps {
			ids = append(ids, s.MovementIDs...)
		}
		line := fmt.Sprintf("%s %s [%s]", t.ID, t.Status, strings.Join(ids, ","))
		if len(t.Candidates) > 0 {
			line += " ?" + strings.Join(t.Candidates, ",")
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return strings.Join(out, "; ")
}

func TestAMoveIsFollowedUntilItArrives(t *testing.T) {
	now := start.Add(time.Hour)
	// Nothing seen: nothing changes.
	if got := Advance([]domain.Transfer{chainMove("a")}, nil, now); len(got) != 0 {
		t.Fatalf("changed %s", told(got))
	}
	sent := Advance([]domain.Transfer{chainMove("a")}, []domain.Movement{withdrawal("w", "499", time.Minute)}, now)
	if told(sent) != "a sent [w]" || sent[0].SentAt == nil || sent[0].CreditedAt != nil || sent[0].Steps[0].Status != domain.StepSent {
		t.Fatalf("sent = %s %+v", told(sent), sent)
	}
	// A deposit that is still confirming is not an arrival.
	pending := deposit("d", "499", 2*time.Minute)
	pending.Status = domain.MovementPending
	moved := []domain.Movement{withdrawal("w", "499", time.Minute), pending}
	sent = Advance(sent, moved, now)
	if told(sent) != "a sent [w,d]" {
		t.Fatalf("pending = %s", told(sent))
	}
	moved[1].Status = domain.MovementDone
	got := Advance(sent, moved, now)
	if told(got) != "a credited [w,d]" || got[0].Proof != domain.ProofVenue || got[0].ActualFee.Decimal.String() != "1" ||
		got[0].Arrived.Decimal.String() != "499" || got[0].CreditedAt == nil || got[0].Steps[0].Status != domain.StepCredited {
		t.Fatalf("credited = %s %+v", told(got), got)
	}
	// And it stays so.
	if again := Advance(got, moved, now.Add(time.Hour)); len(again) != 0 {
		t.Errorf("changed again: %+v", again)
	}
}

func TestOnlyWhatFitsIsTaken(t *testing.T) {
	now := start.Add(time.Hour)
	change := func(f func(*domain.Movement)) domain.Movement {
		m := withdrawal("w", "499", time.Minute)
		f(&m)
		return m
	}
	for name, m := range map[string]domain.Movement{
		"another coin":       change(func(m *domain.Movement) { m.Coin = "USDC" }),
		"another account":    change(func(m *domain.Movement) { m.AccountID = "other" }),
		"another address":    change(func(m *domain.Movement) { m.Address = "Telse" }),
		"a failed one":       change(func(m *domain.Movement) { m.Status = domain.MovementFailed }),
		"too much":           change(func(m *domain.Movement) { m.Amount = dec("501") }),
		"too little":         change(func(m *domain.Movement) { m.Amount = dec("400") }),
		"long before":        change(func(m *domain.Movement) { m.At = start.Add(-time.Hour) }),
		"after it expired":   change(func(m *domain.Movement) { m.At = start.Add(Expiry + time.Minute) }),
		"a move of a wallet": change(func(m *domain.Movement) { m.Kind = domain.MovementWallet }),
	} {
		if got := Advance([]domain.Transfer{chainMove("a")}, []domain.Movement{m}, now); len(got) != 0 {
			t.Errorf("%s: %s", name, told(got))
		}
	}
	// Made shortly before it was declared is the same move.
	if got := Advance([]domain.Transfer{chainMove("a")}, []domain.Movement{change(func(m *domain.Movement) { m.At = start.Add(-20 * time.Minute) })}, now); told(got) != "a sent [w]" {
		t.Errorf("made before: %s", told(got))
	}
}

// Two records that fit are neither's, until the operator says which.
func TestAMatchIsNeverAGuess(t *testing.T) {
	now := start.Add(time.Hour)
	two := []domain.Movement{withdrawal("w1", "499", time.Minute), withdrawal("w2", "499", 2*time.Minute)}
	got := Advance([]domain.Transfer{chainMove("a")}, two, now)
	if told(got) != "a waiting [] ?w1,w2" {
		t.Fatalf("got %s", told(got))
	}
	byID := map[string]domain.Movement{"w1": two[0], "w2": two[1]}
	pinned, err := Pin(got[0], []domain.Movement{two[1]}, byID)
	if err != nil {
		t.Fatal(err)
	}
	if after := Advance([]domain.Transfer{pinned}, two, now); told(after) != "a sent [w2]" {
		t.Errorf("after the pin: %s", told(after))
	}
	// A pin of another takes its place.
	again, _ := Pin(pinned, []domain.Movement{two[0]}, byID)
	if !slices.Equal(again.Steps[0].MovementIDs, []string{"w1"}) {
		t.Errorf("pinned %v", again.Steps[0].MovementIDs)
	}
	stray := two[0]
	stray.AccountID = "other"
	if _, err := Pin(got[0], []domain.Movement{stray}, byID); !errors.Is(err, ErrNotAStep) {
		t.Errorf("another account's record: %v", err)
	}

	// Where the arrival is clear, it says nothing of which withdrawal it was
	// unless one of them is the same transaction.
	two[1].TxID = "0xbb"
	arrived := append(two, deposit("d", "499", 3*time.Minute))
	got = Advance([]domain.Transfer{chainMove("a")}, arrived, now)
	if got[0].Status != domain.TransferCredited {
		t.Errorf("with a deposit: %s", told(got))
	}

	// One record that fits two transfers of other terms is neither's.
	other := chainMove("b")
	other.Purpose = "margin for BTC"
	got = Advance([]domain.Transfer{chainMove("a"), other}, two[:1], now)
	if told(got) != "a waiting [] ?w1; b waiting [] ?w1" {
		t.Errorf("shared: %s", told(got))
	}
	// Of two transfers that are the same, it makes no difference which takes it:
	// the older one does, and the next record the other.
	younger := chainMove("b")
	younger.CreatedAt = start.Add(time.Second)
	got = Advance([]domain.Transfer{younger, chainMove("a")}, two[:1], now)
	if told(got) != "a sent [w1]" {
		t.Errorf("the same: %s", told(got))
	}
	a := got[0]
	got = Advance([]domain.Transfer{a, younger}, two, now)
	if told(got) != "b sent [w2]" {
		t.Errorf("the second: %s", told(got))
	}
}

// A sub-account's transfer is seen by the sender alone, and a venue may list no
// arrival at all.
func TestAMoveBetweenAccounts(t *testing.T) {
	now := start.Add(time.Hour)
	move := chainMove("a")
	move.From, move.To, move.PlannedFee = end("sub", "bybit"), end("main", "bybit"), figure("0")
	move.Steps = []domain.TransferStep{{N: 1, Kind: domain.TransferStepAccount, From: end("sub", "bybit"), To: end("main", "bybit"),
		Followed: true, Status: domain.StepPlanned}}
	sending := domain.Movement{ID: "s", AccountID: "sub", Kind: domain.MovementAccount, Coin: "USDT", Amount: dec("500"),
		FromWallet: "funding", Status: domain.MovementDone, At: start}
	got := Advance([]domain.Transfer{move}, []domain.Movement{sending}, now)
	if told(got) != "a sent [s]" {
		t.Fatalf("got %s", told(got))
	}
	confirmed := Confirm(got[0], now)
	if confirmed.Status != domain.TransferCredited || confirmed.Proof != domain.ProofOperator || confirmed.Steps[0].Status != domain.StepCredited {
		t.Errorf("confirmed = %+v", confirmed)
	}
	receiving := sending
	receiving.ID, receiving.AccountID, receiving.FromWallet, receiving.ToWallet = "r", "main", "", "funding"
	got = Advance(got, []domain.Movement{sending, receiving}, now)
	if told(got) != "a credited [s,r]" || got[0].ActualFee.Decimal.String() != "0" {
		t.Errorf("got %s %+v", told(got), got)
	}
	// An amount that is not exactly the transfer's is another move.
	sending.Amount = dec("499")
	if got := Advance([]domain.Transfer{move}, []domain.Movement{sending}, now); len(got) != 0 {
		t.Errorf("another amount: %s", told(got))
	}
}

// A withdrawal through a master account: what arrived proves the steps before.
func TestArrivalProvesTheStepsBefore(t *testing.T) {
	now := start.Add(time.Hour)
	move := chainMove("a")
	move.From = end("sub", "binance")
	move.Steps = []domain.TransferStep{
		{N: 1, Kind: domain.TransferStepAccount, From: end("sub", "binance"), To: end("", "binance"), Followed: true},
		{N: 2, Kind: domain.TransferStepChain, From: end("", "binance"), To: end("by", "bybit"), Followed: true},
		{N: 3, Kind: domain.TransferStepWallet, From: end("by", "bybit"), To: end("by", "bybit")},
	}
	got := Advance([]domain.Transfer{move}, []domain.Movement{deposit("d", "499", time.Minute)}, now)
	if told(got) != "a credited [d]" || got[0].Steps[0].Status != domain.StepCredited || got[0].ActualFee.Valid {
		t.Errorf("got %s %+v", told(got), got)
	}
}

func TestARecordThatFailsIsLetGo(t *testing.T) {
	now := start.Add(time.Hour)
	sent := Advance([]domain.Transfer{chainMove("a")}, []domain.Movement{withdrawal("w", "499", time.Minute)}, now)
	failed := withdrawal("w", "499", time.Minute)
	failed.Status = domain.MovementFailed
	got := Advance(sent, []domain.Movement{failed}, now)
	if told(got) != "a waiting []" || got[0].SentAt != nil || got[0].ActualFee.Valid {
		t.Errorf("got %s %+v", told(got), got)
	}
	// Made again, it is followed.
	got = Advance(got, []domain.Movement{failed, withdrawal("w2", "499", 5*time.Minute)}, now)
	if told(got) != "a sent [w2]" {
		t.Errorf("got %s", told(got))
	}
}

func TestExpiryAndWhatIsLeftAlone(t *testing.T) {
	late := start.Add(Expiry + time.Hour)
	got := Advance([]domain.Transfer{chainMove("a")}, nil, late)
	if told(got) != "a expired []" {
		t.Fatalf("got %s", told(got))
	}
	// One whose record was seen does not expire.
	sent := Advance([]domain.Transfer{chainMove("a")}, []domain.Movement{withdrawal("w", "499", time.Minute)}, start.Add(time.Hour))
	if got := Advance(sent, []domain.Movement{withdrawal("w", "499", time.Minute)}, late); len(got) != 0 {
		t.Errorf("got %s", told(got))
	}
	// A record a step names that was not read says nothing: the transfer stays.
	if got := Advance(sent, nil, late); len(got) != 0 {
		t.Errorf("with its record unread: %s", told(got))
	}
}

// A wallet venue's own deposit and withdrawal are records of the bridge, and
// what goes to a main wallet is not listed there.
func TestABridge(t *testing.T) {
	now := start.Add(time.Hour)
	move := chainMove("a")
	move.From, move.To = end("bn", "binance"), end("hl", "hyperliquid")
	move.Steps = []domain.TransferStep{
		{N: 1, Kind: domain.TransferStepChain, From: end("bn", "binance"), To: end("hl", "hyperliquid"), Followed: true},
		{N: 2, Kind: domain.TransferStepBridge, From: end("hl", "hyperliquid"), To: end("hl", "hyperliquid"), Followed: true},
	}
	in := deposit("h", "499", 10*time.Minute)
	in.AccountID, in.ExchangeID, in.Address, in.TxID = "hl", "hyperliquid", "", ""
	sent := withdrawal("w", "499", time.Minute)
	sent.Address = ""
	got := Advance([]domain.Transfer{move}, []domain.Movement{sent}, now)
	if told(got) != "a sent [w]" {
		t.Fatalf("got %s", told(got))
	}
	got = Advance(got, []domain.Movement{sent, in}, now)
	if told(got) != "a credited [w,h]" || got[0].ActualFee.Valid {
		t.Errorf("got %s %+v", told(got), got)
	}
}

// Follow reads what is stored, and takes a movement once however often it runs.
func TestFollowOverTheStore(t *testing.T) {
	ctx := context.Background()
	transfers, records := storetest.NewTransfers(), storetest.NewVenueAccounts()
	a, _ := records.SaveVenueAccount(ctx, domain.VenueAccount{UserID: "u", ExchangeID: "binance", VenueUID: "1"})
	move := chainMove("")
	move.Steps[0].From.AccountID = a.ID
	if _, err := transfers.ChangeTransfers(ctx, "u", func([]domain.Transfer) ([]domain.Transfer, error) {
		return []domain.Transfer{move}, nil
	}); err != nil {
		t.Fatal(err)
	}
	w := withdrawal("", "499", time.Minute)
	w.UserID, w.AccountID, w.VenueID = "u", a.ID, "w1"
	if err := records.SaveMovements(ctx, []domain.Movement{w}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Follow(ctx, transfers, records, "u", start.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := transfers.ListTransfers(ctx, "u")
	if len(got) != 1 || got[0].Status != domain.TransferSent || len(got[0].Steps[0].MovementIDs) != 1 {
		t.Errorf("got %+v", got)
	}
	// The record is found however old it has become.
	if err := Follow(ctx, transfers, records, "u", start.Add(30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := transfers.ListTransfers(ctx, "u"); got[0].Status != domain.TransferSent {
		t.Errorf("a month later = %+v", got)
	}
}

// sentMove is a move Gembo sent from a sub-account of venue to its master.
func sentMove(venue, venueID string, state domain.SendStepState) domain.Transfer {
	claimed := start
	return domain.Transfer{
		ID: "s", UserID: "u", Coin: "USDT", Amount: dec("500"), From: end("sub", venue), To: end("main", venue), Status: domain.TransferSent,
		Steps: []domain.TransferStep{{N: 1, Kind: domain.TransferStepAccount, From: end("sub", venue), To: end("main", venue),
			Followed: true, Status: domain.StepSent}},
		Send: &domain.Send{State: domain.SendSending, Steps: []domain.SendStep{
			{N: 1, Kind: domain.TransferStepAccount, ExchangeID: venue, State: state, VenueID: venueID, Amount: dec("500"), ClaimedAt: &claimed}}},
		CreatedAt: start, UpdatedAt: start, ExpiresAt: start.Add(Expiry),
	}
}

func record(id, venue, account, venueID string) domain.Movement {
	m := domain.Movement{ID: id, AccountID: account, ExchangeID: venue, VenueID: venueID, Kind: domain.MovementAccount, Coin: "USDT",
		Amount: dec("500"), Status: domain.MovementDone, At: start.Add(time.Minute)}
	if account == "sub" {
		m.FromWallet = domain.WalletFunding
	} else {
		m.ToWallet = domain.WalletFunding
	}
	return m
}

// The records of a move Gembo sent are put on it for the activity list. Its
// status is what its calls say, never what a record does.
func TestTheRecordsOfASentMoveAreLinked(t *testing.T) {
	now := start.Add(time.Hour)
	two := []domain.Movement{record("out", "bybit", "sub", "call-1"), record("in", "bybit", "main", "call-1")}
	got := Advance([]domain.Transfer{sentMove("bybit", "call-1", domain.SendSubmitted)}, two, now)
	if len(got) != 1 || told(got) != "s sent [out,in]" || got[0].Status != domain.TransferSent {
		t.Fatalf("linked = %s", told(got))
	}
	// A venue that lists a transfer under its call's id is not matched otherwise.
	other := []domain.Movement{record("out", "bybit", "sub", "someone-else's")}
	if got := Advance([]domain.Transfer{sentMove("bybit", "call-1", domain.SendCredited)}, other, now); len(got) != 0 {
		t.Errorf("another call's record: %s", told(got))
	}
	// OKX lists it under an id of its own: the one record that fits is taken, and
	// none when two do.
	one := []domain.Movement{record("out", "okx", "sub", "ledger-1")}
	if got := Advance([]domain.Transfer{sentMove("okx", "call-1", domain.SendCredited)}, one, now); told(got) != "s sent [out]" {
		t.Errorf("by fit: %s", told(got))
	}
	two = []domain.Movement{record("out", "okx", "sub", "ledger-1"), record("out2", "okx", "sub", "ledger-2")}
	if got := Advance([]domain.Transfer{sentMove("okx", "call-1", domain.SendCredited)}, two, now); len(got) != 0 {
		t.Errorf("two that fit: %s", told(got))
	}
	// Nothing is taken for a call that was not made.
	if got := Advance([]domain.Transfer{sentMove("okx", "", domain.SendPlanned)}, one, now); len(got) != 0 {
		t.Errorf("a planned call: %s", told(got))
	}
}
