package marketdatacollector

// The loop is tested with a fake venue and a fake store under synctest, whose
// clock moves only when the loop sleeps. It starts at midnight UTC, 2000-01-01.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// --- the fake venue ---

type venueRead struct {
	symbol       string // "" for the call for every contract
	at           time.Time
	since, until time.Time
}

// fakeVenue pays every listed contract on the multiples of its interval.
type fakeVenue struct {
	mu           sync.Mutex
	every        time.Duration             // between settlements, 8h unless set
	publishAfter time.Duration             // a settlement is served this long after it
	pages        map[string]int            // requests one read of a symbol takes, 1 unless set
	missing      map[int64]bool            // settlement times never paid
	fail         func(symbol string) error // nil: every read succeeds
	reads        []venueRead
	requests     []time.Time
}

func (v *fakeVenue) paid(symbol string, since, until time.Time) []domain.FundingSettlement {
	every := v.every
	if every == 0 {
		every = 8 * time.Hour
	}
	last := time.Now().Add(-v.publishAfter)
	if until.Before(last) {
		last = until
	}
	var out []domain.FundingSettlement
	for at := since.Truncate(every); !at.After(last); at = at.Add(every) {
		if at.Before(since) || v.missing[at.Unix()] {
			continue
		}
		out = append(out, domain.FundingSettlement{
			ExchangeID: "bybit", Symbol: symbol, SettledAt: at.UTC(), Rate: decimal.RequireFromString("0.0001"),
		})
	}
	return out
}

// call makes the requests of one read, each in its turn, and records the read.
func (v *fakeVenue) call(ctx context.Context, symbol string, since, until time.Time) error {
	v.mu.Lock()
	pages := max(1, v.pages[symbol])
	v.mu.Unlock()
	for range pages {
		if err := pacer.Wait(ctx); err != nil {
			return err
		}
		v.mu.Lock()
		v.requests = append(v.requests, time.Now())
		v.mu.Unlock()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.reads = append(v.reads, venueRead{symbol: symbol, at: time.Now(), since: since, until: until})
	if v.fail != nil {
		return v.fail(symbol)
	}
	return nil
}

func (v *fakeVenue) FundingSettlements(ctx context.Context, symbol string, since, until time.Time) ([]domain.FundingSettlement, error) {
	if err := v.call(ctx, symbol, since, until); err != nil {
		return nil, fmt.Errorf("fake fetch funding history %s: %w", symbol, err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.paid(symbol, since, until), nil
}

// readsOf are the times symbol was read, from the start of the test.
func (v *fakeVenue) readsOf(symbol string, start time.Time) []time.Duration {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []time.Duration
	for _, r := range v.reads {
		if r.symbol == symbol {
			out = append(out, r.at.Sub(start).Round(time.Second))
		}
	}
	return out
}

func (v *fakeVenue) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.reads)
}

func (v *fakeVenue) set(change func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	change()
}

// allVenue also reads every contract at once, as Binance does.
type allVenue struct {
	*fakeVenue
	listed []string // the contracts the one call answers for
}

func (v allVenue) AllFundingSettlements(ctx context.Context, since, until time.Time) ([]domain.FundingSettlement, error) {
	if err := v.call(ctx, "", since, until); err != nil {
		return nil, fmt.Errorf("fake fetch all funding history: %w", err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []domain.FundingSettlement
	for _, symbol := range v.listed {
		out = append(out, v.paid(symbol, since, until)...)
	}
	return out, nil
}

// --- the fake store ---

// fakeStore keeps what the Redis store keeps, by its rules.
type fakeStore struct {
	mu       sync.Mutex
	rows     map[string]map[int64]domain.FundingSettlement
	coverage map[string]domain.FundingCoverage
	status   domain.FundingHistoryStatus
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		rows:     map[string]map[int64]domain.FundingSettlement{},
		coverage: map[string]domain.FundingCoverage{},
	}
}

func (s *fakeStore) write(span domain.FundingHistorySpan, from time.Time) {
	rows := s.rows[span.Symbol]
	if rows == nil {
		rows = map[int64]domain.FundingSettlement{}
		s.rows[span.Symbol] = rows
	}
	for _, r := range span.Settlements {
		rows[r.SettledAt.Unix()] = r
	}
	c := domain.FundingCoverage{ExchangeID: span.ExchangeID, Symbol: span.Symbol, From: from, Through: span.Until}
	for at, r := range rows {
		if r.SettledAt.Before(span.TrimBefore) {
			delete(rows, at)
		} else if r.SettledAt.After(c.NewestSettledAt) {
			c.NewestSettledAt = r.SettledAt
		}
	}
	if span.ListedAt.After(from) {
		c.ListedAt = span.ListedAt
	}
	s.coverage[span.Symbol] = c
}

func (s *fakeStore) SetFundingHistory(_ context.Context, span domain.FundingHistorySpan) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write(span, span.Since)
	return nil
}

func (s *fakeStore) ExtendFundingHistory(_ context.Context, span domain.FundingHistorySpan) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.coverage[span.Symbol]
	if c.Through.IsZero() || c.Through.Before(span.Since) {
		return false, nil
	}
	from := c.From
	if span.TrimBefore.After(from) {
		from = span.TrimBefore
	}
	s.write(span, from)
	return true, nil
}

