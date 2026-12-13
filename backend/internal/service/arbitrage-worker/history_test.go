package arbitrageworker

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

const paidSymbol = "BTC/USDT:USDT"

var paidNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// fakeHistory is a history store in memory that counts its reads.
type fakeHistory struct {
	mu     sync.Mutex
	stored map[string]map[string]domain.ContractFundingHistory // by exchange and symbol
	reads  int
	fail   bool
}

func (f *fakeHistory) FundingHistorySymbols(_ context.Context, exchange string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.fail {
		return nil, errors.New("redis is gone")
	}
	return slices.Sorted(maps.Keys(f.stored[exchange])), nil
}

func (f *fakeHistory) FundingHistories(_ context.Context, exchange string, symbols []string) (map[string]domain.ContractFundingHistory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.fail {
		return nil, errors.New("redis is gone")
	}
	out := map[string]domain.ContractFundingHistory{}
	for _, s := range symbols {
		if h, ok := f.stored[exchange][s]; ok {
			out[s] = h
		}
	}
	return out, nil
}

func (f *fakeHistory) set(exchange string, h domain.ContractFundingHistory) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stored == nil {
		f.stored = map[string]map[string]domain.ContractFundingHistory{}
	}
	if f.stored[exchange] == nil {
		f.stored[exchange] = map[string]domain.ContractFundingHistory{}
	}
	f.stored[exchange][paidSymbol] = h
}

