package positionmanager

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
)

// fakeLedgerStore keeps ledger rows, coverage and snapshots in memory, with the
// same rules as the database: a row is stored once, and coverage joins what
// touches it.
type fakeLedgerStore struct {
	mu        sync.Mutex
	entries   []domain.LedgerEntry
	coverage  map[string]domain.LedgerCoverage
	snapshots []domain.EquitySnapshot
	open      int
}

var _ store.LedgerStore = (*fakeLedgerStore)(nil)

func newFakeLedgerStore() *fakeLedgerStore {
	return &fakeLedgerStore{coverage: map[string]domain.LedgerCoverage{}}
}

func (s *fakeLedgerStore) SaveLedgerEntries(_ context.Context, entries []domain.LedgerEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		if !slices.ContainsFunc(s.entries, func(o domain.LedgerEntry) bool {
			return o.CredentialID == e.CredentialID && o.Key == e.Key
		}) {
			s.entries = append(s.entries, e)
		}
	}
	return nil
}

func (s *fakeLedgerStore) ListLedgerEntries(context.Context, string, []string, time.Time, time.Time) ([]domain.LedgerEntry, error) {
	return nil, nil
}

func (s *fakeLedgerStore) ListLedgerCoverage(_ context.Context, userID string) ([]domain.LedgerCoverage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.LedgerCoverage
	for _, c := range s.coverage {
		if c.UserID == userID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *fakeLedgerStore) ExtendLedgerCoverage(_ context.Context, c domain.LedgerCoverage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.coverage[c.CredentialID]; ok && !c.From.After(old.To) && !c.To.Before(old.From) {
		if old.From.Before(c.From) {
			c.From = old.From
		}
		if old.To.After(c.To) {
			c.To = old.To
		}
	}
	s.coverage[c.CredentialID] = c
	return nil
}

func (s *fakeLedgerStore) SaveEquitySnapshot(_ context.Context, snap *domain.EquitySnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshots = append(s.snapshots, *snap)
	return nil
}

func (s *fakeLedgerStore) ListEquitySnapshots(context.Context, string, time.Time, time.Time) ([]domain.EquitySnapshot, error) {
	return nil, nil
}

func (s *fakeLedgerStore) LastEquitySnapshotBefore(context.Context, string, string, time.Time) (*domain.EquitySnapshot, error) {
	return nil, nil
}

func (s *fakeLedgerStore) LedgerAccounts(context.Context, time.Time) ([]domain.LedgerAccount, error) {
	return nil, nil
}

func (s *fakeLedgerStore) CountOpenPositionsOnCredential(context.Context, string, string) (int, error) {
	return s.open, nil
}

func (s *fakeLedgerStore) rowKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.entries))
	for _, e := range s.entries {
		keys = append(keys, e.Key)
	}
	slices.Sort(keys)
	return keys
}

func ledgerFixture(t *testing.T) (*Trader, *fakeLedgerStore, *mockTradingExchange, domain.LedgerAccount) {
	t.Helper()
	ex := &mockTradingExchange{id: "bybit"}
	tr := newTestTrader(newMockPositionStore(), ex)
	ls := newFakeLedgerStore()
	tr.ledger = ls
	return tr, ls, ex, domain.LedgerAccount{
		UserID: "u1", CredentialID: "cred-1", ExchangeID: "bybit", Currencies: []string{"USDT"},
	}
}

func row(key string, at time.Time) base.LedgerEntry {
	return base.LedgerEntry{Key: key, Type: "TRADE", Symbol: "BTC/USDT:USDT", Currency: "USDT", Fee: dec("-0.1"), Change: dec("-0.1"), Timestamp: at}
}