func (s *fakeStore) SetFundingHistoryError(_ context.Context, _ string, symbols []string, message string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, symbol := range symbols {
		c := s.coverage[symbol]
		c.LastError, c.LastErrorAt = message, at
		s.coverage[symbol] = c
	}
	return nil
}

func (s *fakeStore) FundingCoverage(_ context.Context, _ string, symbols []string) (map[string]domain.FundingCoverage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]domain.FundingCoverage{}
	for _, symbol := range symbols {
		if c, ok := s.coverage[symbol]; ok {
			out[symbol] = c
		}
	}
	return out, nil
}

func (s *fakeStore) SetFundingHistoryStatus(_ context.Context, status domain.FundingHistoryStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
	return nil
}

func (s *fakeStore) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.rows)
	clear(s.coverage)
}

func (s *fakeStore) get(symbol string) domain.FundingCoverage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.coverage[symbol]
}

// settled are the stored settlement times of symbol, from the start.
func (s *fakeStore) settled(symbol string, start time.Time) []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []time.Duration
	for _, at := range slices.Sorted(maps.Keys(s.rows[symbol])) {
		out = append(out, time.Unix(at, 0).Sub(start))
	}
	return out
}

func (s *fakeStore) counts() [4]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return [4]int{s.status.Tracked, s.status.Complete, s.status.Pending, s.status.Errors}
}

// --- helpers ---

func perp(symbol string) domain.Market {
	return domain.Market{
		ExchangeID: "bybit", Symbol: symbol, QuoteAsset: "USDT", SettleAsset: "USDT",
		MarketType: domain.MarketTypePerpetual, TradingStatus: domain.TradingStatusTrading,
	}
}

func perps(n int) []domain.Market {
	out := make([]domain.Market, n)
	for i := range out {
		out[i] = perp(fmt.Sprintf("C%04d/USDT:USDT", i))
	}
	return out
}

func symbolsOf(markets []domain.Market) []string {
	out := make([]string, len(markets))
	for i, m := range markets {
		out[i] = m.Symbol
	}
	return out
}

