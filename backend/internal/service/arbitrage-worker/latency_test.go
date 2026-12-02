package arbitrageworker

import (
	"context"
	"errors"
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

func (f *fakeStore) SetArbitrage(context.Context, domain.Arbitrage) error { return f.writeErr }

func (f *fakeStore) ListTickers(context.Context, string) ([]domain.Ticker, error) {
	time.Sleep(time.Millisecond)
	return nil, nil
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
	if err := tm.SetArbitrage(ctx, spreadWith(t0.Add(-9*time.Second), t0.Add(-time.Second))); err != nil {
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
	if err := tm.SetArbitrage(ctx, spreadWith(fresh, t0.Add(-time.Second))); err != nil {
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
	if err := tm.SetArbitrage(ctx, spreadWith(fresh, t0.Add(-time.Second))); err != nil {
		t.Fatal(err)
	}
	if m, ok := summaries(tm.set.Flush())["exchange_to_opportunity|spread bybit-okx"]; ok {
		t.Fatalf("repeated quotes counted: %+v", m)
	}
}

func TestTimingsIgnoresAFailedWrite(t *testing.T) {
	boom := errors.New("boom")
	tm := NewTimings(&fakeStore{writeErr: boom}, time.Minute)

	err := tm.SetArbitrage(context.Background(), spreadWith(time.Now(), time.Now()))

	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the store's", err)
	}
	if got := tm.set.Flush(); len(got) != 0 {
		t.Fatalf("failed write measured: %+v", got)
	}
}

func TestTimingsSplitsAPhaseIntoLoadComputeAndWrite(t *testing.T) {
	tm := NewTimings(&fakeStore{}, time.Minute)
	start := time.Now()
	if _, err := tm.ListTickers(context.Background(), "bybit"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)

	tm.phase("funding", start)
	total := time.Since(start)

	got := summaries(tm.set.Flush())
	load, compute, write := got["funding_load|worker"], got["funding_compute|worker"], got["funding_write|worker"]
	if load.Max < time.Millisecond || compute.Max < time.Millisecond || write.Max != 0 {
		t.Fatalf("load=%s compute=%s write=%s", load.Max, compute.Max, write.Max)
	}
	if sum := load.Max + compute.Max + write.Max; sum > total {
		t.Fatalf("parts %s exceed the phase %s", sum, total)
	}
	if tm.load != 0 || tm.write != 0 {
		t.Fatalf("counters not reset: load=%s write=%s", tm.load, tm.write)
	}
}

func TestTimingsOffAndNilMeasureNothing(t *testing.T) {
	off := NewTimings(&fakeStore{}, 0)
	if err := off.SetArbitrage(context.Background(), spreadWith(time.Now(), time.Now())); err != nil {
		t.Fatal(err)
	}
	off.cycleStarted(time.Now(), time.Now())
	off.phase("spread", time.Now())
	off.cycleDone(time.Now())
	if len(off.seen) != 0 || off.load != 0 || off.write != 0 {
		t.Fatalf("off Timings kept state: %d seen, load %s, write %s", len(off.seen), off.load, off.write)
	}

	var none *Timings // a Worker built without WithTimings
	none.cycleStarted(time.Now(), time.Now())
	none.phase("spread", time.Now())
	none.cycleDone(time.Now())
	none.log(nil)
}
