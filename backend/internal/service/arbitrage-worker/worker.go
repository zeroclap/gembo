// Package arbitrageworker subscribes to Redis Pub/Sub events (ticker and
// funding rate updates) and recomputes arbitrage opportunities on change.
package arbitrageworker

import (
	"context"
	"log/slog"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
)

const debounceInterval = 2 * time.Second

// Worker recomputes funding and spread arbitrage whenever market data changes.
type Worker struct {
	calc        *arbitrage.Calculator
	spreadCalc  *arbitrage.SpreadCalculator
	exchangeIDs []string
	redis       *goredis.Client
	logger      *slog.Logger
	timings     *Timings // nil measures nothing
}

// Option configures a Worker.
type Option func(*Worker)

// WithTimings measures each recompute with t, which must be the store the
// calculators were built on.
func WithTimings(t *Timings) Option {
	return func(w *Worker) { w.timings = t }
}

// New creates a Worker.
func New(
	rc *goredis.Client,
	calc *arbitrage.Calculator,
	spreadCalc *arbitrage.SpreadCalculator,
	exchangeIDs []string,
	logger *slog.Logger,
	opts ...Option,
) *Worker {
	w := &Worker{
		calc:        calc,
		spreadCalc:  spreadCalc,
		exchangeIDs: exchangeIDs,
		redis:       rc,
		logger:      logger,
	}
	for _, o := range opts {
		o(w)
	}
	return w
}

// Run subscribes to Redis Pub/Sub channels and triggers recomputation on
// debounced events. Blocks until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) error {
	pubsub := w.redis.PSubscribe(ctx,
		"gembo:*:ticker:updates",
		"gembo:*:funding:updates",
	)
	defer pubsub.Close()

	ch := pubsub.Channel()

	timer := time.NewTimer(debounceInterval)
	timer.Stop()

	pending := false
	var firstEvent time.Time

	var logTimings <-chan time.Time // stays nil, so never fires, when not measuring
	if w.timings.enabled() {
		t := time.NewTicker(w.timings.every)
		defer t.Stop()
		logTimings = t.C
	}

	for {
		select {
		case <-ctx.Done():
			timer.Stop()
			w.timings.log(w.logger)
			return ctx.Err()

		case <-logTimings:
			w.timings.log(w.logger)

		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			w.logger.Debug("pubsub event", "channel", msg.Channel)
			if !pending {
				firstEvent = time.Now()
				timer.Reset(debounceInterval)
				pending = true
			}

		case <-timer.C:
			pending = false
			start := time.Now()
			w.timings.cycleStarted(firstEvent, start)
			if err := w.calc.Recompute(ctx, w.exchangeIDs); err != nil {
				w.logger.Warn("funding recompute failed", "error", err)
			}
			w.timings.phase("funding", start)
			spreadStart := time.Now()
			if err := w.spreadCalc.Recompute(ctx, w.exchangeIDs); err != nil {
				w.logger.Warn("spread recompute failed", "error", err)
			}
			w.timings.phase("spread", spreadStart)
			w.timings.cycleDone(start)
			w.logger.Debug("recompute done", "duration", time.Since(start))
		}
	}
}
