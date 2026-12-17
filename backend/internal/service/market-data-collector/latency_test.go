package marketdatacollector

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/hook"
	"github.com/zeroclap/gembo/internal/pkg/latency"
)

func TestTheStagesOfAnUpdateAreRecordedWhereTheyHappen(t *testing.T) {
	c := &Collector{}
	WithLatencyLog(time.Minute)(c)
	received := time.Now()
	start := received.Add(2 * time.Millisecond)
	written := start.Add(3 * time.Millisecond)
	quote := domain.Ticker{
		ExchangeID: "gate", SourceTime: received.Add(-100 * time.Millisecond),
		ReceivedAt: received, QuoteReceivedAt: received,
	}

	c.recordArrival(quote)
	c.recordStored(quote, start, written)
	// A price update repeats a quote received earlier: no arrival time from it.
	priceOnly := quote
	priceOnly.QuoteReceivedAt = received.Add(-4 * time.Second)
	c.recordArrival(priceOnly)
	c.recordStored(priceOnly, start, written)

	got := map[string]time.Duration{}
	counts := map[string]int{}
	for _, m := range c.timings.Flush() {
		got[m.Stage], counts[m.Stage] = m.Max, m.Count
	}
	want := map[string]time.Duration{
		"exchange_to_collector": 100 * time.Millisecond,
		"collector_queue":       2 * time.Millisecond,
		"redis_write":           3 * time.Millisecond,
	}
	for stage, d := range want {
		if got[stage] != d {
			t.Errorf("%s = %s, want %s", stage, got[stage], d)
		}
	}
	if counts["exchange_to_collector"] != 1 || counts["collector_queue"] != 2 {
		t.Errorf("counts = %v", counts)
	}
}

func TestLatencyLogIsOffByDefaultAndAtZero(t *testing.T) {
	c := &Collector{}
	WithLatencyLog(0)(c)
	if c.timings != nil {
		t.Fatal("zero interval turned measurement on")
	}
	c.recordArrival(domain.Ticker{})                        // must not panic
	c.recordStored(domain.Ticker{}, time.Now(), time.Now()) // must not panic
}

func TestTheBacklogIsTheNumberOfUpdatesEachBatchHeld(t *testing.T) {
	c := New(nil, &tickerSink{}, nil, hook.NoopEmitter{}, slog.New(slog.NewTextHandler(io.Discard, nil)), domain.MarketFilter{}, WithLatencyLog(time.Minute))
	one := batch[domain.Ticker]{items: make([]domain.Ticker, 1)}
	five := batch[domain.Ticker]{items: make([]domain.Ticker, 5)}

	c.storeTickers(context.Background(), "okx", one)
	c.storeTickers(context.Background(), "okx", five)
	c.storeTickers(context.Background(), "okx", five)

	got := c.timings.FlushLevels()
	want := latency.LevelSummary{Stage: "collector_backlog", Scope: "okx", Count: 3, P50: 5, P95: 5, P99: 5, Max: 5}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("levels = %+v, want [%+v]", got, want)
	}
}

func TestEveryExchangeReportsSupersededEvenIfItDroppedNothing(t *testing.T) {
	reg := base.NewRegistry()
	reg.Register(&streamVenue{id: "okx"})
	reg.Register(&streamVenue{id: "bybit"})
	c := New(reg, &tickerSink{}, nil, hook.NoopEmitter{}, slog.New(slog.NewTextHandler(io.Discard, nil)), domain.MarketFilter{}, WithLatencyLog(time.Minute))
	c.recordSuperseded("okx", 7)

	c.reportSuperseded(time.Now())

	got := c.timings.FlushCounts()
	if len(got) != 2 || got[0].Scope != "bybit" || got[1].Scope != "okx" {
		t.Fatalf("counts = %+v, want one for bybit and one for okx", got)
	}
	// The report adds nothing: it only makes the line appear.
	for _, m := range got {
		want := map[string]int{"bybit": 0, "okx": 7}[m.Scope]
		if m.Stage != "superseded" || m.Total != want {
			t.Errorf("%s: %+v, want superseded = %d", m.Scope, m, want)
		}
	}
}

func TestTheLatencyLogShowsSupersededAndTheBacklog(t *testing.T) {
	var out bytes.Buffer
	reg := base.NewRegistry()
	reg.Register(&streamVenue{id: "okx"})
	c := New(reg, &tickerSink{}, nil, hook.NoopEmitter{}, slog.New(slog.NewJSONHandler(&out, nil)), domain.MarketFilter{}, WithLatencyLog(time.Hour))
	c.recordBacklog("okx", 3)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the final log, on shutdown
	c.logLatency(ctx)

	for _, want := range []string{
		`"msg":"latency","stage":"collector_backlog","scope":"okx","count":1,"p50":3`,
		`"msg":"latency","stage":"superseded","scope":"okx","count":0,"per_second":0,"peak_per_second":0`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log lacks %s:\n%s", want, out.String())
		}
	}
}

func TestMeasuringIsOffWithoutALatencyLog(t *testing.T) {
	c := &Collector{}
	c.recordBacklog("okx", 3) // must not panic
	c.reportSuperseded(time.Now())
}
