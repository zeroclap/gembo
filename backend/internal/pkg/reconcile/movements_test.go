package reconcile_test

import (
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/reconcile"
)

func into(id, amount string, at time.Time) domain.Movement {
	return domain.Movement{ID: "m-" + id, VenueID: id, Kind: domain.MovementWallet, Coin: "USDT", Amount: dec(amount),
		FromWallet: domain.WalletFunding, ToWallet: domain.WalletTrading, Status: domain.MovementDone, At: at}
}

func outOf(id, amount string, at time.Time) domain.Movement {
	m := into(id, amount, at)
	m.FromWallet, m.ToWallet = m.ToWallet, m.FromWallet
	return m
}

// A transfer the venue lists is moved and not unowned, and the verdict is the
// same with and without the list.
func TestAMovementExplainsALedgerRow(t *testing.T) {
	at := t0.Add(10 * time.Minute)
	row := func(venue, key, typ, change string) domain.LedgerEntry {
		return domain.LedgerEntry{CredentialID: longCred, ExchangeID: venue, Key: key, Type: typ, Currency: "USDT", Change: dec(change), At: at}
	}
	failed, usdc := into("x", "100", at), into("x", "100", at)
	failed.Status, usdc.Coin = domain.MovementFailed, "USDC"
	between := into("x", "100", at)
	between.ToWallet = domain.WalletSpot
	symbol := row("bybit", "t1", "TRANSFER_IN", "100")
	symbol.Symbol = "BTC/USDT:USDT"
	for name, c := range map[string]struct {
		rows      []domain.LedgerEntry
		movements []domain.Movement
		moved     string
	}{
		"by amount and time":      {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100")}, []domain.Movement{into("x", "100", at.Add(-time.Minute))}, "100"},
		"going out":               {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_OUT", "-100")}, []domain.Movement{outOf("x", "100", at)}, "-100"},
		"by the venue's id":       {[]domain.LedgerEntry{row("binance", "77:TRANSFER:0", "TRANSFER", "100")}, []domain.Movement{into("77", "100", at.Add(-time.Hour))}, "100"},
		"an id that begins alike": {[]domain.LedgerEntry{row("binance", "771:TRANSFER:0", "TRANSFER", "100")}, []domain.Movement{into("77", "100", at.Add(-time.Hour))}, "0"},
		"the wrong way":           {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100")}, []domain.Movement{outOf("x", "100", at)}, "0"},
		"another amount":          {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100")}, []domain.Movement{into("x", "99", at)}, "0"},
		"another coin":            {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100")}, []domain.Movement{usdc}, "0"},
		"too far apart":           {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100")}, []domain.Movement{into("x", "100", at.Add(3*time.Minute))}, "0"},
		"one that failed":         {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100")}, []domain.Movement{failed}, "0"},
		"not of this wallet":      {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100")}, []domain.Movement{between}, "0"},
		"not a transfer":          {[]domain.LedgerEntry{row("bybit", "t1", "BONUS", "100")}, []domain.Movement{into("x", "100", at)}, "0"},
		"a row of a market":       {[]domain.LedgerEntry{symbol}, []domain.Movement{into("x", "100", at)}, "0"},
		"one movement, two rows": {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100"), row("bybit", "t2", "TRANSFER_IN", "100")},
			[]domain.Movement{into("x", "100", at)}, "100"},
		"two of each": {[]domain.LedgerEntry{row("bybit", "t1", "TRANSFER_IN", "100"), row("bybit", "t2", "TRANSFER_IN", "100")},
			[]domain.Movement{into("x", "100", at), into("y", "100", at)}, "200"},
	} {
		t.Run(name, func(t *testing.T) {
			in := reconcile.AccountInput{
				CredentialID: longCred, ExchangeID: "bybit", Currency: "USDT",
				From: snapshot(longCred, "bybit", t0.Add(-time.Hour), "5000", 0), To: snapshot(longCred, "bybit", t0.Add(2*time.Hour), "5102.7877", 0),
				Inputs: []reconcile.Input{withEntries(position("p1"))}, Unowned: c.rows, Coverage: fullCoverage(),
			}
			without := reconcile.Account(in)
			in.Movements = c.movements
			with := reconcile.Account(in)
			if !with.Moved.Equal(dec(c.moved)) {
				t.Errorf("moved = %s, want %s", with.Moved, c.moved)
			}
			if len(with.MovedEntries)+len(with.UnownedEntries) != len(c.rows) {
				t.Errorf("%d moved and %d unowned rows of %d", len(with.MovedEntries), len(with.UnownedEntries), len(c.rows))
			}
			for _, e := range with.MovedEntries {
				if e.MovementID == "" || e.Kind != domain.MovementWallet {
					t.Errorf("a moved row does not name its movement: %+v", e)
				}
			}
			if !with.Moved.Add(with.Unowned).Equal(without.Unowned) || !with.Unexplained.Equal(without.Unexplained) || with.Status != without.Status ||
				!with.PositionNet.Equal(without.PositionNet) || !with.Tolerance.Equal(without.Tolerance) {
				t.Errorf("the movements changed the verdict:\n%+v\n%+v", without, with)
			}
		})
	}
}
