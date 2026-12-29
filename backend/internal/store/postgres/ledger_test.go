package postgres_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/startuptest"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// Needs PostgreSQL (GEMBO_TEST_DATABASE_URL).
func TestLedgerAndEquity(t *testing.T) {
	ctx := context.Background()
	ps, err := pgstore.New(ctx, startuptest.Database(t))
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	if err := ps.RunMigrations(); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dec := decimal.RequireFromString
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	user := &domain.User{Email: "ledger@example.test", PasswordHash: "unused"}
	must(ps.CreateUser(ctx, user))
	other := &domain.User{Email: "ledger-other@example.test", PasswordHash: "unused"}
	must(ps.CreateUser(ctx, other))
	credential := func(owner, venue string) string {
		t.Helper()
		c := &domain.ExchangeCredential{
			UserID: owner, ExchangeID: venue, Title: venue,
			APIKey: "test-key", APISecret: "test-secret",
		}
		must(ps.CreateExchangeCredential(ctx, c))
		return c.ID
	}
	bybit, okx := credential(user.ID, "bybit"), credential(user.ID, "okx")
	idle := credential(user.ID, "binance")
	otherBybit := credential(other.ID, "bybit")

	entry := func(owner, cred, venue, key string, at time.Time, change string) domain.LedgerEntry {
		return domain.LedgerEntry{
			UserID: owner, CredentialID: cred, ExchangeID: venue, Key: key, Type: "TRADE",
			Symbol: "BTC/USDT:USDT", Currency: "USDT",
			Change: dec(change), PricePnL: dec("0"), Funding: dec("0"), Fee: dec(change),
			OrderID: "order-1", TradeID: "trade-" + key, At: at, Raw: json.RawMessage(`{"k":"` + key + `"}`),
		}
	}

	t.Run("a row is stored once per account", func(t *testing.T) {
		first := entry(user.ID, bybit, "bybit", "k1", at, "-0.05")
		must(ps.SaveLedgerEntries(ctx, []domain.LedgerEntry{first, entry(user.ID, okx, "okx", "k1", at, "-0.07")}))
		changed := first
		changed.Change, changed.Fee = dec("-9"), dec("-9")
		must(ps.SaveLedgerEntries(ctx, []domain.LedgerEntry{changed, entry(user.ID, bybit, "bybit", "k2", at.Add(time.Minute), "0.02")}))

		got, err := ps.ListLedgerEntries(ctx, user.ID, []string{bybit}, at.Add(-time.Hour), at.Add(time.Hour))
		must(err)
		if len(got) != 2 || got[0].Key != "k1" || got[1].Key != "k2" {
			t.Fatalf("rows = %+v, want k1 then k2", got)
		}
		if !got[0].Change.Equal(dec("-0.05")) {
			t.Errorf("a row seen again was overwritten: change = %s", got[0].Change)
		}
		if got[0].TradeID != "trade-k1" || got[0].Symbol != "BTC/USDT:USDT" || got[0].OrderID != "order-1" ||
			!got[0].At.Equal(at) || string(got[0].Raw) != `{"k": "k1"}` {
			t.Errorf("row = %+v raw %s", got[0], got[0].Raw)
		}
	})

	t.Run("rows are listed by span, credential and user", func(t *testing.T) {
		all, err := ps.ListLedgerEntries(ctx, user.ID, nil, at.Add(-time.Hour), at.Add(time.Hour))
		must(err)
		if len(all) != 3 {
			t.Fatalf("every credential: %d rows, want 3", len(all))
		}
		// The end of a span is not in it, the start is.
		got, err := ps.ListLedgerEntries(ctx, user.ID, nil, at, at.Add(time.Minute))
		must(err)
		if len(got) != 2 {
			t.Errorf("from %s to %s: %d rows, want the two at %s", at, at.Add(time.Minute), len(got), at)
		}
		got, err = ps.ListLedgerEntries(ctx, user.ID, []string{okx}, at.Add(-time.Hour), at.Add(time.Hour))
		must(err)
		if len(got) != 1 || got[0].ExchangeID != "okx" {
			t.Errorf("okx only: %+v", got)
		}
		must(ps.SaveLedgerEntries(ctx, []domain.LedgerEntry{entry(other.ID, otherBybit, "bybit", "k1", at, "-1")}))
		got, err = ps.ListLedgerEntries(ctx, user.ID, nil, at.Add(-time.Hour), at.Add(time.Hour))
		must(err)
		if len(got) != 3 {
			t.Errorf("another user's row leaked: %d rows", len(got))
		}
	})

	t.Run("coverage joins what touches it and replaces what leaves a gap", func(t *testing.T) {
		span := func(from, to time.Time) domain.LedgerCoverage {
			return domain.LedgerCoverage{UserID: user.ID, CredentialID: bybit, ExchangeID: "bybit", From: from, To: to}
		}
		get := func() domain.LedgerCoverage {
			t.Helper()
			all, err := ps.ListLedgerCoverage(ctx, user.ID)
			must(err)
			for _, c := range all {
				if c.CredentialID == bybit {
					return c
				}
			}
			t.Fatal("no coverage stored")
			return domain.LedgerCoverage{}
		}
		day := 24 * time.Hour
		d0 := at.Add(-10 * day)

		must(ps.ExtendLedgerCoverage(ctx, span(d0, d0.Add(day))))
		if c := get(); !c.From.Equal(d0) || !c.To.Equal(d0.Add(day)) {
			t.Fatalf("first span = %s to %s", c.From, c.To)
		}
		// Overlapping: joined.
		must(ps.ExtendLedgerCoverage(ctx, span(d0.Add(12*time.Hour), d0.Add(2*day))))
		if c := get(); !c.From.Equal(d0) || !c.To.Equal(d0.Add(2*day)) {
			t.Errorf("overlapping span = %s to %s, want %s to %s", c.From, c.To, d0, d0.Add(2*day))
		}
		// Touching: joined.
		must(ps.ExtendLedgerCoverage(ctx, span(d0.Add(2*day), d0.Add(3*day))))
		if c := get(); !c.From.Equal(d0) || !c.To.Equal(d0.Add(3*day)) {
			t.Errorf("touching span = %s to %s", c.From, c.To)
		}
		// Inside what is read: nothing shrinks.
		must(ps.ExtendLedgerCoverage(ctx, span(d0.Add(day), d0.Add(2*day))))
		if c := get(); !c.From.Equal(d0) || !c.To.Equal(d0.Add(3*day)) {
			t.Errorf("a span inside shrank the coverage: %s to %s", c.From, c.To)
		}
		// A gap: what lay before it is no longer covered.
		must(ps.ExtendLedgerCoverage(ctx, span(d0.Add(5*day), d0.Add(6*day))))
		c := get()
		if !c.From.Equal(d0.Add(5*day)) || !c.To.Equal(d0.Add(6*day)) {
			t.Errorf("span after a gap = %s to %s, want %s to %s", c.From, c.To, d0.Add(5*day), d0.Add(6*day))
		}
		if !c.Covers(d0.Add(5*day), d0.Add(6*day)) || c.Covers(d0.Add(4*day), d0.Add(6*day)) || c.Covers(d0.Add(5*day), d0.Add(7*day)) {
			t.Errorf("Covers is wrong for %s to %s", c.From, c.To)
		}
	})

	t.Run("equity snapshots", func(t *testing.T) {
		snap := func(cred, venue string, at time.Time, reason domain.EquityReason, total string, open int) *domain.EquitySnapshot {
			return &domain.EquitySnapshot{
				UserID: user.ID, CredentialID: cred, ExchangeID: venue, TakenAt: at, Reason: reason,
				Currency: "USDT", Total: dec(total), Free: dec("90"), Used: dec("10"), OpenPositions: open,
			}
		}
		first := snap(bybit, "bybit", at, domain.EquityReasonPeriodic, "100", 0)
		must(ps.SaveEquitySnapshot(ctx, first))
		if first.ID == "" {
			t.Fatal("the snapshot has no ID")
		}
		must(ps.SaveEquitySnapshot(ctx, snap(bybit, "bybit", at.Add(time.Hour), domain.EquityReasonOpen, "99.5", 1)))
		must(ps.SaveEquitySnapshot(ctx, snap(okx, "okx", at.Add(30*time.Minute), domain.EquityReasonPeriodic, "200", 0)))

		got, err := ps.ListEquitySnapshots(ctx, user.ID, at, at.Add(2*time.Hour))
		must(err)
		if len(got) != 3 || got[0].CredentialID != bybit || got[1].CredentialID != okx || got[2].Reason != domain.EquityReasonOpen {
			t.Fatalf("snapshots = %+v", got)
		}
		if !got[2].Total.Equal(dec("99.5")) || got[2].OpenPositions != 1 || got[2].Currency != "USDT" || got[2].PositionID != "" {
			t.Errorf("snapshot = %+v", got[2])
		}
		got, err = ps.ListEquitySnapshots(ctx, user.ID, at.Add(time.Minute), at.Add(2*time.Hour))
		must(err)
		if len(got) != 2 {
			t.Errorf("a snapshot before the span was listed: %d", len(got))
		}

		last, err := ps.LastEquitySnapshotBefore(ctx, user.ID, bybit, at.Add(2*time.Hour))
		must(err)
		if last == nil || !last.Total.Equal(dec("99.5")) {
			t.Errorf("last before = %+v", last)
		}
		last, err = ps.LastEquitySnapshotBefore(ctx, user.ID, bybit, at)
		must(err)
		if last != nil {
			t.Errorf("a snapshot at the limit was taken as before it: %+v", last)
		}
		last, err = ps.LastEquitySnapshotBefore(ctx, other.ID, bybit, at.Add(2*time.Hour))
		must(err)
		if last != nil {
			t.Errorf("another user's snapshot: %+v", last)
		}
	})

	t.Run("accounts to read and positions open on them", func(t *testing.T) {
		p := &domain.Position{
			UserID: user.ID, Symbol: "BTC/USDT:USDT", Status: domain.PositionStatusOpen,
			SizeType: domain.SizeTypeQuantity, RequestedSize: decimal.NewFromInt(1),
			ArbitrageType:  domain.ArbitrageTypeFunding,
			LongExchangeID: "bybit", LongCredentialID: bybit,
			ShortExchangeID: "okx", ShortCredentialID: okx,
		}
		must(createPosition(ctx, ps, p))

		accounts, err := ps.LedgerAccounts(ctx, time.Now().Add(time.Hour))
		must(err)
		if len(accounts) != 2 {
			t.Fatalf("accounts = %+v, want both legs' credentials of the open position, and not the idle one", accounts)
		}
		seen := map[string]string{}
		for _, a := range accounts {
			seen[a.CredentialID] = a.ExchangeID + "/" + a.UserID
			if len(a.Currencies) != 1 || a.Currencies[0] != "USDT" {
				t.Errorf("currencies of %s = %v, want USDT", a.ExchangeID, a.Currencies)
			}
		}
		if seen[bybit] != "bybit/"+user.ID || seen[okx] != "okx/"+user.ID || seen[idle] != "" {
			t.Errorf("accounts = %v", seen)
		}
		for _, cred := range []string{bybit, okx} {
			n, err := ps.CountOpenPositionsOnCredential(ctx, user.ID, cred)
			must(err)
			if n != 1 {
				t.Errorf("open on %s = %d, want 1", cred, n)
			}
		}
		if n, err := ps.CountOpenPositionsOnCredential(ctx, user.ID, idle); err != nil || n != 0 {
			t.Errorf("open on the idle credential = %d, %v", n, err)
		}

		// A closed position that has not changed lately brings no account to read.
		p.Status = domain.PositionStatusClosed
		must(ps.UpdatePosition(ctx, p))
		if n, err := ps.CountOpenPositionsOnCredential(ctx, user.ID, bybit); err != nil || n != 0 {
			t.Errorf("open on a closed position's credential = %d, %v", n, err)
		}
		accounts, err = ps.LedgerAccounts(ctx, time.Now().Add(time.Hour))
		must(err)
		for _, a := range accounts {
			if a.UserID == user.ID {
				t.Errorf("a closed, unchanged position still names an account: %+v", a)
			}
		}
		accounts, err = ps.LedgerAccounts(ctx, time.Now().Add(-time.Hour))
		must(err)
		if len(accounts) != 2 {
			t.Errorf("a position changed since the cut-off names %d accounts, want 2", len(accounts))
		}

		// A leg on Hyperliquid settles in USDC, though the position's symbol is the
		// other venue's USDT one (issue #339).
		mixed := *p
		mixed.ID, mixed.Status = "", domain.PositionStatusOpen
		mixed.LongExchangeID, mixed.LongCredentialID = "hyperliquid", idle
		must(createPosition(ctx, ps, &mixed))
		accounts, err = ps.LedgerAccounts(ctx, time.Now().Add(time.Hour))
		must(err)
		coins := map[string]string{}
		for _, a := range accounts {
			coins[a.CredentialID] = strings.Join(a.Currencies, ",")
		}
		if coins[idle] != "USDC" || coins[okx] != "USDT" {
			t.Errorf("currencies of the two legs = %v", coins)
		}
	})
}
