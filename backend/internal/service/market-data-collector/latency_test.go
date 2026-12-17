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

func TestRecordTickerSplitsTheStagesOfAnUpdate(t *testing.T) {
	c := &Collector{}
	WithLatencyLog(time.Minute)(c)
	received := time.Now()
	start := received.Add(2 * time.Millisecond)
	written := start.Add(3 * time.Millisecond)
	quote := domain.Ticker{
		ExchangeID: "gate", SourceTime: received.Add(-100 * time.Millisecond),
		ReceivedAt: received, QuoteReceivedAt: received,
	}

	c.recordTicker(quote, start, written)
	// A price update repeats a quote received earlier: no arrival time from it.
	priceOnly := quote
	priceOnly.QuoteReceivedAt = received.Add(-4 * time.Second)
	c.recordTicker(priceOnly, start, written)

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
	c.recordTicker(domain.Ticker{}, time.Now(), time.Now()) // must not panic
}

func TestTheBacklogBehindEachUpdateIsRecorded(t *testing.T) {
	ch := make(chan domain.Ticker, 8)
	for range 5 {
		ch <- domain.Ticker{ExchangeID: "okx", Symbol: "BTC/USDT:USDT"}
	}
	close(ch)
	sink := &tickerSink{}
	c := New(nil, sink, nil, hook.NoopEmitter{}, slog.New(slog.NewTextHandler(io.Discard, nil)), domain.MarketFilter{}, WithLatencyLog(time.Minute))

	err := c.subscribeToTickers(context.Background(), &streamVenue{id: "okx", tickers: ch}, []string{"BTC/USDT:USDT"})
	if err != nil {
		t.Fatal(err)
	}

	// The first update is taken with four behind it, the last with none.
	got := c.timings.FlushLevels()
	want := latency.LevelSummary{Stage: "collector_backlog", Scope: "okx", Count: 5, P50: 2, P95: 4, P99: 4, Max: 4}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("levels = %+v, want [%+v]", got, want)
	}
	if sink.stored != 5 {
		t.Fatalf("stored %d tickers, want 5: measuring changed what is stored", sink.stored)
	}
}

func TestEveryExchangeReportsSupersededAsZero(t *testing.T) {
	reg := base.NewRegistry()
	reg.Register(&streamVenue{id: "okx"})
	reg.Register(&streamVenue{id: "bybit"})
	c := New(reg, &tickerSink{}, nil, hook.NoopEmitter{}, slog.New(slog.NewTextHandler(io.Discard, nil)), domain.MarketFilter{}, WithLatencyLog(time.Minute))

	c.reportSuperseded(time.Now())

	got := c.timings.FlushCounts()
	if len(got) != 2 || got[0].Scope != "bybit" || got[1].Scope != "okx" {
		t.Fatalf("counts = %+v, want one for bybit and one for okx", got)
	}
	for _, m := range got {
		if m.Stage != "superseded" || m.Total != 0 {
			t.Errorf("%s: %+v, want superseded = 0 until the collector drops updates (#248)", m.Scope, m)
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
