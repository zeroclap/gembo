package arbitrageworker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/latency"
	"github.com/zeroclap/gembo/internal/store"
)

// fakeStore implements only what Timings overrides.
type fakeStore struct {
	store.Store
	writeErr error
}

func (f *fakeStore) WriteArbitrage(context.Context, store.ArbitrageBatch) error { return f.writeErr }

// batchOf is a batch that stores each of rows.
func batchOf(rows ...domain.Arbitrage) store.ArbitrageBatch {
	return store.ArbitrageBatch{Set: rows}
}

func spreadWith(buy, sell time.Time) domain.Arbitrage {
	return domain.Arbitrage{
		Type: domain.ArbitrageTypeSpread, Symbol: "BTC/USDT:USDT", ExchangeA: "bybit", ExchangeB: "okx",
		Spread: &domain.SpreadArbitrage{
			BuyExchangeID: "okx", SellExchangeID: "bybit",
			BuyQuote:  domain.QuoteTimes{SourceTime: buy, ReceivedAt: buy.Add(100 * time.Millisecond)},
			SellQuote: domain.QuoteTimes{SourceTime: sell, ReceivedAt: sell.Add(100 * time.Millisecond)},
		},
	}
}

func summaries(s []latency.Summary) map[string]latency.Summary {
	out := map[string]latency.Summary{}
	for _, m := range s {
		out[m.Stage+"|"+m.Scope] = m
	}
	return out
}

func TestTimingsCountsAQuoteOnlyWhenItIsNew(t *testing.T) {
	tm := NewTimings(&fakeStore{}, time.Minute)
	t0 := time.Now()
	ctx := context.Background()

	// First sight of both sides: remembered, not counted.
	if err := tm.WriteArbitrage(ctx, batchOf(spreadWith(t0.Add(-9*time.Second), t0.Add(-time.Second)))); err != nil {
		t.Fatal(err)
	}
	got := summaries(tm.set.Flush())
	if m, ok := got["exchange_to_opportunity|spread bybit-okx"]; ok {
		t.Fatalf("first sight counted: %+v", m)
	}
	if m := got["quote_skew|spread bybit-okx"]; m.Count != 1 || m.Max != 8*time.Second {
		t.Fatalf("skew = %+v, want one sample of 8s", m)
	}

	// Only the buy side moved on, so only it is counted.
	fresh := time.Now().Add(-500 * time.Millisecond)
	if err := tm.WriteArbitrage(ctx, batchOf(spreadWith(fresh, t0.Add(-time.Second)))); err != nil {
		t.Fatal(err)
	}
	got = summaries(tm.set.Flush())
	e2o := got["exchange_to_opportunity|spread bybit-okx"]
	if e2o.Count != 1 || e2o.Max < 500*time.Millisecond || e2o.Max > 2*time.Second {
		t.Fatalf("exchange_to_opportunity = %+v, want one sample just over 500ms", e2o)
	}
	r2o := got["received_to_opportunity|spread bybit-okx"]
	if r2o.Count != 1 || r2o.Max != e2o.Max-100*time.Millisecond {
		t.Fatalf("received_to_opportunity = %+v, want 100ms less than %s", r2o, e2o.Max)
	}

	// The same quotes again add nothing.
	if err := tm.WriteArbitrage(ctx, batchOf(spreadWith(fresh, t0.Add(-time.Second)))); err != nil {
		t.Fatal(err)
	}
	if m, ok := summaries(tm.set.Flush())["exchange_to_opportunity|spread bybit-okx"]; ok {
		t.Fatalf("repeated quotes counted: %+v", m)
	}
}

func TestTimingsIgnoresAFailedWrite(t *testing.T) {
	boom := errors.New("boom")
	tm := NewTimings(&fakeStore{writeErr: boom}, time.Minute)

	err := tm.WriteArbitrage(context.Background(), batchOf(spreadWith(time.Now(), time.Now())))

	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the store's", err)
	}
	if got := tm.set.Flush(); len(got) != 0 {
		t.Fatalf("failed write measured: %+v", got)
	}
}