func TestSyncLedgerStoresTheRowsAndWhatItReadWhole(t *testing.T) {
	tr, ls, ex, a := ledgerFixture(t)
	now := time.Now().UTC()
	ex.ledger = base.LedgerPage{Entries: []base.LedgerEntry{row("k1", now.Add(-time.Hour)), row("k2", now.Add(-time.Minute))}}

	if err := tr.syncLedger(context.Background(), a, now); err != nil {
		t.Fatal(err)
	}

	if got := ls.rowKeys(); !slices.Equal(got, []string{"k1", "k2"}) {
		t.Fatalf("rows = %v", got)
	}
	for _, e := range ls.entries {
		if e.UserID != "u1" || e.CredentialID != "cred-1" || e.ExchangeID != "bybit" {
			t.Errorf("row %s belongs to %s/%s/%s", e.Key, e.UserID, e.CredentialID, e.ExchangeID)
		}
	}
	// The first read goes back as far as a venue answers for, and what is newer
	// than a venue takes to list a row is not claimed.
	c := ls.coverage["cred-1"]
	if !c.From.Equal(now.Add(-tradeLookback)) || !c.To.Equal(now.Add(-ledgerListingDelay)) {
		t.Errorf("coverage = %s to %s, want %s to %s", c.From, c.To, now.Add(-tradeLookback), now.Add(-ledgerListingDelay))
	}
	if len(ex.ledgerQueries) != 1 || !ex.ledgerQueries[0].Since.Equal(c.From) || !ex.ledgerQueries[0].Until.Equal(now) {
		t.Errorf("queries = %+v", ex.ledgerQueries)
	}

	// The next read starts where the last claimed, a little before it.
	later := now.Add(ledgerSyncInterval)
	ex.ledger = base.LedgerPage{Entries: []base.LedgerEntry{row("k2", now.Add(-time.Minute)), row("k3", now.Add(time.Minute))}}
	if err := tr.syncLedger(context.Background(), a, later); err != nil {
		t.Fatal(err)
	}
	if got := ls.rowKeys(); !slices.Equal(got, []string{"k1", "k2", "k3"}) {
		t.Errorf("rows after the second read = %v: a row read twice must be kept once", got)
	}
	if q := ex.ledgerQueries[1]; !q.Since.Equal(c.To.Add(-ledgerOverlap)) || !q.Until.Equal(later) {
		t.Errorf("second query = %+v, want from %s", q, c.To.Add(-ledgerOverlap))
	}
	if c2 := ls.coverage["cred-1"]; !c2.From.Equal(c.From) || !c2.To.Equal(later.Add(-ledgerListingDelay)) {
		t.Errorf("coverage = %s to %s, want %s to %s", c2.From, c2.To, c.From, later.Add(-ledgerListingDelay))
	}
}

func TestSyncLedgerAsksForHalvesOfAPageThatMayBeCutOff(t *testing.T) {
	tr, ls, ex, a := ledgerFixture(t)
	now := time.Now().UTC()
	// A venue that holds 3 rows however the span is cut and lists 2 per page.
	ex.ledgerFn = func(q base.LedgerQuery) (base.LedgerPage, error) {
		if q.Until.Sub(q.Since) > 48*time.Hour {
			return base.LedgerPage{Entries: []base.LedgerEntry{row("newest", now.Add(-time.Hour)), row("next", now.Add(-2*time.Hour))}, Full: true}, nil
		}
		return base.LedgerPage{Entries: []base.LedgerEntry{row("in-"+q.Since.Format(time.RFC3339), q.Since.Add(time.Second))}}, nil
	}

	if err := tr.syncLedger(context.Background(), a, now); err != nil {
		t.Fatal(err)
	}

	// The week is asked for whole, then in halves, and the halves in quarters until
	// a part is small enough for a page: seven requests, of which the four that
	// were not full tile the week.
	if len(ex.ledgerQueries) != 7 {
		t.Fatalf("%d requests, want 7: %+v", len(ex.ledgerQueries), ex.ledgerQueries)
	}
	whole := ex.ledgerQueries[0]
	var leaves []base.LedgerQuery
	for _, q := range ex.ledgerQueries {
		if q.Until.Sub(q.Since) <= 48*time.Hour {
			leaves = append(leaves, q)
		}
	}
	slices.SortFunc(leaves, func(a, b base.LedgerQuery) int { return a.Since.Compare(b.Since) })
	if len(leaves) != 4 || !leaves[0].Since.Equal(whole.Since) || !leaves[3].Until.Equal(whole.Until) {
		t.Fatalf("leaves = %+v of %+v", leaves, whole)
	}
	for i := 0; i < 3; i++ {
		if !leaves[i].Until.Equal(leaves[i+1].Since) {
			t.Errorf("a gap between %+v and %+v", leaves[i], leaves[i+1])
		}
	}
	c, ok := ls.coverage["cred-1"]
	if !ok || !c.To.Equal(now.Add(-ledgerListingDelay)) {
		t.Errorf("coverage = %+v, want the whole span claimed once every part was read whole", c)
	}
	if got := ls.rowKeys(); !slices.Contains(got, "newest") || !slices.Contains(got, "next") {
		t.Errorf("rows of the full page were dropped: %v", got)
	}
}