// startKeeper runs a keeper of exchange until the test ends, asking a minute
// after each funding time.
func startKeeper(t *testing.T, exchange string, reader interface {
	FundingSettlements(context.Context, string, time.Time, time.Time) ([]domain.FundingSettlement, error)
}, store *fakeStore, markets ...domain.Market) *historyKeeper {
	t.Helper()
	k := newHistoryKeeper(exchange, reader, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	k.delay = func() time.Duration { return time.Minute }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		k.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	k.setMarkets(markets)
	return k
}

// after lets d pass and the loop finish what became due.
func after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func funding(symbol string, next time.Time) domain.FundingRate {
	return domain.FundingRate{ExchangeID: "bybit", Symbol: symbol, NextFundingTime: next}
}

const btc, eth = "BTC/USDT:USDT", "ETH/USDT:USDT"

// --- tests ---

func TestEveryTrackedContractIsBackfilled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		venue, store := &fakeVenue{}, newFakeStore()
		preMarket := perp("PRE/USDT:USDT")
		preMarket.TradingStatus = domain.TradingStatusPreMarket
		settling := perp("OLD/USDT:USDT")
		settling.TradingStatus = domain.TradingStatusNotTrading
		usdc := perp("BTC/USDC:USDC")
		usdc.QuoteAsset, usdc.SettleAsset = "USDC", "USDC"
		spot := perp("BTC/USDT")
		spot.MarketType = domain.MarketTypeSpot
		young := perp(eth)
		young.ListedAt = start.Add(-24 * time.Hour)

		startKeeper(t, "bybit", venue, store, perp(btc), young, preMarket, settling, usdc, spot)
		after(time.Minute)

		if got := venue.count(); got != 3 {
			t.Fatalf("%d reads, want one of each of BTC, ETH and PRE: %+v", got, venue.reads)
		}
		for _, r := range venue.reads {
			if r.since != r.until.Add(-7*24*time.Hour-16*time.Hour) || r.until.Sub(start) > time.Second {
				t.Errorf("%s was read from %s to %s", r.symbol, r.since, r.until)
			}
		}
		c := store.get(btc)
		if c.Through.IsZero() || !c.From.Equal(c.Through.Add(-historySpan)) || !c.ListedAt.IsZero() {
			t.Errorf("BTC coverage = %+v", c)
		}
		if got := store.get(eth).ListedAt; !got.Equal(young.ListedAt) {
			t.Errorf("ETH, listed yesterday, says %v", got)
		}
		// 7 days and 16 hours of an 8 hour contract.
		if got := len(store.settled(btc, start)); got != 24 {
			t.Errorf("%d BTC settlements stored, want 24", got)
		}
		if got := store.counts(); got != [4]int{3, 3, 0, 0} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}
	})
}

// The fallback read of a contract can fall just after its funding time, before
// the venue has published: the read for that time still follows.
func TestAReadThatIsTooEarlyDoesNotReplaceTheOneAfterTheFundingTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		venue := &fakeVenue{publishAfter: 20 * time.Second}
		k := startKeeper(t, "bybit", venue, newFakeStore())
		// Listed so that the fallback read is due 10 s after the 16:00 funding.
		added := 16*time.Hour + 10*time.Second - maxHistoryAge
		after(added)
		k.setMarkets([]domain.Market{perp(btc)})
		synctest.Wait()
		k.observe(funding(btc, start.Add(16*time.Hour)))
		after(10 * time.Hour)

		got := venue.readsOf(btc, start)
		want := []time.Duration{added, 16*time.Hour + 10*time.Second, 16*time.Hour + time.Minute}
		if len(got) < 3 || !slices.Equal(got[:3], want) {
			t.Errorf("read at %v, want %v", got, want)
		}
	})
}

func TestEachFundingTimeIsFollowedByARead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		venue, store := &fakeVenue{}, newFakeStore()
		k := startKeeper(t, "bybit", venue, store, perp(btc))
		k.observe(funding(btc, start.Add(8*time.Hour)))
		after(time.Second)

		after(8*time.Hour + 30*time.Second)
		if got := venue.readsOf(btc, start); len(got) != 1 {
			t.Fatalf("read at %v before the delay had passed", got)
		}
		k.observe(funding(btc, start.Add(16*time.Hour))) // the venue's snapshot moved on first
		after(time.Minute)
		after(8 * time.Hour)
		// The venue moves the contract to 1 hour, and says so before 17:00.
		venue.set(func() { venue.every = time.Hour })
		k.observe(funding(btc, start.Add(17*time.Hour)))
		after(time.Hour)

		want := []time.Duration{0, 8*time.Hour + time.Minute, 16*time.Hour + time.Minute, 17*time.Hour + time.Minute}
		if got := venue.readsOf(btc, start); !slices.Equal(got, want) {
			t.Errorf("read at %v, want %v", got, want)
		}
		if got := store.settled(btc, start); got[len(got)-1] != 17*time.Hour {
			t.Errorf("the last settlement stored is at %v", got[len(got)-1])
		}
	})
}