func TestTimingsSplitsAPassIntoComputeAndWriteOfEachStrategy(t *testing.T) {
	tm := NewTimings(&fakeStore{}, time.Minute)
	start := time.Now()
	tm.computed(domain.ArbitrageTypeFunding, 3*time.Millisecond)
	tm.computed(domain.ArbitrageTypeSpread, 2*time.Millisecond)
	tm.computed(domain.ArbitrageTypeSpread, time.Millisecond) // a second symbol of the pass
	if err := tm.WriteArbitrage(context.Background(), batchOf(spreadWith(time.Now(), time.Now()))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)

	tm.passDone(start, 2)

	got := summaries(tm.set.Flush())
	if m := got["funding_compute|worker"]; m.Count != 1 || m.Max != 3*time.Millisecond {
		t.Errorf("funding_compute = %+v, want one sample of 3ms", m)
	}
	if m := got["spread_compute|worker"]; m.Count != 1 || m.Max != 3*time.Millisecond {
		t.Errorf("spread_compute = %+v, want the pass's two symbols added: one sample of 3ms", m)
	}
	if m := got["pass_write|worker"]; m.Count != 1 {
		t.Errorf("pass_write = %+v, want one sample: the pass wrote once", m)
	}
	if m := got["pass_total|worker"]; m.Count != 1 || m.Max < time.Millisecond {
		t.Errorf("pass_total = %+v, want one sample of at least 1ms", m)
	}
	levels := tm.set.FlushLevels()
	if len(levels) != 1 || levels[0].Stage != "pass_symbols" || levels[0].Max != 2 {
		t.Errorf("levels = %+v, want pass_symbols = 2", levels)
	}
	if len(tm.compute) != 0 || tm.write != 0 || tm.wrote {
		t.Fatalf("counters not reset: compute=%v write=%v", tm.compute, tm.write)
	}

	// The period is from the start of one pass to the start of the next.
	tm.passDone(start.Add(2*time.Second), 1)
	if m := summaries(tm.set.Flush())["pass_period|worker"]; m.Count != 1 || m.Max != 2*time.Second {
		t.Errorf("pass_period = %+v, want one sample of 2s", m)
	}
}

func TestTimingsOffAndNilMeasureNothing(t *testing.T) {
	off := NewTimings(&fakeStore{}, 0)
	if err := off.WriteArbitrage(context.Background(), batchOf(spreadWith(time.Now(), time.Now()))); err != nil {
		t.Fatal(err)
	}
	off.computed(domain.ArbitrageTypeFunding, time.Second)
	off.dirtyWait(time.Second)
	off.updateRead(true, time.Now())
	off.snapshotLoaded(time.Second)
	off.passDone(time.Now(), 3)
	off.quoteComputed("okx", quoteAt("BTC/USDT:USDT", time.Now()), time.Now())
	if len(off.seen) != 0 || len(off.read) != 0 || len(off.compute) != 0 || off.write != 0 || off.wrote {
		t.Fatalf("off Timings kept state: %d seen, %d read, %v compute, %v write", len(off.seen), len(off.read), off.compute, off.write)
	}

	var none *Timings // a Worker built without WithTimings
	none.computed(domain.ArbitrageTypeFunding, time.Second)
	none.dirtyWait(time.Second)
	none.updateRead(true, time.Now())
	none.snapshotLoaded(time.Second)
	none.passDone(time.Now(), 3)
	none.quoteComputed("okx", quoteAt("BTC/USDT:USDT", time.Now()), time.Now())
	none.log(nil)
	if none.enabled() {
		t.Fatal("a nil Timings measures")
	}
}

func quoteAt(symbol string, source time.Time) domain.Ticker {
	return domain.Ticker{ExchangeID: "okx", Symbol: symbol, SourceTime: source}
}

func TestTimingsMeasuresAQuotesAgeTheFirstTimeARecomputeUsesIt(t *testing.T) {
	now := time.Now()
	tm := NewTimings(&fakeStore{}, time.Minute)

	// The first use only remembers what it finds: those quotes may be older than
	// this process.
	tm.quoteComputed("okx", quoteAt("BTC/USDT:USDT", now.Add(-9*time.Second)), now)
	tm.quoteComputed("okx", quoteAt("ETH/USDT:USDT", now.Add(-9*time.Second)), now)
	if m, ok := summaries(tm.set.Flush())["quote_age_at_compute|okx"]; ok {
		t.Fatalf("first sight counted: %+v", m)
	}

	// BTC has a new quote, ETH has not, and a quote with no exchange time says
	// nothing about its age.
	tm.quoteComputed("okx", quoteAt("BTC/USDT:USDT", now.Add(-300*time.Millisecond)), now)
	tm.quoteComputed("okx", quoteAt("ETH/USDT:USDT", now.Add(-9*time.Second)), now)
	tm.quoteComputed("okx", quoteAt("SOL/USDT:USDT", time.Time{}), now)
	age := summaries(tm.set.Flush())["quote_age_at_compute|okx"]
	if age.Count != 1 || age.Max != 300*time.Millisecond {
		t.Fatalf("quote_age_at_compute = %+v, want one sample of 300ms", age)
	}

	// The same quotes used again are not counted again.
	tm.quoteComputed("okx", quoteAt("BTC/USDT:USDT", now.Add(-300*time.Millisecond)), now.Add(time.Second))
	if m, ok := summaries(tm.set.Flush())["quote_age_at_compute|okx"]; ok {
		t.Fatalf("a quote used twice was counted twice: %+v", m)
	}
}

