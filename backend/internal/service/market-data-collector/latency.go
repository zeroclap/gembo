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

// recordArrival records how long a quote took to reach the adapter, for every
// update the adapter sends: an update that is replaced before it is stored still
// says how late the venue's quotes are.
func (c *Collector) recordArrival(t domain.Ticker) {
	// A price update of a venue with separate streams repeats the quote it
	// already holds, so only an update that brought a quote says how long one
	// took to arrive.
	if !t.SourceTime.IsZero() && t.QuoteReceivedAt.Equal(t.ReceivedAt) {
		c.timings.Add("exchange_to_collector", t.ExchangeID, t.QuoteReceivedAt.Sub(t.SourceTime))
	}
}

// recordStored records the stages of one stored ticker: its batch was taken at
// start, which is when the collector began to handle it, and its Redis write
// ended at written. The batch is one pipeline, so every ticker in it waited for
// the whole write.
func (c *Collector) recordStored(t domain.Ticker, start, written time.Time) {
	c.timings.Add("collector_queue", t.ExchangeID, start.Sub(t.ReceivedAt))
	c.timings.Add("redis_write", t.ExchangeID, written.Sub(start))
}

// recordBacklog records how many updates of exchangeID were waiting to be stored
// when the writer took them, one reading for each batch (issue #254, #248). The
// adapter's channel is always drained, so what waits is at most one update of
// each symbol: a reading near the venue's number of symbols means every write
// finds everything changed, and the writer is not keeping up with the venue.
func (c *Collector) recordBacklog(exchangeID string, waiting int) {
	c.timings.AddLevel("collector_backlog", exchangeID, waiting)
}

// recordSuperseded counts the updates of exchangeID that a newer update of the
// same symbol replaced before they were stored, tickers and funding rates both.
// A batch that replaced none counts 0, so that the line is there.
func (c *Collector) recordSuperseded(exchangeID string, n int) {
	c.timings.Count("superseded", exchangeID, n, time.Now())
}

// reportSuperseded makes every exchange report the line, 0 for one that dropped
// nothing since the last report: a venue that sent no update in the interval
// would otherwise be left out, and look the same as one that is not measured.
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
