// Package latency collects how long the stages between an exchange and an
// opportunity take and logs their percentiles once per interval (issue #33).
//
// Each record is one line with msg "latency": a stage, a scope (an exchange, or
// a strategy and venue pair), the number of samples and p50/p95/p99/max in
// milliseconds. internal/service/arbitrage-worker/README.md lists the stages.
package latency

import (
	"cmp"
	"log/slog"
	"os"
	"slices"
	"sync"
	"time"
)

// DefaultInterval is how often summaries are logged.
const DefaultInterval = time.Minute

// IntervalFromEnv reads LATENCY_LOG_INTERVAL, a Go duration. Zero or a negative
// value turns the summaries off; unset or unreadable means DefaultInterval.
func IntervalFromEnv() time.Duration {
	v := os.Getenv("LATENCY_LOG_INTERVAL")
	if v == "" {
		return DefaultInterval
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return DefaultInterval
	}
	return max(d, 0)
}

type series struct{ stage, scope string }

// Set holds the samples of the current interval. It is safe for concurrent use,
// and a nil Set discards everything, which is how measurement is turned off.
type Set struct {
	mu      sync.Mutex
	samples map[series][]time.Duration
}

// NewSet returns an empty Set.
func NewSet() *Set {
	return &Set{samples: make(map[series][]time.Duration)}
}

// Add records one duration of stage in scope.
func (s *Set) Add(stage, scope string, d time.Duration) {
	if s == nil {
		return
	}
	k := series{stage, scope}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.samples[k] = append(s.samples[k], d)
}

// Summary is the distribution of one stage in one scope.
type Summary struct {
	Stage, Scope       string
	Count              int
	P50, P95, P99, Max time.Duration
}

// Flush returns the summaries of what was added since the last Flush, ordered by
// stage and scope, and starts over.
func (s *Set) Flush() []Summary {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	samples := s.samples
	s.samples = make(map[series][]time.Duration, len(samples))
	s.mu.Unlock()

	out := make([]Summary, 0, len(samples))
	for k, v := range samples {
		slices.Sort(v)
		out = append(out, Summary{
			Stage: k.stage,
			Scope: k.scope,
			Count: len(v),
			P50:   percentile(v, 50),
			P95:   percentile(v, 95),
			P99:   percentile(v, 99),
			Max:   v[len(v)-1],
		})
	}
	slices.SortFunc(out, func(a, b Summary) int {
		return cmp.Or(cmp.Compare(a.Stage, b.Stage), cmp.Compare(a.Scope, b.Scope))
	})
	return out
}

// Log flushes the Set and writes one record per summary.
func (s *Set) Log(logger *slog.Logger) {
	for _, m := range s.Flush() {
		logger.Info("latency",
			"stage", m.Stage,
			"scope", m.Scope,
			"count", m.Count,
			"p50_ms", millis(m.P50),
			"p95_ms", millis(m.P95),
			"p99_ms", millis(m.P99),
			"max_ms", millis(m.Max),
		)
	}
}

// percentile is the nearest-rank percentile of sorted, non-empty values.
func percentile(sorted []time.Duration, p int) time.Duration {
	rank := (p*len(sorted) + 99) / 100
	return sorted[max(rank, 1)-1]
}

func millis(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}
