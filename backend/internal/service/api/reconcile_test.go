package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// mockLedgerStore keeps ledger rows, coverage and snapshots in memory.
type mockLedgerStore struct {
	entries   []domain.LedgerEntry
	coverage  []domain.LedgerCoverage
	snapshots []domain.EquitySnapshot
}

var _ store.LedgerStore = (*mockLedgerStore)(nil)

func (m *mockLedgerStore) SaveLedgerEntries(context.Context, []domain.LedgerEntry) error { return nil }
func (m *mockLedgerStore) ListLedgerEntries(_ context.Context, userID string, creds []string, from, to time.Time) ([]domain.LedgerEntry, error) {
	var out []domain.LedgerEntry
	for _, e := range m.entries {
		if e.UserID == userID && !e.At.Before(from) && e.At.Before(to) && (len(creds) == 0 || slices.Contains(creds, e.CredentialID)) {
			out = append(out, e)
		}
	}
	return out, nil
}
func (m *mockLedgerStore) ListLedgerCoverage(_ context.Context, userID string) ([]domain.LedgerCoverage, error) {
	var out []domain.LedgerCoverage
	for _, c := range m.coverage {
		if c.UserID == userID {
			out = append(out, c)
		}
	}
	return out, nil
}
func (m *mockLedgerStore) ExtendLedgerCoverage(context.Context, domain.LedgerCoverage) error {
	return nil
}
func (m *mockLedgerStore) SaveEquitySnapshot(context.Context, *domain.EquitySnapshot) error {
	return nil
}
func (m *mockLedgerStore) ListEquitySnapshots(_ context.Context, userID string, from, to time.Time) ([]domain.EquitySnapshot, error) {
	var out []domain.EquitySnapshot
	for _, s := range m.snapshots {
		if s.UserID == userID && !s.TakenAt.Before(from) && s.TakenAt.Before(to) {
			out = append(out, s)
		}
	}
	return out, nil
}
func (m *mockLedgerStore) LastEquitySnapshotBefore(context.Context, string, string, time.Time) (*domain.EquitySnapshot, error) {
	return nil, nil
}
func (m *mockLedgerStore) LedgerAccounts(context.Context, time.Time) ([]domain.LedgerAccount, error) {
	return nil, nil
}
func (m *mockLedgerStore) CountOpenPositionsOnCredential(context.Context, string, string) (int, error) {
	return 0, nil
}

var closedAt = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

// ledgerHandler is pnlHandler's closed position, long on cred-long and short on
// cred-short, with the venues' ledgers as they would state it and both accounts
// read for the whole day: the long leg made 10 on price and paid 0.2 in fees,
// the short leg lost 6, paid 0.2 and received 1 in funding.
func ledgerHandler(t *testing.T) (*Handler, *mockLedgerStore) {
	t.Helper()
	h, ps, _ := pnlHandler(t)
	p := ps.positions["pos-1"]
	p.LongCredentialID, p.ShortCredentialID = "cred-long", "cred-short"
	end := closedAt.Add(time.Hour)
	p.ClosedAt = &end

	ls := &mockLedgerStore{}
	WithLedgerStore(ls)(h)
	row := func(cred, venue, key, trade string, f func(*domain.LedgerEntry)) {
		e := domain.LedgerEntry{
			UserID: "test-user-id", CredentialID: cred, ExchangeID: venue, Key: key, TradeID: trade,
			Type: "TRADE", Symbol: p.Symbol, Currency: "USDT", At: closedAt,
		}
		f(&e)
		ls.entries = append(ls.entries, e)
	}
	fee := func(e *domain.LedgerEntry) { e.Fee, e.Change = dec("-0.1"), dec("-0.1") }
	row("cred-long", "bybit", "k-a", "t-a", fee)
	row("cred-short", "okx", "k-b", "t-b", fee)
	row("cred-long", "bybit", "k-c", "t-c", func(e *domain.LedgerEntry) {
		e.PricePnL, e.Fee, e.Change = dec("10"), dec("-0.1"), dec("9.9")
	})
	row("cred-short", "okx", "k-d", "t-d", func(e *domain.LedgerEntry) {
		e.PricePnL, e.Fee, e.Change = dec("-6"), dec("-0.1"), dec("-6.1")
	})
	row("cred-short", "okx", "k-f", "", func(e *domain.LedgerEntry) {
		e.Type, e.Funding, e.Change = "FUNDING", dec("1"), dec("1")
	})
	for _, c := range []domain.LedgerCoverage{
		{UserID: "test-user-id", CredentialID: "cred-long", ExchangeID: "bybit"},
		{UserID: "test-user-id", CredentialID: "cred-short", ExchangeID: "okx"},
	} {
		c.From, c.To = closedAt.Add(-24*time.Hour), closedAt.Add(24*time.Hour)
		ls.coverage = append(ls.coverage, c)
	}
	return h, ls
}

