package postgres_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #382.

func TestTransfers(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)
	at := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	add := func(user string, status domain.TransferStatus, after time.Duration) domain.Transfer {
		t.Helper()
		stored, err := ps.ChangeTransfers(ctx, user, func([]domain.Transfer) ([]domain.Transfer, error) {
			return []domain.Transfer{{
				Coin: "USDT", Amount: decimal.RequireFromString("500.5"), Status: status, Origin: domain.OriginPlanned,
				PlannedFee: decimal.NewNullDecimal(decimal.NewFromInt(1)), Purpose: "margin", CreatedAt: at.Add(after), UpdatedAt: at.Add(after),
				Steps: []domain.TransferStep{{N: 1, Kind: domain.TransferStepChain, Followed: true, MovementIDs: []string{"m1"}}},
			}}, nil
		})
		if err != nil || len(stored) != 1 || stored[0].ID == "" || stored[0].UserID != user {
			t.Fatalf("stored = %+v, %v", stored, err)
		}
		return stored[0]
	}
	old := add(p.UserID, domain.TransferCredited, 0)
	newer := add(p.UserID, domain.TransferWaiting, time.Minute)
	theirs := add(other, domain.TransferSent, 0)

	list, err := ps.ListTransfers(ctx, p.UserID)
	if err != nil || len(list) != 2 || list[0].ID != newer.ID || list[1].ID != old.ID {
		t.Fatalf("list = %+v, %v", list, err)
	}
	got := list[0]
	if got.UserID != p.UserID || got.Amount.String() != "500.5" || got.PlannedFee.Decimal.String() != "1" || !got.CreatedAt.Equal(at.Add(time.Minute)) ||
		len(got.Steps) != 1 || got.Steps[0].MovementIDs[0] != "m1" || got.Purpose != "margin" {
		t.Errorf("read back = %+v", got)
	}
	// Another user's is not read, and cannot be written over.
	for _, id := range []string{theirs.ID, "not-an-id"} {
		if got, err := ps.GetTransfer(ctx, p.UserID, id); err != nil || got != nil {
			t.Errorf("get %s = %+v, %v", id, got, err)
		}
	}
	stolen := theirs
	stolen.Status = domain.TransferCancelled
	if _, err := ps.ChangeTransfers(ctx, p.UserID, func([]domain.Transfer) ([]domain.Transfer, error) {
		return []domain.Transfer{stolen}, nil
	}); err == nil {
		t.Error("another user's transfer was written over")
	}
	if got, _ := ps.GetTransfer(ctx, other, theirs.ID); got == nil || got.Status != domain.TransferSent {
		t.Errorf("theirs = %+v", got)
	}

	// A change that is refused writes nothing and says why.
	no := errors.New("no")
	if _, err := ps.ChangeTransfers(ctx, p.UserID, func(all []domain.Transfer) ([]domain.Transfer, error) {
		if len(all) != 2 {
			t.Errorf("change is given %d transfers", len(all))
		}
		return nil, no
	}); err != no {
		t.Errorf("refused = %v", err)
	}

	users, err := ps.UsersWithOpenTransfers(ctx)
	if err != nil || len(users) != 2 {
		t.Errorf("users = %v, %v", users, err)
	}
	newer.Status = domain.TransferCredited
	if _, err := ps.ChangeTransfers(ctx, p.UserID, func([]domain.Transfer) ([]domain.Transfer, error) {
		return []domain.Transfer{newer}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if users, err := ps.UsersWithOpenTransfers(ctx); err != nil || len(users) != 1 || users[0] != other {
		t.Errorf("users = %v, %v", users, err)
	}
	if list, _ := ps.ListTransfers(ctx, p.UserID); len(list) != 2 || list[0].Status != domain.TransferCredited {
		t.Errorf("after = %+v", list)
	}
}

// Two changes of one user's transfers do not run at once, so that a record
// cannot be given to two of them.
func TestChangesOfTransfersTakeTurns(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := ps.ChangeTransfers(ctx, p.UserID, func(all []domain.Transfer) ([]domain.Transfer, error) {
				if len(all) > 0 {
					return nil, nil // one is there already
				}
				time.Sleep(10 * time.Millisecond)
				return []domain.Transfer{{Status: domain.TransferWaiting, CreatedAt: time.Now(), UpdatedAt: time.Now()}}, nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if list, err := ps.ListTransfers(ctx, p.UserID); err != nil || len(list) != 1 {
		t.Errorf("transfers = %d, %v", len(list), err)
	}
}

func TestRebalanceSettings(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	other := otherUser(t, ps)
	set := domain.RebalanceSettings{UserID: p.UserID, Coin: "USDT", UpdatedAt: time.Now().UTC(),
		Targets:  map[string]decimal.Decimal{"binance": decimal.NewFromInt(60), "bybit": decimal.NewFromInt(40)},
		DriftPct: decimal.NewFromInt(10), BufferAmount: decimal.RequireFromString("20.5")}
	if err := ps.SetRebalanceSettings(ctx, set); err != nil {
		t.Fatal(err)
	}
	set.DriftPct = decimal.NewFromInt(5)
	if err := ps.SetRebalanceSettings(ctx, set); err != nil {
		t.Fatal(err)
	}
	got, err := ps.ListRebalanceSettings(ctx, p.UserID)
	if err != nil || len(got) != 1 || got[0].UserID != p.UserID || got[0].DriftPct.String() != "5" || got[0].BufferAmount.String() != "20.5" ||
		got[0].Targets["binance"].String() != "60" {
		t.Fatalf("settings = %+v, %v", got, err)
	}
	if got, err := ps.ListRebalanceSettings(ctx, other); err != nil || len(got) != 0 {
		t.Errorf("theirs = %+v, %v", got, err)
	}
	if found, err := ps.DeleteRebalanceSettings(ctx, other, "USDT"); err != nil || found {
		t.Errorf("another user removed them: %v, %v", found, err)
	}
	if found, err := ps.DeleteRebalanceSettings(ctx, p.UserID, "USDT"); err != nil || !found {
		t.Errorf("remove = %v, %v", found, err)
	}
}

// The migration adds tables only, and can be taken back and made again.
func TestTheTransfersMigration(t *testing.T) {
	ps, p, url := ordersFixtureAt(t)
	ctx := context.Background()
	_, conn := migrationDatabase(t, url)
	// 042 refers to the table, so it goes first and comes back after.
	for _, file := range []string{"042_moves.down.sql", "041_transfers.down.sql", "041_transfers.up.sql", "042_moves.up.sql"} {
		sql, err := os.ReadFile("migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	if list, err := ps.ListTransfers(ctx, p.UserID); err != nil || len(list) != 0 {
		t.Errorf("list after = %+v, %v", list, err)
	}
}