func TestAContractWithNoFundingTimeIsStillReadAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		venue := &fakeVenue{}
		startKeeper(t, "bybit", venue, newFakeStore(), perp(btc))
		after(18 * time.Hour)
		want := []time.Duration{0, maxHistoryAge, 2 * maxHistoryAge}
		if got := venue.readsOf(btc, start); !slices.Equal(got, want) {
			t.Errorf("read at %v, want %v", got, want)
		}
	})
}

func TestASettlementNotYetPublishedIsAskedForAgain(t *testing.T) {
	for _, tt := range []struct {
		name         string
		publishAfter time.Duration
		reads        []time.Duration // after the funding time
		stored       bool
	}{
		{"published late", 4 * time.Minute, []time.Duration{time.Minute, 3 * time.Minute, 6*time.Minute + 14*time.Second}, true},
		{"never published", 100 * time.Hour, []time.Duration{time.Minute, 3 * time.Minute, 6*time.Minute + 14*time.Second, 11*time.Minute + 28*time.Second}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				venue, store := &fakeVenue{}, newFakeStore()
				k := startKeeper(t, "bybit", venue, store, perp(btc))
				after(time.Second)
				venue.set(func() { venue.publishAfter = tt.publishAfter })
				k.observe(funding(btc, start.Add(8*time.Hour)))
				after(8*time.Hour + time.Hour)

				var got []time.Duration
				for _, at := range venue.readsOf(btc, start)[1:] {
					got = append(got, at-8*time.Hour)
				}
				if !slices.Equal(got, tt.reads) {
					t.Errorf("read %v after the funding time, want %v", got, tt.reads)
				}
				if has := slices.Contains(store.settled(btc, start), 8*time.Hour); has != tt.stored {
					t.Errorf("the 08:00 settlement stored = %v", has)
				}
			})
		})
	}
}

func TestACoverageThatIsGoneIsReadAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		venue, store := &fakeVenue{}, newFakeStore()
		startKeeper(t, "bybit", venue, store, perp(btc), perp(eth))
		after(time.Hour)

		store.flush()
		after(historyCheckEvery)

		for _, symbol := range []string{btc, eth} {
			if got := venue.readsOf(symbol, start); len(got) != 2 || got[1] < time.Hour || got[1] > time.Hour+historyCheckEvery {
				t.Errorf("%s read at %v, want again within %s of the flush", symbol, got, historyCheckEvery)
			}
			if c := store.get(symbol); c.Through.IsZero() {
				t.Errorf("%s has no coverage after the flush", symbol)
			}
		}
		after(historyCheckEvery)
		if got := store.counts(); got != [4]int{2, 2, 0, 0} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}
	})
}

func TestARefusalPausesTheVenueAndBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		venue, store := &fakeVenue{}, newFakeStore()
		refusals := 3
		venue.fail = func(string) error {
			if refusals > 0 {
				refusals--
				return ccxt.RateLimitExceeded("429 too many")
			}
			return nil
		}
		startKeeper(t, "bybit", venue, store, perp(btc), perp(eth))
		after(5 * time.Second)
		if got := venue.count(); got != 1 {
			t.Fatalf("%d reads within 5s of a refusal, want the venue left alone", got)
		}
		if got := store.counts(); got != [4]int{2, 0, 2, 0} {
			t.Errorf("tracked, complete, pending, errors = %v: a refusal is not a contract's failure", got)
		}
		after(time.Minute)

		var at []time.Duration
		for _, r := range venue.reads {
			at = append(at, r.at.Sub(start).Round(time.Second))
		}
		// 10 s, then times math.Phi each time; then the venue takes both.
		want := []time.Duration{0, 10 * time.Second, 26 * time.Second, 52 * time.Second, 52 * time.Second}
		if !slices.Equal(at, want) {
			t.Errorf("reads at %v, want %v", at, want)
		}
		after(historyCheckEvery)
		if got := store.counts(); got != [4]int{2, 2, 0, 0} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}
	})
}

