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

// recordBacklog records how many updates of exchangeID still wait on the
// adapter's channel behind the one the collector has just taken off it
// (issue #254). The channel holds 256, and an adapter that finds it full waits
// for the collector, so a backlog that reaches that is a venue's stream held up
// behind quotes that are already out of date.
func (c *Collector) recordBacklog(exchangeID string, waiting int) {
	c.timings.AddLevel("collector_backlog", exchangeID, waiting)
}

// reportSuperseded adds, for every exchange, the updates the collector dropped
// since the last report because a newer one of the same symbol had arrived. It
// drops none yet (issue #248), so each exchange reports 0; the line is there so
// that the day one is dropped, it shows, and so that the number is already in
// the baseline.
func (c *Collector) reportSuperseded(now time.Time) {
	if c.registry == nil {
		return
	}
	for _, id := range c.registry.IDs() {
		c.timings.Count("superseded", id, 0, now)
	}
}

// logLatency writes the summaries every interval and once more on shutdown.
func (c *Collector) logLatency(ctx context.Context) {
	ticker := time.NewTicker(c.timingsEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			c.reportSuperseded(time.Now())
			c.timings.Log(c.logger)
			return
		case <-ticker.C:
			c.reportSuperseded(time.Now())
			c.timings.Log(c.logger)
		}
	}
}