func (f *fakeHistory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// paid8h is a contract read at until that paid rate every 8 hours for the whole
// stored span.
func paid8h(until time.Time, rate string) domain.ContractFundingHistory {
	h := domain.ContractFundingHistory{Coverage: domain.FundingCoverage{From: until.Add(-184 * time.Hour), Through: until}}
	for t := h.Coverage.From.Truncate(8 * time.Hour); !t.After(until); t = t.Add(8 * time.Hour) {
		if t.After(h.Coverage.From) {
			h.Settlements = append(h.Settlements, domain.FundingSettlement{SettledAt: t, Rate: decimal.RequireFromString(rate)})
		}
	}
	return h
}

func paidLeg(exchange string, now time.Time) domain.ArbitrageLeg {
	return domain.ArbitrageLeg{ExchangeID: exchange, IntervalHours: 8, NextFundingAt: now.Truncate(8 * time.Hour).Add(8 * time.Hour)}
}

func paidAt(h *FundingHistory, now time.Time) domain.FundingPaid {
	return h.Paid(paidSymbol, paidLeg("bybit", now), paidLeg("okx", now), now)
}

func paid24h(p domain.FundingPaid) string {
	if !p.PaidPct24h.Valid {
		reasons := []string{}
		for _, m := range p.Window24h.Missing {
			reasons = append(reasons, m.ExchangeID+" "+string(m.Reason))
		}
		return strings.Join(reasons, ", ")
	}
	return p.PaidPct24h.Decimal.String()
}

func newPaidHistory(store FundingHistoryReader) *FundingHistory {
	return NewFundingHistory(nil, store, []string{"bybit", "okx"}, slog.New(slog.DiscardHandler))
}

func TestAContractWithNothingStoredIsNotYetBackfilled(t *testing.T) {
	store := &fakeHistory{}
	store.set("bybit", paid8h(paidNow, "0.0001"))
	h := newPaidHistory(store)

	if got := paid24h(paidAt(h, paidNow)); got != "bybit not_yet_backfilled, okx not_yet_backfilled" {
		t.Errorf("before anything is loaded: %s", got)
	}
	if n := h.load(context.Background()); n != 1 {
		t.Errorf("loaded %d contracts, want 1", n)
	}
	if got := paid24h(paidAt(h, paidNow)); got != "okx not_yet_backfilled" {
		t.Errorf("with no coverage of the okx contract: %s", got)
	}
}

func TestPaidReadsNothingAndFollowsTheNotices(t *testing.T) {
	ctx := context.Background()
	store := &fakeHistory{}
	store.set("bybit", paid8h(paidNow, "0.0001"))
	store.set("okx", paid8h(paidNow, "0.0002"))
	h := newPaidHistory(store)
	h.load(ctx)

	reads := store.count()
	for range 100 {
		if got := paid24h(paidAt(h, paidNow)); got != "0.03" {
			t.Fatalf("paid = %s, want 0.03", got)
		}
	}
	if store.count() != reads {
		t.Errorf("%d reads of the store for 100 lookups, want none", store.count()-reads)
	}

	// What changed in the store is not seen until the collector says so.
	store.set("okx", paid8h(paidNow, "0.0004"))
	if got := paid24h(paidAt(h, paidNow)); got != "0.03" {
		t.Errorf("paid = %s before the notice", got)
	}
	h.notice(ctx, rediskey.FundingHistoryPubSub("okx"), paidSymbol)
	if got := paid24h(paidAt(h, paidNow)); got != "0.09" {
		t.Errorf("paid = %s after the notice, want 0.09", got)
	}
	if store.count() != reads+1 {
		t.Errorf("%d reads for one notice, want 1", store.count()-reads)
	}

	// A notice of a contract that is gone drops it.
	store.mu.Lock()
	delete(store.stored["okx"], paidSymbol)
	store.mu.Unlock()
	h.notice(ctx, rediskey.FundingHistoryPubSub("okx"), paidSymbol)
	if got := paid24h(paidAt(h, paidNow)); got != "okx not_yet_backfilled" {
		t.Errorf("after the notice of a contract that is gone: %s", got)
	}
}

func TestAReloadTakesUpWhatChangedWithoutANoticeAndKeepsWhatItCannotRead(t *testing.T) {
	ctx := context.Background()
	store := &fakeHistory{}
	store.set("bybit", paid8h(paidNow, "0.0001"))
	store.set("okx", paid8h(paidNow, "0.0002"))
	h := newPaidHistory(store)
	h.load(ctx)
	paidAt(h, paidNow)

	store.set("okx", paid8h(paidNow, "0.0004"))
	store.fail = true
	h.load(ctx)
	if got := paid24h(paidAt(h, paidNow)); got != "0.03" {
		t.Errorf("after a reload that failed: %s, want what was there, 0.03", got)
	}
	store.fail = false
	h.load(ctx)
	if got := paid24h(paidAt(h, paidNow)); got != "0.09" {
		t.Errorf("after a reload: %s, want 0.09", got)
	}

	// Flushed: the reload finds nothing.
	store.mu.Lock()
	store.stored = nil
	store.mu.Unlock()
	h.load(ctx)
	if got := paid24h(paidAt(h, paidNow)); got != "bybit not_yet_backfilled, okx not_yet_backfilled" {
		t.Errorf("after a reload of an empty store: %s", got)
	}
}

// A result is kept only so long: what the time alone changes is taken up.
func TestAResultIsWorkedOutAgainAfterAQuarterHour(t *testing.T) {
	store := &fakeHistory{}
	// Read at noon, and never again: the settlement of 16:00 is missed.
	store.set("bybit", paid8h(paidNow, "0.0001"))
	store.set("okx", paid8h(paidNow, "0.0002"))
	h := newPaidHistory(store)
	h.load(context.Background())

	due := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
	next := domain.ArbitrageLeg{ExchangeID: "bybit", IntervalHours: 8, NextFundingAt: due.Add(8 * time.Hour)}
	other := next
	other.ExchangeID = "okx"
	paid := func(at time.Time) string { return paid24h(h.Paid(paidSymbol, next, other, at)) }

	if got := paid(due.Add(time.Minute)); got != "0.03" {
		t.Fatalf("within grace: %s", got)
	}
	if got := paid(due.Add(14 * time.Minute)); got != "0.03" {
		t.Errorf("still within grace: %s", got)
	}
	if got := paid(due.Add(15 * time.Minute)); got != "bybit not_yet_backfilled, okx not_yet_backfilled" {
		t.Errorf("after grace, with the same history and schedule: %s", got)
	}
}

// Run loads what is stored and then follows the collector's notices.
func TestRunFollowsTheStore(t *testing.T) {
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 13})
	t.Cleanup(func() { _ = rc.Close() })
	if err := rc.Ping(context.Background()).Err(); err != nil {
		t.Skipf("skipping: redis unavailable: %v", err)
	}
	if err := rc.FlushDB(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	st := redistore.New(rc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	write := func(exchange, rate string) {
		h := paid8h(paidNow, rate)
		err := st.SetFundingHistory(ctx, domain.FundingHistorySpan{
			ExchangeID: exchange, Symbol: paidSymbol, Settlements: h.Settlements,
			Since: h.Coverage.From, Until: h.Coverage.Through, TrimBefore: h.Coverage.From,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	write("bybit", "0.0001")

	history := NewFundingHistory(rc, st, []string{"bybit", "okx"}, slog.New(slog.DiscardHandler))
	done := make(chan error, 1)
	go func() { done <- history.Run(ctx) }()

	eventually := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		got := ""
		for time.Now().Before(deadline) {
			if got = paid24h(paidAt(history, paidNow)); got == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("paid = %s, want %s", got, want)
	}
	eventually("okx not_yet_backfilled") // bybit's was loaded at the start
	write("okx", "0.0002")               // and okx's is told of
	eventually("0.03")

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v", err)
	}
}