func TestGetPositionReconciliation(t *testing.T) {
	h, ls := ledgerHandler(t)

	var got domain.PositionReconciliation
	if code := call(t, h, http.MethodGet, "/v1/positions/pos-1/reconciliation", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if got.Status != domain.ReconcileMatches || len(got.Issues) != 0 {
		t.Fatalf("status = %s, issues = %v, want matches", got.Status, got.Issues)
	}
	if got.PositionID != "pos-1" || got.Currency != "USDT" || len(got.Entries) != 5 || len(got.Legs) != 2 {
		t.Errorf("report = %+v", got)
	}
	if !got.Net.Gembo.Equal(dec("4.6")) || !got.Net.Ledger.Equal(dec("4.6")) {
		t.Errorf("net = %+v, want 4.6 on both sides", got.Net)
	}

	// One more fee than Gembo knows of: the report says it differs and by how much.
	ls.entries[3].Fee, ls.entries[3].Change = dec("-0.5"), dec("-6.5")
	if code := call(t, h, http.MethodGet, "/v1/positions/pos-1/reconciliation", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if got.Status != domain.ReconcileDiffers || !got.Net.Difference.Equal(dec("0.4")) {
		t.Errorf("status = %s, net = %+v, want differs by 0.4", got.Status, got.Net)
	}
}

func TestGetPositionReconciliationWithNoLedgerRead(t *testing.T) {
	h, ls := ledgerHandler(t)
	ls.coverage = nil
	ls.entries = nil

	var got domain.PositionReconciliation
	if code := call(t, h, http.MethodGet, "/v1/positions/pos-1/reconciliation", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if got.Status != domain.ReconcileIncomplete || len(got.Issues) == 0 {
		t.Fatalf("status = %s, issues = %v, want incomplete", got.Status, got.Issues)
	}
	if !slices.ContainsFunc(got.Issues, func(s string) bool { return strings.Contains(s, "has not been read") }) {
		t.Errorf("issues = %v, want one saying the ledger was never read", got.Issues)
	}
}

func TestGetPositionReconciliationLeavesOutAnotherUsersRows(t *testing.T) {
	h, ls := ledgerHandler(t)
	// Another user's row with the same trade ID on a credential of the same ID.
	ls.entries = append(ls.entries, domain.LedgerEntry{
		UserID: "someone-else", CredentialID: "cred-long", ExchangeID: "bybit", Key: "x", TradeID: "t-a",
		Type: "TRADE", Symbol: "BTC/USDT:USDT", Currency: "USDT", At: closedAt, Fee: dec("-99"), Change: dec("-99"),
	})
	var got domain.PositionReconciliation
	if code := call(t, h, http.MethodGet, "/v1/positions/pos-1/reconciliation", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if got.Status != domain.ReconcileMatches || len(got.Entries) != 5 {
		t.Errorf("status = %s with %d rows: another user's row was read", got.Status, len(got.Entries))
	}
}

func TestPositionReconciliationErrors(t *testing.T) {
	h, _ := ledgerHandler(t)
	if code := call(t, h, http.MethodGet, "/v1/positions/nope/reconciliation", nil); code != http.StatusNotFound {
		t.Errorf("unknown position: status %d", code)
	}
	h.ledger = nil
	if code := call(t, h, http.MethodGet, "/v1/positions/pos-1/reconciliation", nil); code != http.StatusServiceUnavailable {
		t.Errorf("no ledger store: status %d", code)
	}
	if code := call(t, h, http.MethodGet, "/v1/pnl/reconciliation", nil); code != http.StatusServiceUnavailable {
		t.Errorf("no ledger store, period: status %d", code)
	}
}

func TestPnLReconciliationOfAPeriod(t *testing.T) {
	h, ls := ledgerHandler(t)
	snapshot := func(cred, venue string, at time.Time, total string) domain.EquitySnapshot {
		return domain.EquitySnapshot{
			UserID: "test-user-id", CredentialID: cred, ExchangeID: venue, TakenAt: at, Currency: "USDT",
			Total: dec(total), Reason: domain.EquityReasonPeriodic,
		}
	}
	day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	// The long account made 9.8 and the short one lost 5.2.
	ls.snapshots = []domain.EquitySnapshot{
		snapshot("cred-long", "bybit", day.Add(time.Hour), "5000"),
		snapshot("cred-long", "bybit", day.Add(23*time.Hour), "5009.8"),
		snapshot("cred-short", "okx", day.Add(time.Hour), "3000"),
		snapshot("cred-short", "okx", day.Add(23*time.Hour), "2994.8"),
	}

	var got domain.LedgerReconciliation
	if code := call(t, h, http.MethodGet, "/v1/pnl/reconciliation?from=2026-03-10&to=2026-03-10", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if got.From != "2026-03-10" || got.To != "2026-03-10" {
		t.Errorf("period = %s to %s", got.From, got.To)
	}
	if got.Matching != 1 || got.Differing != 0 || got.Incomplete != 0 || len(got.Positions) != 0 {
		t.Errorf("positions: matching %d differing %d incomplete %d, listed %d", got.Matching, got.Differing, got.Incomplete, len(got.Positions))
	}
	if len(got.Accounts) != 2 {
		t.Fatalf("accounts = %+v", got.Accounts)
	}
	for _, a := range got.Accounts {
		if a.Status != domain.ReconcileMatches || !a.Judged || !a.Unexplained.IsZero() {
			t.Errorf("%s account = %s (%v), unexplained %s", a.ExchangeID, a.Status, a.Issues, a.Unexplained)
		}
	}

	// A row that no position owns moves the balance, and the report shows it.
	ls.entries = append(ls.entries, domain.LedgerEntry{
		UserID: "test-user-id", CredentialID: "cred-long", ExchangeID: "bybit", Key: "dep", Type: "TRANSFER_IN",
		Currency: "USDT", Change: dec("100"), At: day.Add(5 * time.Hour),
	})
	ls.snapshots[1].Total = dec("5109.8")
	if code := call(t, h, http.MethodGet, "/v1/pnl/reconciliation?from=2026-03-10&to=2026-03-10", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	var long domain.AccountReconciliation
	for _, a := range got.Accounts {
		if a.ExchangeID == "bybit" {
			long = a
		}
	}
	if !long.Unowned.Equal(dec("100")) || len(long.UnownedEntries) != 1 || long.UnownedEntries[0].Key != "dep" || long.Status != domain.ReconcileMatches {
		t.Errorf("long account = %s unowned %s (%d rows), unexplained %s", long.Status, long.Unowned, len(long.UnownedEntries), long.Unexplained)
	}

	// A day the position was not closed in lists nothing.
	if code := call(t, h, http.MethodGet, "/v1/pnl/reconciliation?from=2026-03-11&to=2026-03-11", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if got.Matching != 0 || len(got.Positions) != 0 {
		t.Errorf("another day: %+v", got)
	}
}

func TestPnLReconciliationListsAPositionThatDiffers(t *testing.T) {
	h, ls := ledgerHandler(t)
	ls.entries[1].Fee, ls.entries[1].Change = dec("-0.9"), dec("-0.9") // charged much more

	var got domain.LedgerReconciliation
	if code := call(t, h, http.MethodGet, "/v1/pnl/reconciliation?from=2026-03-10&to=2026-03-10", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if got.Differing != 1 || got.Matching != 0 || len(got.Positions) != 1 || got.Positions[0].PositionID != "pos-1" {
		t.Errorf("report = %+v", got)
	}
}

func TestPnLReconciliationPeriod(t *testing.T) {
	h, _ := ledgerHandler(t)
	for _, target := range []string{
		"/v1/pnl/reconciliation?from=yesterday", "/v1/pnl/reconciliation?to=2026-13-01",
		"/v1/pnl/reconciliation?from=2026-03-11&to=2026-03-10",
	} {
		if code := call(t, h, http.MethodGet, target, nil); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", target, code)
		}
	}

	// With no days it is the last week, ending today.
	var got domain.LedgerReconciliation
	if code := call(t, h, http.MethodGet, "/v1/pnl/reconciliation", &got); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	if got.To != today.Format(time.DateOnly) || got.From != today.AddDate(0, 0, -6).Format(time.DateOnly) {
		t.Errorf("default period = %s to %s", got.From, got.To)
	}
	if got.Accounts == nil || got.Positions == nil {
		t.Error("empty lists are null")
	}
}

// The CLI reads these replies with types of its own, so it is run against the
// real handlers (see gembocli_contract_test.go).
func TestGemboCLIReconcilesAgainstTheRealRoutes(t *testing.T) {
	h, ls := ledgerHandler(t)
	cli := gembo(t, h)
	day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	snap := func(cred, venue string, at time.Time, total string) domain.EquitySnapshot {
		return domain.EquitySnapshot{
			UserID: "test-user-id", CredentialID: cred, ExchangeID: venue, TakenAt: at, Currency: "USDT",
			Total: dec(total), Reason: domain.EquityReasonPeriodic,
		}
	}
	ls.snapshots = []domain.EquitySnapshot{
		snap("cred-long", "bybit", day.Add(time.Hour), "5000"), snap("cred-long", "bybit", day.Add(23*time.Hour), "5009.8"),
		snap("cred-short", "okx", day.Add(time.Hour), "3000"), snap("cred-short", "okx", day.Add(23*time.Hour), "2994.8"),
	}

	cli("pnl", "reconcile", "pos-1").want(t, 0, "verdict     matches", "BTC/USDT:USDT, settled in USDT", "Ledger rows matched to the position: 5")
	cli("pnl", "equity", "-from", "2026-03-10", "-to", "2026-03-10").
		want(t, 0, "bybit", "okx", "5009.8", "1 match their ledger, 0 differ, 0 cannot be judged")

	shown := oneJSON[map[string]any](t, cli("-json", "pnl", "reconcile", "pos-1"))
	hasKeys(t, "reconcile", shown, "position_id", "status", "currency", "legs", "net", "entries", "computed_at")
	period := oneJSON[map[string]any](t, cli("-json", "pnl", "equity", "-from", "2026-03-10", "-to", "2026-03-10"))
	hasKeys(t, "equity", period, "from", "to", "accounts", "positions", "matching", "differing", "incomplete", "computed_at")
	accounts, _ := period["accounts"].([]any)
	if len(accounts) != 2 {
		t.Fatalf("accounts = %v", accounts)
	}
	hasKeys(t, "equity.accounts[0]", accounts[0], "credential_id", "exchange_id", "currency", "equity_change",
		"position_net", "unowned", "unexplained", "tolerance", "judged", "status", "unowned_entries")

	// A fee the ledger states and Gembo does not: both commands say so, and exit 1.
	ls.entries[1].Fee, ls.entries[1].Change = dec("-0.9"), dec("-0.9")
	cli("pnl", "reconcile", "pos-1").want(t, 1, "verdict     DIFFERS", "OFF", "differs from the venues' ledgers")
	cli("pnl", "equity", "-from", "2026-03-10", "-to", "2026-03-10").want(t, 1, "1 differ", "pos-1")
}
