package marketdatacollector

import (
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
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
