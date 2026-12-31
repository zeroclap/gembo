package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/security"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// These need PostgreSQL (GEMBO_TEST_DATABASE_URL). They are of issue #374.

func saveAccount(t *testing.T, ps *pgstore.Store, a domain.VenueAccount) *domain.VenueAccount {
	t.Helper()
	got, err := ps.SaveVenueAccount(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestVenueAccounts(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	stated := domain.VenueAccount{UserID: p.UserID, ExchangeID: "bybit", VenueUID: "77", Kind: domain.VenueAccountSub,
		KindSource: domain.FactFromVenue, ParentUID: "70", ParentSource: domain.FactFromVenue}
	a := saveAccount(t, ps, stated)
	// The same account again, and this time the venue says less.
	again := saveAccount(t, ps, domain.VenueAccount{UserID: p.UserID, ExchangeID: "bybit", VenueUID: "77"})
	if again.ID != a.ID || again.Kind != domain.VenueAccountSub || again.ParentUID != "70" || again.ParentSource != domain.FactFromVenue {
		t.Errorf("saved again = %+v, want %+v", again, a)
	}
	// Another user's account of the same number is another account.
	other := otherUser(t, ps)
	stated.UserID = other
	if b := saveAccount(t, ps, stated); b.ID == a.ID {
		t.Error("two users share an account")
	}
	if got, err := ps.GetVenueAccount(ctx, other, a.ID); err != nil || got != nil {
		t.Errorf("another user reads it: %+v, %v", got, err)
	}
	if got, err := ps.GetVenueAccount(ctx, p.UserID, "not-an-id"); err != nil || got != nil {
		t.Errorf("no such account: %+v, %v", got, err)
	}

	a.Label = "main"
	theirs := *a
	theirs.UserID = other
	if ok, err := ps.DescribeVenueAccount(ctx, theirs); ok || err != nil {
		t.Errorf("another user described it: %v, %v", ok, err)
	}
	if ok, err := ps.DescribeVenueAccount(ctx, *a); !ok || err != nil {
		t.Errorf("describe: %v, %v", ok, err)
	}
	if list, err := ps.ListVenueAccounts(ctx, p.UserID); err != nil || len(list) != 1 || list[0].Label != "main" {
		t.Errorf("list = %+v, %v", list, err)
	}
}

// A check of a key that was replaced meanwhile says nothing of the new one.
func TestACheckOfAnOldKeyIsNotKept(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	read := func() domain.ExchangeCredential {
		c, err := ps.GetExchangeCredentialByID(ctx, p.UserID, p.LongCredentialID)
		if err != nil || c == nil {
			t.Fatalf("%v, %v", c, err)
		}
		return *c
	}
	before := read()
	if before.Check != nil || before.VenueAccountID != "" {
		t.Fatalf("a credential nobody checked has %+v", before)
	}
	a := saveAccount(t, ps, domain.VenueAccount{UserID: p.UserID, ExchangeID: before.ExchangeID, VenueUID: "77"})
	yes := true
	check := domain.KeyCheck{Status: domain.KeyCheckOK, CheckedAt: time.Now().UTC().Truncate(time.Second), Trade: &yes, Permissions: []string{"p"}, Warnings: []string{}}
	if ok, err := ps.SetCredentialCheck(ctx, before, a.ID, check); !ok || err != nil {
		t.Fatalf("set: %v, %v", ok, err)
	}
	got := read()
	if got.VenueAccountID != a.ID || got.Check == nil || got.Check.Trade == nil || !*got.Check.Trade || got.Check.Withdraw != nil || !got.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("after the check: %+v, %+v", got, got.Check)
	}
	// A failed check leaves the account it is known to be of.
	if ok, err := ps.SetCredentialCheck(ctx, got, "", domain.KeyCheck{Status: domain.KeyCheckFailed}); !ok || err != nil || read().VenueAccountID != a.ID {
		t.Errorf("after a failed check: %v, %v, account %q", ok, err, read().VenueAccountID)
	}

	changed := read()
	changed.APISecret, changed.Check = "another", nil
	if ok, err := ps.UpdateExchangeCredential(ctx, &changed); !ok || err != nil {
		t.Fatal(err)
	}
	if ok, err := ps.SetCredentialCheck(ctx, got, a.ID, check); ok || err != nil {
		t.Errorf("a check of the old key was kept: %v, %v", ok, err)
	}
	if has, err := ps.CredentialHasPositions(ctx, p.UserID, got.ID); !has || err != nil {
		t.Errorf("has positions: %v, %v", has, err)
	}
	if has, err := ps.CredentialHasPositions(ctx, otherUser(t, ps), got.ID); has || err != nil {
		t.Errorf("another user's: %v, %v", has, err)
	}
}

func TestVenueAccountKeys(t *testing.T) {
	ps, p, url := ordersFixtureAt(t)
	cipher, err := security.NewCredentialCipherFromBase64(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	ps.WithCredentialCipher(cipher)
	ctx := context.Background()
	a := saveAccount(t, ps, domain.VenueAccount{UserID: p.UserID, ExchangeID: "okx", VenueUID: "77"})
	k := domain.VenueAccountKey{UserID: p.UserID, AccountID: a.ID, Title: "read", APIKey: "plain-key", APISecret: "plain-secret", Passphrase: "plain-pass"}
	if err := ps.CreateVenueAccountKey(ctx, &k); err != nil {
		t.Fatal(err)
	}
	other := otherUser(t, ps)
	theirs := k
	theirs.UserID = other
	if err := ps.CreateVenueAccountKey(ctx, &theirs); err == nil {
		t.Error("a user stored a key for another's account")
	}
	for _, user := range []string{p.UserID, ""} {
		got, err := ps.ListVenueAccountKeys(ctx, user)
		if err != nil || len(got) != 1 || got[0].APIKey != "plain-key" || got[0].Passphrase != "plain-pass" || got[0].ExchangeID != "okx" {
			t.Errorf("keys of %q = %+v, %v", user, got, err)
		}
	}
	_, conn := migrationDatabase(t, url)
	var stored string
	if err := conn.QueryRow(ctx, `SELECT api_key || api_secret || passphrase FROM venue_account_keys`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "plain") {
		t.Error("a read key is stored in the clear")
	}
	// The credentials that trading processes read do not hold it.
	creds, err := ps.ListExchangeCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range creds {
		if c.APIKey == "plain-key" {
			t.Error("a read key is among the trading credentials")
		}
	}
	before, err := ps.CountUnencryptedExchangeCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE venue_account_keys SET api_key = 'in the clear'`); err != nil {
		t.Fatal(err)
	}
	if n, err := ps.CountUnencryptedExchangeCredentials(ctx); err != nil || n != before+1 {
		t.Errorf("unencrypted = %d, %v; want one more than %d", n, err, before)
	}
	if ok, err := ps.DeleteVenueAccountKey(ctx, other, k.ID); ok || err != nil {
		t.Errorf("another user deleted it: %v, %v", ok, err)
	}
	if ok, err := ps.DeleteVenueAccountKey(ctx, p.UserID, k.ID); !ok || err != nil {
		t.Errorf("delete: %v, %v", ok, err)
	}
}

func TestMovements(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	a := saveAccount(t, ps, domain.VenueAccount{UserID: p.UserID, ExchangeID: "bybit", VenueUID: "77"})
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	m := domain.Movement{UserID: p.UserID, AccountID: a.ID, Kind: domain.MovementWithdrawal, VenueID: "w1", Coin: "USDT", Amount: decimal.RequireFromString("5.5"),
		Status: domain.MovementPending, At: at, Raw: json.RawMessage(`{"a":1}`)}
	dep := m
	dep.Kind, dep.VenueID, dep.Coin, dep.At = domain.MovementDeposit, "w1", "USDC", at.Add(time.Hour) // the venue's id is of its kind
	save := func(ms ...domain.Movement) {
		t.Helper()
		if err := ps.SaveMovements(ctx, ms); err != nil {
			t.Fatal(err)
		}
	}
	save(m, dep)
	m.Status, m.TxID, m.Fee, m.FeeCoin = domain.MovementDone, "0xabc", decimal.NewNullDecimal(decimal.NewFromInt(1)), "USDT"
	save(m)
	m.TxID, m.Fee = "", decimal.NullDecimal{}
	save(m) // a venue that no longer states them takes nothing away

	list := func(f domain.MovementFilter) string {
		t.Helper()
		got, err := ps.ListMovements(ctx, p.UserID, f)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range got {
			out = append(out, fmt.Sprintf("%s %s %s %s %s", m.Kind, m.Amount, m.Status, m.TxID, m.Fee.Decimal))
		}
		return strings.Join(out, "|")
	}
	both := "deposit 5.5 pending  0|withdrawal 5.5 done 0xabc 1"
	for want, f := range map[string]domain.MovementFilter{
		both:                          {AccountID: a.ID},
		"deposit 5.5 pending  0":      {Limit: 1},
		"withdrawal 5.5 done 0xabc 1": {Kind: domain.MovementWithdrawal, Coin: "USDT", From: at, To: at.Add(time.Hour)},
		"":                            {From: at.Add(2 * time.Hour)},
	} {
		if got := list(f); got != want {
			t.Errorf("%+v = %q, want %q", f, got, want)
		}
	}
	if got, err := ps.ListMovements(ctx, otherUser(t, ps), domain.MovementFilter{}); err != nil || len(got) != 0 {
		t.Errorf("another user reads %+v, %v", got, err)
	}
}

// What a user says a movement was for is theirs, and reading the movement again
// leaves it.
func TestAMovementsPurpose(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	a := saveAccount(t, ps, domain.VenueAccount{UserID: p.UserID, ExchangeID: "bybit", VenueUID: "77"})
	m := domain.Movement{UserID: p.UserID, AccountID: a.ID, Kind: domain.MovementWithdrawal, VenueID: "w1", Coin: "USDT",
		Amount: decimal.NewFromInt(5), Status: domain.MovementPending, At: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	if err := ps.SaveMovements(ctx, []domain.Movement{m}); err != nil {
		t.Fatal(err)
	}
	listed, err := ps.ListMovements(ctx, p.UserID, domain.MovementFilter{})
	if err != nil || len(listed) != 1 || listed[0].Purpose != "" {
		t.Fatalf("listed = %+v, %v", listed, err)
	}
	id := listed[0].ID
	get := func() *domain.Movement {
		t.Helper()
		got, err := ps.GetMovement(ctx, p.UserID, id)
		if err != nil || got == nil {
			t.Fatalf("get = %+v, %v", got, err)
		}
		return got
	}
	set := func(userID, purpose string) {
		t.Helper()
		if err := ps.SetMovementPurpose(ctx, userID, []string{id, "not-an-id"}, purpose); err != nil {
			t.Fatal(err)
		}
	}

	set(p.UserID, "margin for the hedge")
	m.Status = domain.MovementDone
	if err := ps.SaveMovements(ctx, []domain.Movement{m}); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.Purpose != "margin for the hedge" || got.Status != domain.MovementDone || got.ExchangeID != "bybit" {
		t.Errorf("after another read = %+v", got)
	}

	other := otherUser(t, ps)
	set(other, "theirs")
	if got := get(); got.Purpose != "margin for the hedge" {
		t.Errorf("another user set it: %+v", got)
	}
	for _, c := range []struct{ user, id string }{{other, id}, {p.UserID, "not-an-id"}, {p.UserID, a.ID}} {
		if got, err := ps.GetMovement(ctx, c.user, c.id); err != nil || got != nil {
			t.Errorf("get %v = %+v, %v", c, got, err)
		}
	}
	set(p.UserID, "")
	if got := get(); got.Purpose != "" {
		t.Errorf("cleared = %+v", got)
	}
}

// Spans that meet are one; two mean that something between them was not read.
func TestMovementSpans(t *testing.T) {
	ps, p := ordersFixture(t)
	ctx := context.Background()
	a := saveAccount(t, ps, domain.VenueAccount{UserID: p.UserID, ExchangeID: "bybit", VenueUID: "77"})
	day := func(n int) time.Time { return time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC) }
	add := func(kind domain.MovementKind, from, to int) {
		t.Helper()
		if err := ps.AddMovementSpan(ctx, domain.MovementSpan{AccountID: a.ID, Kind: kind, From: day(from), To: day(to)}); err != nil {
			t.Fatal(err)
		}
	}
	show := func() string {
		t.Helper()
		got, err := ps.ListMovementSpans(ctx, p.UserID)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range got {
			out = append(out, fmt.Sprintf("%s %d-%d", s.Kind, s.From.Day(), s.To.Day()))
		}
		return strings.Join(out, ", ")
	}
	add(domain.MovementDeposit, 1, 5)
	add(domain.MovementDeposit, 4, 8)
	add(domain.MovementDeposit, 12, 15)
	add(domain.MovementWallet, 1, 20)
	if got := show(); got != "deposit 1-8, deposit 12-15, wallet 1-20" {
		t.Errorf("spans = %s", got)
	}
	add(domain.MovementDeposit, 8, 12)
	add(domain.MovementDeposit, 2, 3)
	if got := show(); got != "deposit 1-15, wallet 1-20" {
		t.Errorf("spans = %s", got)
	}
	if got, err := ps.ListMovementSpans(ctx, otherUser(t, ps)); err != nil || len(got) != 0 {
		t.Errorf("another user reads %+v, %v", got, err)
	}
}

// Down and up again, with rows in every table, leaves the credentials.
func TestTheVenueAccountsMigration(t *testing.T) {
	ps, p, url := ordersFixtureAt(t)
	ctx := context.Background()
	c, err := ps.GetExchangeCredentialByID(ctx, p.UserID, p.LongCredentialID)
	if err != nil {
		t.Fatal(err)
	}
	a := saveAccount(t, ps, domain.VenueAccount{UserID: p.UserID, ExchangeID: c.ExchangeID, VenueUID: "77"})
	if _, err := ps.SetCredentialCheck(ctx, *c, a.ID, domain.KeyCheck{Status: domain.KeyCheckOK}); err != nil {
		t.Fatal(err)
	}
	_, conn := migrationDatabase(t, url)
	// 042 refers to the accounts, so it goes first and comes back after.
	for _, file := range []string{"042_moves.down.sql", "037_venue_accounts.down.sql", "037_venue_accounts.up.sql", "042_moves.up.sql"} {
		sql, err := os.ReadFile("migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	got, err := ps.GetExchangeCredentialByID(ctx, p.UserID, c.ID)
	if err != nil || got == nil || got.APIKey != c.APIKey || got.VenueAccountID != "" {
		t.Errorf("credential after = %+v, %v", got, err)
	}
}