func TestSyncLedgerClaimsNothingItCouldNotReadWhole(t *testing.T) {
	tr, ls, ex, a := ledgerFixture(t)
	now := time.Now().UTC()
	// Every page is full, however small the span.
	ex.ledgerFn = func(q base.LedgerQuery) (base.LedgerPage, error) {
		return base.LedgerPage{Entries: []base.LedgerEntry{row("r-"+q.Since.Format(time.RFC3339Nano), q.Since)}, Full: true}, nil
	}

	if err := tr.syncLedger(context.Background(), a, now); err != nil {
		t.Fatal(err)
	}

	if _, ok := ls.coverage["cred-1"]; ok {
		t.Errorf("coverage claimed for a ledger that was never read whole: %+v", ls.coverage["cred-1"])
	}
	if len(ex.ledgerQueries) != ledgerMaxRequests {
		t.Errorf("%d requests, want the %d allowed", len(ex.ledgerQueries), ledgerMaxRequests)
	}
	if len(ls.entries) == 0 {
		t.Errorf("the rows that were read are kept all the same")
	}
}

func TestSyncLedgerKeepsWhatItReadWhenTheVenueFails(t *testing.T) {
	tr, ls, ex, a := ledgerFixture(t)
	now := time.Now().UTC()
	calls := 0
	ex.ledgerFn = func(q base.LedgerQuery) (base.LedgerPage, error) {
		calls++
		if calls == 1 {
			return base.LedgerPage{Entries: []base.LedgerEntry{row("k1", q.Since)}, Full: true}, nil
		}
		return base.LedgerPage{}, errors.New("venue says no")
	}

	err := tr.syncLedger(context.Background(), a, now)
	if err == nil {
		t.Fatal("a venue error was swallowed")
	}
	if got := ls.rowKeys(); !slices.Equal(got, []string{"k1"}) {
		t.Errorf("rows = %v, want the one read before the error", got)
	}
	if _, ok := ls.coverage["cred-1"]; ok {
		t.Errorf("coverage claimed after a failed read")
	}
}

func TestSyncLedgerNeedsACredentialItCanBuildAClientFor(t *testing.T) {
	tr, _, _, a := ledgerFixture(t)
	a.ExchangeID = "kraken" // no client for it
	if err := tr.syncLedger(context.Background(), a, time.Now()); err == nil {
		t.Error("an account on a venue with no client was read")
	}
}

func TestSnapshotEquityRecordsWhatTheAccountHoldsInItsCurrencies(t *testing.T) {
	tr, ls, ex, a := ledgerFixture(t)
	a.Currencies = []string{"USDT", "USDC"}
	ls.open = 2
	ex.balances = []base.Balance{
		{Currency: "USDT", Total: dec("1000.5"), Free: dec("900"), Used: dec("100.5")},
		{Currency: "BTC", Total: dec("1"), Free: dec("1")},
	}
	now := time.Now().UTC()

	if err := tr.snapshotEquity(context.Background(), a, domain.EquityReasonOpen, "pos-1", now); err != nil {
		t.Fatal(err)
	}

	// USDC is not held, so there is nothing to record for it; BTC is not a currency
	// the account's positions settle in.
	if len(ls.snapshots) != 1 {
		t.Fatalf("snapshots = %+v, want one for USDT", ls.snapshots)
	}
	s := ls.snapshots[0]
	if s.Currency != "USDT" || !s.Total.Equal(dec("1000.5")) || !s.Free.Equal(dec("900")) || !s.Used.Equal(dec("100.5")) ||
		s.OpenPositions != 2 || s.Reason != domain.EquityReasonOpen || s.PositionID != "pos-1" ||
		s.UserID != "u1" || s.CredentialID != "cred-1" || s.ExchangeID != "bybit" || !s.TakenAt.Equal(now) {
		t.Errorf("snapshot = %+v", s)
	}
}

func TestSnapshotEquityDoesNotRecordWhenTheBalanceCannotBeRead(t *testing.T) {
	tr, ls, ex, a := ledgerFixture(t)
	ex.balanceErr = errors.New("venue says no")
	if err := tr.snapshotEquity(context.Background(), a, domain.EquityReasonPeriodic, "", time.Now()); err == nil {
		t.Error("a balance error was swallowed")
	}
	if len(ls.snapshots) != 0 {
		t.Errorf("recorded %+v for an account whose balance was not read", ls.snapshots)
	}
}

