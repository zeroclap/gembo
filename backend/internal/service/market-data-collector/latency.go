package marketdatacollector

import (
	"context"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/latency"
)

// WithLatencyLog logs, every interval, how long ticker updates took per exchange
// (issue #33). A zero interval leaves measurement off.
func WithLatencyLog(interval time.Duration) Option {
	return func(c *Collector) {
		if interval > 0 {
			c.timings, c.timingsEvery = latency.NewSet(), interval
		}
	}
}

// recordTicker records the stages of one ticker update: handling started at
// start and its Redis write ended at written.
func (c *Collector) recordTicker(t domain.Ticker, start, written time.Time) {
	// A price update of a venue with separate streams repeats the quote it
	// already holds, so only an update that brought a quote says how long one
	// took to arrive.
	if !t.SourceTime.IsZero() && t.QuoteReceivedAt.Equal(t.ReceivedAt) {
		c.timings.Add("exchange_to_collector", t.ExchangeID, t.QuoteReceivedAt.Sub(t.SourceTime))
	}
	c.timings.Add("collector_queue", t.ExchangeID, start.Sub(t.ReceivedAt))
	c.timings.Add("redis_write", t.ExchangeID, written.Sub(start))
}

// logLatency writes the summaries every interval and once more on shutdown.
func (c *Collector) logLatency(ctx context.Context) {
	ticker := time.NewTicker(c.timingsEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.timings.Log(c.logger)
			return
		case <-ticker.C:
			c.timings.Log(c.logger)
		}
	}
}
