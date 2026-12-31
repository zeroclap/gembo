package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/moves"
	"github.com/zeroclap/gembo/internal/store"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #384.

func venueAccount(t *testing.T, ps *pgstore.Store, userID, uid string) domain.VenueAccount {
	t.Helper()
	a, err := ps.SaveVenueAccount(context.Background(), domain.VenueAccount{UserID: userID, ExchangeID: "bybit", VenueUID: uid})
	if err != nil {
		t.Fatal(err)
	}
	return *a
}

// sendTransfer stores a transfer Gembo sends, of one step from one account to
// another.
func sendTransfer(t *testing.T, ps *pgstore.Store, userID, from, to, amount string) domain.Transfer {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Microsecond)
	stored, err := ps.ChangeTransfers(context.Background(), userID, func([]domain.Transfer) ([]domain.Transfer, error) {
		tr := domain.Transfer{
			Coin: "USDT", Amount: decimal.RequireFromString(amount), Status: domain.TransferWaiting, CreatedAt: at,
			From: domain.TransferEnd{AccountID: from, ExchangeID: "bybit", Wallet: "funding"},
			To:   domain.TransferEnd{AccountID: to, ExchangeID: "bybit", Wallet: "funding"},
			Send: &domain.Send{Steps: []domain.SendStep{{
				N: 1, Kind: domain.TransferStepAccount, ExchangeID: "bybit", FromAccountID: from, FromWallet: "funding",
				ToAccountID: to, ToWallet: "funding", Amount: decimal.RequireFromString(amount), KeyAccountID: from,
				State: domain.SendPlanned,
			}}},
		}
		moves.Approve(&tr, at)
		return []domain.Transfer{tr}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return stored[0]
}

func TestAMoveGemboSends(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	from, to := venueAccount(t, ps, p.UserID, "1"), venueAccount(t, ps, p.UserID, "2")
	tr := sendTransfer(t, ps, p.UserID, from.ID, to.ID, "12.5")

	claimed := time.Now().UTC().Truncate(time.Microsecond)
	change := func(f func(*domain.Transfer)) {
		t.Helper()
		if _, err := ps.ChangeTransfers(ctx, p.UserID, func(all []domain.Transfer) ([]domain.Transfer, error) {
			f(&all[0])
			return all[:1], nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	change(func(tr *domain.Transfer) {
		s := &tr.Send.Steps[0]
		s.State, s.ClientID, s.Attempts, s.ClaimedAt = domain.SendSubmitting, "0123456789abcdef0123456789abcdef", 1, &claimed
		tr.Send.ReservedAt = &claimed
		tr.Send.Event(claimed, 1, domain.SendEventClaimed, "")
	})
	change(func(tr *domain.Transfer) {
		moves.Apply(tr, 1, moves.Outcome{State: domain.SendUnknown, Reason: "r", Detail: "the venue did not answer"}, claimed)
	})

	got, err := ps.GetTransfer(ctx, p.UserID, tr.ID)
	if err != nil || got == nil || got.Send == nil {
		t.Fatal(got, err)
	}
	s := got.Send.Steps[0]
	if s.State != domain.SendUnknown || s.ClientID != "0123456789abcdef0123456789abcdef" || s.Attempts != 1 || s.Reason != "r" ||
		s.ID == "" || s.Amount.String() != "12.5" || s.ClaimedAt == nil || !s.ClaimedAt.Equal(claimed) {
		t.Errorf("step = %+v", s)
	}
	if got.Send.ReservedAt == nil || got.Send.ApprovedUntil == nil || got.Status != domain.TransferSent {
		t.Errorf("send = %+v, status %s", got.Send, got.Status)
	}
	var kinds []string
	for _, e := range got.Send.Events {
		kinds = append(kinds, e.Kind)
	}
	if len(kinds) != 3 || kinds[0] != domain.SendEventApproved || kinds[1] != domain.SendEventClaimed || kinds[2] != domain.SendEventUnknown ||
		got.Send.Events[2].Detail != "the venue did not answer" {
		t.Errorf("events = %+v", got.Send.Events)
	}
	// Events are kept once, however often the move is written again.
	change(func(*domain.Transfer) {})
	if again, _ := ps.GetTransfer(ctx, p.UserID, tr.ID); len(again.Send.Events) != 3 {
		t.Errorf("events after another write = %+v", again.Send.Events)
	}
	list, err := ps.ListTransfers(ctx, p.UserID)
	if err != nil || len(list) != 1 || list[0].Send == nil || len(list[0].Send.Steps) != 1 {
		t.Errorf("list = %+v, %v", list, err)
	}
	inboxPass(t, ps)
	notes := inbox(t, ps, p.UserID)
	if len(notes) != 1 || notes[0].Topic != domain.TopicTransferUnknown || notes[0].Severity != domain.SeverityCritical {
		t.Errorf("notifications = %+v", notes)
	}
	users, err := ps.UsersWithMovesToSend(ctx)
	if err != nil || len(users) != 1 || users[0] != p.UserID {
		t.Errorf("users with moves = %v, %v", users, err)
	}

	// A second step out of the same account cannot be claimed while this one is
	// in flight: the database holds it whatever the code does.
	second := sendTransfer(t, ps, p.UserID, from.ID, to.ID, "1")
	_, err = ps.ChangeTransfers(ctx, p.UserID, func(all []domain.Transfer) ([]domain.Transfer, error) {
		for i := range all {
			if all[i].ID == second.ID {
				all[i].Send.Steps[0].State = domain.SendSubmitting
				return []domain.Transfer{all[i]}, nil
			}
		}
		return nil, errors.New("not found")
	})
	if err == nil {
		t.Error("two steps in flight out of one account")
	}
}

// Two claims at once of one user cannot both pass a cap: the second sees what the
// first took.
func TestConcurrentClaimsSeeOneAnother(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	var transfers []domain.Transfer
	for i := range 8 {
		from := venueAccount(t, ps, p.UserID, "from"+string(rune('a'+i)))
		to := venueAccount(t, ps, p.UserID, "to"+string(rune('a'+i)))
		transfers = append(transfers, sendTransfer(t, ps, p.UserID, from.ID, to.ID, "100"))
	}
	cap := decimal.NewFromInt(250)
	var wg sync.WaitGroup
	for _, tr := range transfers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ps.ChangeTransfers(ctx, p.UserID, func(all []domain.Transfer) ([]domain.Transfer, error) {
				for i := range all {
					if all[i].ID != tr.ID {
						continue
					}
					now := time.Now().UTC()
					if moves.Usage(all, "USDT", all[i].To.AccountID, all[i].ID, now).InTransit.Add(all[i].Amount).GreaterThan(cap) {
						return nil, nil
					}
					all[i].Send.ReservedAt = &now
					all[i].Send.Steps[0].State = domain.SendSubmitting
					return []domain.Transfer{all[i]}, nil
				}
				return nil, nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	all, err := ps.ListTransfers(ctx, p.UserID)
	if err != nil {
		t.Fatal(err)
	}
	claimed := 0
	for _, tr := range all {
		if moves.InFlight(tr) {
			claimed++
		}
	}
	if claimed != 2 {
		t.Errorf("%d moves of 100 were claimed under a cap of 250", claimed)
	}
}

func TestTransferKeys(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)
	a := venueAccount(t, ps, p.UserID, "1")
	theirs := venueAccount(t, ps, other, "1") // the same account at the venue
	key := func(userID, accountID, id string) *domain.TransferKey {
		return &domain.TransferKey{ID: id, UserID: userID, AccountID: accountID, ExchangeID: "bybit", VenueUID: "1",
			Title: "t", KeyHint: "abcd", Fingerprint: "f", Sealed: []byte{1, 2, 3}, Check: domain.KeyCheck{}}
	}
	const id1, id2 = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	if err := ps.CreateTransferKey(ctx, key(p.UserID, a.ID, id1)); err != nil {
		t.Fatal(err)
	}
	for name, k := range map[string]*domain.TransferKey{
		"the account has one":          key(p.UserID, a.ID, id2),
		"another user has the account": key(other, theirs.ID, id2),
	} {
		if err := ps.CreateTransferKey(ctx, k); !errors.Is(err, store.ErrTransferKeyExists) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for userID, id := range map[string]string{p.UserID: a.ID, other: theirs.ID} {
		if shared, err := ps.AccountShared(ctx, userID, id); err != nil || !shared {
			t.Error("an account two users have is not told as shared", shared, err)
		}
	}
	alone := venueAccount(t, ps, p.UserID, "2")
	if shared, err := ps.AccountShared(ctx, p.UserID, alone.ID); err != nil || shared {
		t.Error("an account of one user is told as shared", shared, err)
	}
	keys, err := ps.ListTransferKeys(ctx, p.UserID)
	if err != nil || len(keys) != 1 || keys[0].ID != id1 || string(keys[0].Sealed) != "\x01\x02\x03" || keys[0].KeyHint != "abcd" || keys[0].Fingerprint != "f" {
		t.Errorf("keys = %+v, %v", keys, err)
	}
	if ok, err := ps.DeleteTransferKey(ctx, other, id1); ok || err != nil {
		t.Error("another user deleted the key", ok, err)
	}
	if ok, err := ps.DeleteTransferKey(ctx, p.UserID, id1); !ok || err != nil {
		t.Error(ok, err)
	}
}

func TestLimitsPauseAndWalletManager(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	l := domain.TransferLimits{Coin: "USDT", PerTransfer: decimal.NewFromInt(1), PerDay: decimal.NewFromInt(2),
		PerDestinationPerDay: decimal.NewFromInt(3), InTransit: decimal.NewFromInt(4), UpdatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if err := ps.SetTransferLimits(ctx, p.UserID, l); err != nil {
		t.Fatal(err)
	}
	l.PerDay = decimal.NewFromInt(9)
	if err := ps.SetTransferLimits(ctx, p.UserID, l); err != nil {
		t.Fatal(err)
	}
	got, err := ps.ListTransferLimits(ctx, p.UserID)
	if err != nil || len(got) != 1 || got[0].PerDay.String() != "9" || got[0].PerTransfer.String() != "1" {
		t.Errorf("limits = %+v, %v", got, err)
	}
	if ok, err := ps.DeleteTransferLimits(ctx, p.UserID, "USDT"); !ok || err != nil {
		t.Error(ok, err)
	}
	if at, err := ps.TransferPause(ctx, p.UserID); err != nil || at != nil {
		t.Error(at, err)
	}
	if err := ps.PauseTransfers(ctx, p.UserID); err != nil {
		t.Fatal(err)
	}
	first, _ := ps.TransferPause(ctx, p.UserID)
	if err := ps.PauseTransfers(ctx, p.UserID); err != nil {
		t.Fatal(err)
	}
	if again, _ := ps.TransferPause(ctx, p.UserID); first == nil || again == nil || !again.Equal(*first) {
		t.Error("pausing again changed the time", first, again)
	}
	if err := ps.ResumeTransfers(ctx, p.UserID); err != nil {
		t.Fatal(err)
	}
	if at, _ := ps.TransferPause(ctx, p.UserID); at != nil {
		t.Error("still paused")
	}
	if s, at, err := ps.WalletManager(ctx); err != nil || s != nil || !at.IsZero() {
		t.Error(string(s), at, err)
	}
	for _, settings := range []string{`{"mode":"off"}`, `{"mode":"live"}`} {
		if err := ps.SaveWalletManager(ctx, []byte(settings)); err != nil {
			t.Fatal(err)
		}
	}
	if s, at, err := ps.WalletManager(ctx); err != nil || string(s) != `{"mode": "live"}` && string(s) != `{"mode":"live"}` || at.IsZero() {
		t.Error(string(s), at, err)
	}
}

func TestAccountsBusy(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	long, short := venueAccount(t, ps, p.UserID, "l"), venueAccount(t, ps, p.UserID, "s")
	creds, err := ps.ListExchangeCredentialsByUserID(ctx, p.UserID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range creds {
		account := long
		if c.ID == p.ShortCredentialID {
			account = short
		}
		if ok, err := ps.SetCredentialCheck(ctx, c, account.ID, domain.KeyCheck{}); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	accounts, err := ps.CredentialAccounts(ctx, p.UserID)
	if err != nil || accounts[p.LongCredentialID] != long.ID || accounts[p.ShortCredentialID] != short.ID {
		t.Fatal(accounts, err)
	}
	// The fixture's position is opening.
	busy, err := ps.AccountsBusy(ctx, p.UserID)
	if err != nil || busy[long.ID] == "" || busy[short.ID] == "" {
		t.Errorf("an opening position: %v, %v", busy, err)
	}
	p.Status = domain.PositionStatusOpen
	if err := ps.UpdatePosition(ctx, p); err != nil {
		t.Fatal(err)
	}
	if busy, err := ps.AccountsBusy(ctx, p.UserID); err != nil || len(busy) != 0 {
		t.Errorf("an open position: %v, %v", busy, err)
	}
	if busy, err := ps.AccountsBusy(ctx, otherUser(t, ps)); err != nil || len(busy) != 0 {
		t.Errorf("another user: %v, %v", busy, err)
	}
}