func TestPositionLedgerRecordsBothAccountsOnceWhenAPositionCloses(t *testing.T) {
	ps := newMockPositionStore()
	bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, bybit, okx)
	ls := newFakeLedgerStore()
	tr.ledger = ls
	bybit.balances = []base.Balance{{Currency: "USDT", Total: dec("500"), Free: dec("500")}}
	okx.balances = []base.Balance{{Currency: "USDT", Total: dec("300"), Free: dec("300")}}
	p := newOpenPosition()
	p.Status = domain.PositionStatusClosed
	ps.positions[p.ID] = p
	ref := domain.PositionRef{UserID: p.UserID, PositionID: p.ID}
	var seen sync.Map
	now := time.Now().UTC()

	tr.positionLedger(context.Background(), ref, &seen, now)
	tr.positionLedger(context.Background(), ref, &seen, now.Add(time.Second))

	if len(ls.snapshots) != 2 {
		t.Fatalf("snapshots = %+v, want one per account, once", ls.snapshots)
	}
	byVenue := map[string]domain.EquitySnapshot{}
	for _, s := range ls.snapshots {
		byVenue[s.ExchangeID] = s
		if s.Reason != domain.EquityReasonClose || s.PositionID != p.ID {
			t.Errorf("snapshot = %+v", s)
		}
	}
	if !byVenue["bybit"].Total.Equal(dec("500")) || !byVenue["okx"].Total.Equal(dec("300")) {
		t.Errorf("snapshots = %+v", byVenue)
	}
	// A close brings the ledgers of both accounts up to date as well.
	if len(bybit.ledgerQueries) != 1 || len(okx.ledgerQueries) != 1 {
		t.Errorf("ledger reads = %d and %d, want one each", len(bybit.ledgerQueries), len(okx.ledgerQueries))
	}
	if len(ls.coverage) != 2 {
		t.Errorf("coverage = %v", ls.coverage)
	}
}

func TestPositionLedgerReadsBothBalancesBeforeEitherLedger(t *testing.T) {
	ps := newMockPositionStore()
	bybit, okx := &mockTradingExchange{id: "bybit"}, &mockTradingExchange{id: "okx"}
	tr := newTestTrader(ps, bybit, okx)
	ls := newFakeLedgerStore()
	tr.ledger = ls
	var atLedgerRead []int
	for _, ex := range []*mockTradingExchange{bybit, okx} {
		ex.balances = []base.Balance{{Currency: "USDT", Total: dec("500")}}
		ex.ledgerFn = func(base.LedgerQuery) (base.LedgerPage, error) {
			atLedgerRead = append(atLedgerRead, len(ls.snapshots))
			return base.LedgerPage{}, nil
		}
	}
	p := newOpenPosition()
	p.Status = domain.PositionStatusClosed
	ps.positions[p.ID] = p

	var seen sync.Map
	before := time.Now()
	// The time the job fell due, well before the balances are read.
	tr.positionLedger(context.Background(), domain.PositionRef{UserID: p.UserID, PositionID: p.ID}, &seen, before.Add(-time.Minute))

	if !slices.Equal(atLedgerRead, []int{2, 2}) {
		t.Errorf("snapshots recorded at each ledger read = %v, want both before the first", atLedgerRead)
	}
	for _, s := range ls.snapshots {
		if s.TakenAt.Before(before) {
			t.Errorf("%s snapshot is dated %s, before its balance was read", s.ExchangeID, s.TakenAt)
		}
	}
}

func TestPositionLedgerLeavesAPositionThatIsNeitherOpenNorClosed(t *testing.T) {
	ps := newMockPositionStore()
	ex := &mockTradingExchange{id: "bybit", balances: []base.Balance{{Currency: "USDT", Total: dec("1")}}}
	tr := newTestTrader(ps, ex)
	ls := newFakeLedgerStore()
	tr.ledger = ls
	p := newOpenPosition()
	p.Status = domain.PositionStatusClosing
	ps.positions[p.ID] = p

	var seen sync.Map
	tr.positionLedger(context.Background(), domain.PositionRef{UserID: p.UserID, PositionID: p.ID}, &seen, time.Now())
	tr.positionLedger(context.Background(), domain.PositionRef{UserID: p.UserID, PositionID: "no-such"}, &seen, time.Now())

	if len(ls.snapshots) != 0 || len(ex.ledgerQueries) != 0 {
		t.Errorf("a closing position was recorded: %+v, %d reads", ls.snapshots, len(ex.ledgerQueries))
	}
}