func TestTimingsKeepsTheAgesOfEachExchangeApart(t *testing.T) {
	now := time.Now()
	tm := NewTimings(&fakeStore{}, time.Minute)
	tm.quoteComputed("okx", quoteAt("BTC/USDT:USDT", now.Add(-time.Second)), now)
	tm.quoteComputed("bybit", quoteAt("BTC/USDT:USDT", now.Add(-time.Second)), now)

	// The same symbol on another venue is its own contract: neither is taken for
	// the other's.
	tm.quoteComputed("okx", quoteAt("BTC/USDT:USDT", now.Add(-100*time.Millisecond)), now)

	got := summaries(tm.set.Flush())
	if got["quote_age_at_compute|okx"].Count != 1 {
		t.Errorf("okx = %+v, want one sample", got["quote_age_at_compute|okx"])
	}
	if m, ok := got["quote_age_at_compute|bybit"]; ok {
		t.Errorf("bybit = %+v, want none: its quote did not move", m)
	}
}

func TestTimingsCountsEachStoredOpportunityAsAWriteAndAPublish(t *testing.T) {
	fake := &fakeStore{}
	tm := NewTimings(fake, time.Minute)
	ctx := context.Background()
	// Three stored in one pipeline and a removal in another: a removal is a publish
	// and a removal, not a write.
	row := spreadWith(time.Now(), time.Now())
	if err := tm.WriteArbitrage(ctx, batchOf(row, row, row)); err != nil {
		t.Fatal(err)
	}
	gone := store.ArbitrageBatch{Remove: []store.ArbitrageRef{{Type: row.Type, Symbol: row.Symbol, ExchangeA: row.ExchangeA, ExchangeB: row.ExchangeB}}}
	if err := tm.WriteArbitrage(ctx, gone); err != nil {
		t.Fatal(err)
	}
	fake.writeErr = errors.New("boom")
	_ = tm.WriteArbitrage(ctx, batchOf(row, row)) // not stored: not counted

	got := map[string]int{}
	for _, c := range tm.set.FlushCounts() {
		got[c.Stage+"|"+c.Scope] = c.Total
	}
	for stage, want := range map[string]int{"opportunity_writes": 3, "opportunity_removals": 1, "opportunity_publishes": 4} {
		if got[stage+"|worker"] != want {
			t.Errorf("%s = %d, want %d (counts: %v)", stage, got[stage+"|worker"], want, got)
		}
	}
}

func TestTimingsLogSaysSoWhenNothingWasWritten(t *testing.T) {
	var out bytes.Buffer
	tm := NewTimings(&fakeStore{}, time.Minute)

	tm.log(slog.New(slog.NewJSONHandler(&out, nil)))

	for _, want := range []string{
		`"stage":"opportunity_writes","scope":"worker","count":0`,
		`"stage":"opportunity_removals","scope":"worker","count":0`,
		`"stage":"opportunity_publishes","scope":"worker","count":0`,
		`"stage":"updates","scope":"worker","count":0`,
		`"stage":"updates_unchanged","scope":"worker","count":0`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log lacks %s:\n%s", want, out.String())
		}
	}
}

func TestTimingsCountsUpdatesAndThoseThatChangedNothing(t *testing.T) {
	tm := NewTimings(&fakeStore{}, time.Minute)
	now := time.Now()
	tm.updateRead(true, now)
	tm.updateRead(false, now)
	tm.updateRead(false, now)
	tm.snapshotLoaded(40 * time.Millisecond)
	tm.dirtyWait(120 * time.Millisecond)

	got := map[string]int{}
	for _, c := range tm.set.FlushCounts() {
		got[c.Stage] = c.Total
	}
	if got["updates"] != 3 || got["updates_unchanged"] != 2 {
		t.Errorf("counts = %v, want 3 updates, 2 of them unchanged", got)
	}
	d := summaries(tm.set.Flush())
	if m := d["snapshot_load|worker"]; m.Count != 1 || m.Max != 40*time.Millisecond {
		t.Errorf("snapshot_load = %+v", m)
	}
	if m := d["dirty_wait|worker"]; m.Count != 1 || m.Max != 120*time.Millisecond {
		t.Errorf("dirty_wait = %+v", m)
	}
}
