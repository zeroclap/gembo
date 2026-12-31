// Package accounttest holds what the tests of the venues' account readers share
// (issue #374).
package accounttest

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// flag writes a permission: yes, no, or not stated.
func flag(b *bool) string {
	switch {
	case b == nil:
		return "?"
	case *b:
		return "yes"
	}
	return "no"
}

// Key is what InspectKey found, on one line.
func Key(k domain.KeyInfo) string {
	expires := "none"
	if k.ExpiresAt != nil {
		expires = k.ExpiresAt.UTC().Format(time.DateOnly)
	}
	return fmt.Sprintf("%s %s parent=%s read=%s trade=%s wallets=%s accounts=%s withdraw=%s ip=%s expires=%s",
		k.AccountUID, k.Kind, k.ParentUID, flag(k.Read), flag(k.Trade), flag(k.MoveWallets), flag(k.MoveAccounts),
		flag(k.Withdraw), flag(k.IPRestricted), expires)
}

// Wallets is each wallet on a line: its name, then coin=total/free, or its
// problem.
func Wallets(wallets []domain.Wallet) string {
	var out []string
	for _, w := range wallets {
		line := w.Name + ":"
		if w.Problem != "" {
			line += " problem"
		}
		for _, a := range w.Amounts {
			free := "?"
			if a.Free.Valid {
				free = a.Free.Decimal.String()
			}
			line += " " + a.Coin + "=" + a.Total.String() + "/" + free
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// Movements is each movement on a line, sorted.
func Movements(movements []domain.Movement) string {
	var out []string
	for _, m := range movements {
		fee := "?"
		if m.Fee.Valid {
			fee = m.Fee.Decimal.String()
		}
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s %s %s %s [%s>%s] fee=%s %s %s", m.Kind, m.VenueID, m.Amount, m.Coin,
			m.FromWallet, m.ToWallet, fee, m.Status, m.Chain)))
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// Read reads the movements of a kind of the last days.
func Read(t testing.TB, r base.AccountReader, kind domain.MovementKind, uid string, days int) string {
	t.Helper()
	now := time.Now()
	got, err := r.Movements(context.Background(), base.MovementQuery{
		Kind: kind, Since: now.Add(-time.Duration(days) * 24 * time.Hour), Until: now, AccountUID: uid,
	})
	if err != nil {
		t.Fatalf("%s movements: %v", kind, err)
	}
	for _, m := range got {
		if len(m.Raw) == 0 || time.Since(m.At) > time.Duration(days)*24*time.Hour {
			t.Errorf("%s %s: raw %q at %s", kind, m.VenueID, m.Raw, m.At)
		}
	}
	return Movements(got)
}

// Equal compares two texts line by line.
func Equal(t testing.TB, what, got, want string) {
	t.Helper()
	var lines []string
	for _, l := range strings.Split(want, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if want = strings.Join(lines, "\n"); got != want {
		t.Errorf("%s:\n%s\nwant:\n%s", what, got, want)
	}
}