func TestAFailedReadIsRecordedAndRetriedWithBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		venue, store := &fakeVenue{}, newFakeStore()
		broken := true
		venue.fail = func(symbol string) error {
			if symbol == btc && broken {
				return errors.New("connection reset")
			}
			return nil
		}
		startKeeper(t, "bybit", venue, store, perp(btc), perp(eth))
		after(6 * time.Minute)

		c := store.get(btc)
		if !c.Through.IsZero() || !strings.Contains(c.LastError, "connection reset") || c.LastErrorAt.IsZero() {
			t.Errorf("BTC coverage = %+v", c)
		}
		if store.get(eth).Through.IsZero() {
			t.Error("another contract's failure stopped ETH")
		}
		if got := store.counts(); got != [4]int{2, 1, 0, 1} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}
		venue.set(func() { broken = false })
		after(10 * time.Minute)

		m := time.Minute
		want := []time.Duration{0, m, 2*m + 37*time.Second, 5*m + 14*time.Second, 9*m + 28*time.Second}
		if got := venue.readsOf(btc, start); !slices.Equal(got, want) {
			t.Errorf("BTC read at %v, want %v", got, want)
		}
		if c := store.get(btc); c.LastError != "" || c.Through.IsZero() {
			t.Errorf("BTC coverage after it recovered = %+v", c)
		}
		if got := store.counts(); got != [4]int{2, 2, 0, 0} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}
	})
}

// The budgets hold over every request: of the backfill, of reads that take
// several pages, and of the peak after a funding time that all contracts share.
func TestNoVenueBudgetIsExceeded(t *testing.T) {
	for exchange, budget := range historyBudgets {
		t.Run(exchange, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				markets := perps(400)
				venue := &fakeVenue{pages: map[string]int{}}
				for _, m := range markets[:100] {
					venue.pages[m.Symbol] = 3
				}
				var reader interface {
					FundingSettlements(context.Context, string, time.Time, time.Time) ([]domain.FundingSettlement, error)
				} = venue
				if exchange == "binance" {
					venue.pages[""] = 30
					// Half are left out of the one call, to be read one by one.
					reader = allVenue{fakeVenue: venue, listed: symbolsOf(markets[:200])}
				}
				k := startKeeper(t, exchange, reader, newFakeStore(), markets...)
				for _, m := range markets {
					k.observe(funding(m.Symbol, start.Add(8*time.Hour)))
				}
				after(9 * time.Hour)

				if len(venue.requests) < 400 {
					t.Fatalf("only %d requests", len(venue.requests))
				}
				for i := budget.requests; i < len(venue.requests); i++ {
					if span := venue.requests[i].Sub(venue.requests[i-budget.requests]); span < budget.per {
						t.Fatalf("requests %d to %d, more than %d, within %s of %s",
							i-budget.requests, i, budget.requests, span, budget.per)
					}
				}
			})
		})
	}
}

func TestBinanceReadsEveryContractWithOneCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		markets := perps(40)
		newListing := perp("NEW/USDT:USDT")
		base := &fakeVenue{}
		venue := allVenue{fakeVenue: base, listed: symbolsOf(markets)}
		store := newFakeStore()
		k := startKeeper(t, "binance", venue, store, append(markets, newListing)...)
		k.observe(funding(markets[0].Symbol, start.Add(time.Hour)))
		after(time.Minute)

		// One call for the window, and one for the contract it did not name.
		if got := base.count(); got != 2 || base.reads[0].symbol != "" || base.reads[1].symbol != newListing.Symbol {
			t.Fatalf("reads = %+v", base.reads)
		}
		if r := base.reads[0]; r.since != r.until.Add(-historySpan) {
			t.Errorf("the first call read from %s to %s", r.since, r.until)
		}
		if got := store.counts(); got != [4]int{41, 41, 0, 0} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}

		// Then once an hour, whatever the funding times say.
		after(8*time.Hour + time.Minute)
		var at []time.Duration
		for _, r := range base.reads[2:] {
			if r.symbol != "" {
				t.Fatalf("%s was read on its own: %+v", r.symbol, r)
			}
			at = append(at, r.at.Sub(start).Round(time.Minute))
		}
		want := []time.Duration{}
		for h := time.Duration(1); h <= 8; h++ {
			want = append(want, h*time.Hour+time.Minute)
		}
		if !slices.Equal(at, want) {
			t.Errorf("hourly calls at %v, want %v", at, want)
		}
		// Each from 2 hours before the one before it ended.
		if first, second := base.reads[2], base.reads[3]; second.since != first.until.Add(-allOverlap) {
			t.Errorf("a call since %s follows one until %s", second.since, first.until)
		}
		if got := store.settled(markets[0].Symbol, start); got[len(got)-1] != 8*time.Hour {
			t.Errorf("the last settlement stored is at %v", got[len(got)-1])
		}
		// The contract the calls do not name goes on being covered: nothing paid.
		if c := store.get(newListing.Symbol); c.Through.Sub(start) < 8*time.Hour {
			t.Errorf("coverage of the unnamed contract ends at %v", c.Through.Sub(start))
		}
	})
}

// A span that does not reach back to what is stored is not added to it: the
// contract is read in full instead.
func TestAGapIsReadAgainAndNotClaimed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		markets := perps(31)
		base := &fakeVenue{}
		store := newFakeStore()
		startKeeper(t, "binance", allVenue{fakeVenue: base, listed: symbolsOf(markets)}, store, markets...)
		after(time.Minute)

		// The coverage of one contract falls behind.
		behind := markets[3].Symbol
		store.mu.Lock()
		c := store.coverage[behind]
		c.Through = start.Add(-24 * time.Hour)
		store.coverage[behind] = c
		store.mu.Unlock()

		after(time.Hour + time.Minute)
		got := base.readsOf(behind, start)
		if len(got) != 1 {
			t.Fatalf("%s read on its own at %v, want once", behind, got)
		}
		for _, r := range base.reads {
			if r.symbol == behind && r.since != r.until.Add(-historySpan) {
				t.Errorf("it was read from %s, not the whole window", r.since)
			}
		}
		if c := store.get(behind); !c.Through.After(start.Add(time.Hour)) {
			t.Errorf("coverage = %+v", c)
		}
	})
}

// A flush just before the hourly call leaves every contract without what that
// call would add to: they are read again with one call, not one by one.
func TestAFlushMetByTheHourlyReadIsReadWithOneCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		markets := perps(40)
		base := &fakeVenue{}
		store := newFakeStore()
		k := newHistoryKeeper("binance", allVenue{fakeVenue: base, listed: symbolsOf(markets)}, store,
			slog.New(slog.NewTextHandler(io.Discard, nil)))
		ctx := pacer.With(context.Background(), k.budget)
		k.setMarkets(markets)
		k.readAll(ctx, true)
		store.flush()
		k.readAll(ctx, false)
		for range markets {
			job, _ := k.next(time.Now())
			if job == nil {
				break
			}
			job(ctx)
		}

		if base.count() != 3 {
			t.Errorf("%d reads, want the first call, the hourly one and one for the window", base.count())
		}
		for _, r := range base.reads {
			if r.symbol != "" {
				t.Errorf("%s was read on its own", r.symbol)
			}
		}
		for _, m := range markets {
			if store.get(m.Symbol).Through.IsZero() {
				t.Errorf("%s has no coverage", m.Symbol)
			}
		}
	})
}

// A settlement the venue never made is not filled in.
func TestAHoleInTheVenuesHistoryStaysAHole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		hole := start.Add(-16 * time.Hour)
		venue, store := &fakeVenue{missing: map[int64]bool{hole.Unix(): true}}, newFakeStore()
		startKeeper(t, "bybit", venue, store, perp(btc))
		after(time.Minute)

		got := store.settled(btc, start)
		if len(got) != 23 || slices.Contains(got, -16*time.Hour) {
			t.Errorf("stored %v", got)
		}
	})
}

func TestAFailedFirstReadOfEveryContractIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		markets := perps(40)
		failures := 2
		base := &fakeVenue{fail: func(symbol string) error {
			if failures > 0 {
				failures--
				return errors.New("bad gateway")
			}
			return nil
		}}
		store := newFakeStore()
		startKeeper(t, "binance", allVenue{fakeVenue: base, listed: symbolsOf(markets)}, store, markets...)
		after(30 * time.Second)

		if got := store.counts(); got != [4]int{40, 0, 0, 40} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}
		after(10 * time.Minute)

		// Retried as the one call, never as 40.
		m := time.Minute
		want := []time.Duration{0, m, 2*m + 37*time.Second}
		if got := base.readsOf("", start); !slices.Equal(got, want) || base.count() != 3 {
			t.Errorf("calls for every contract at %v of %d reads, want %v", got, base.count(), want)
		}
		if got := store.counts(); got != [4]int{40, 40, 0, 0} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}
	})
}

func TestMarketsThatComeAndGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		venue, store := &fakeVenue{}, newFakeStore()
		k := startKeeper(t, "bybit", venue, store, perp(btc))
		after(time.Hour)

		k.setMarkets([]domain.Market{perp(eth)})
		after(24 * time.Hour)

		if got := venue.readsOf(eth, start); len(got) == 0 || got[0] != time.Hour {
			t.Errorf("a new listing was read at %v", got)
		}
		if got := venue.readsOf(btc, start); len(got) != 1 {
			t.Errorf("a contract that left was read at %v", got)
		}
		if got := store.counts(); got != [4]int{1, 1, 0, 0} {
			t.Errorf("tracked, complete, pending, errors = %v", got)
		}
	})
}

// History is kept of the perpetuals a venue can still pay on, in the asset its
// contracts settle in: USDC on Hyperliquid and USDT elsewhere.
func TestHistoryTrackedFollowsTheVenuesSettleAsset(t *testing.T) {
	market := func(venue, asset string) domain.Market {
		return domain.Market{ExchangeID: venue, QuoteAsset: asset, SettleAsset: asset,
			MarketType: domain.MarketTypePerpetual, TradingStatus: domain.TradingStatusTrading}
	}
	for _, tc := range []struct {
		venue, asset string
		want         bool
	}{
		{"hyperliquid", "USDC", true},
		{"hyperliquid", "USDT", false},
		{"okx", "USDT", true},
		{"okx", "USDC", false},
	} {
		if got := historyTracked(market(tc.venue, tc.asset)); got != tc.want {
			t.Errorf("%s %s: tracked %v, want %v", tc.venue, tc.asset, got, tc.want)
		}
	}
	// Hyperliquid's contracts priced in USDT settle in USDC (issue #339).
	shared := market("hyperliquid", "USDC")
	shared.QuoteAsset = "USDT"
	if !historyTracked(shared) {
		t.Error("a contract priced in USDT and settled in USDC is not tracked")
	}
	gone := market("hyperliquid", "USDC")
	gone.TradingStatus = domain.TradingStatusNotTrading
	if historyTracked(gone) {
		t.Error("a delisted contract is tracked")
	}
}
