// Package latency collects how long the stages between an exchange and an
// opportunity take and logs their percentiles once per interval (issue #33).
//
// Each record is one line with msg "latency": a stage, a scope (an exchange, or
// a strategy and venue pair), the number of samples and p50/p95/p99/max in
// milliseconds. internal/service/arbitrage-worker/README.md lists the stages.
//
// Two other kinds of stage log under the same msg (issue #254). A level is a
// number read now and then, such as the updates waiting to be stored: it has the
// same percentiles, without a unit and without the _ms suffix. A count is how
// many times something happened: its record has the total of the interval, the
// rate over it and the busiest second.
package latency

import (
	"cmp"
	"log/slog"
	"math"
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
	levels  map[series][]int
	counts  map[series]*tally
	since   time.Time        // when the counts of the interval began
	clock   func() time.Time // time.Now; a test sets its own
}

// tally is the events of one counted stage over the interval.
type tally struct {
	total   int
	seconds map[int64]int // events in each whole second, by Unix time
}

// NewSet returns an empty Set.
func NewSet() *Set {
	return &Set{
		samples: make(map[series][]time.Duration),
		levels:  make(map[series][]int),
		counts:  make(map[series]*tally),
		since:   time.Now(),
		clock:   time.Now,
	}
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

// AddLevel records one reading of stage in scope: a quantity that is counted and
// goes up and down, such as the updates waiting to be stored. It is summarised
// like a duration, by FlushLevels.
func (s *Set) AddLevel(stage, scope string, n int) {
	if s == nil {
		return
	}
	k := series{stage, scope}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.levels[k] = append(s.levels[k], n)
}

// Count records n events of stage in scope at time at. Zero events still
// register the stage for this interval, so that a counter that did not move is
// reported as 0 rather than left out.
func (s *Set) Count(stage, scope string, n int, at time.Time) {
	if s == nil {
		return
	}
	k := series{stage, scope}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.counts[k]
	if t == nil {
		t = &tally{seconds: make(map[int64]int)}
		s.counts[k] = t
	}
	t.total += n
	if n != 0 {
		t.seconds[at.Unix()] += n
	}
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

// LevelSummary is the distribution of one level in one scope.
type LevelSummary struct {
	Stage, Scope       string
	Count              int // readings
	P50, P95, P99, Max int
}

// FlushLevels returns the summaries of the levels read since the last call,
// ordered by stage and scope, and starts over.
func (s *Set) FlushLevels() []LevelSummary {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	levels := s.levels
	s.levels = make(map[series][]int, len(levels))
	s.mu.Unlock()

	out := make([]LevelSummary, 0, len(levels))
	for k, v := range levels {
		slices.Sort(v)
		out = append(out, LevelSummary{
			Stage: k.stage,
			Scope: k.scope,
			Count: len(v),
			P50:   percentile(v, 50),
			P95:   percentile(v, 95),
			P99:   percentile(v, 99),
			Max:   v[len(v)-1],
		})
	}
	slices.SortFunc(out, func(a, b LevelSummary) int {
		return cmp.Or(cmp.Compare(a.Stage, b.Stage), cmp.Compare(a.Scope, b.Scope))
	})
	return out
}

// CountSummary is what one counted stage did in one scope over the interval.
type CountSummary struct {
	Stage, Scope  string
	Total         int
	PerSecond     float64 // Total over the time since the last flush
	PeakPerSecond int     // events in the busiest whole second
}

// FlushCounts returns what the counted stages did since the last call, ordered
// by stage and scope, and starts over.
func (s *Set) FlushCounts() []CountSummary {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	counts, since := s.counts, s.since
	now := s.clock()
	s.counts = make(map[series]*tally, len(counts))
	s.since = now
	s.mu.Unlock()

	elapsed := now.Sub(since).Seconds()
	out := make([]CountSummary, 0, len(counts))
	for k, t := range counts {
		c := CountSummary{Stage: k.stage, Scope: k.scope, Total: t.total}
		if elapsed > 0 {
			c.PerSecond = float64(t.total) / elapsed
		}
		for _, n := range t.seconds {
			c.PeakPerSecond = max(c.PeakPerSecond, n)
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b CountSummary) int {
		return cmp.Or(cmp.Compare(a.Stage, b.Stage), cmp.Compare(a.Scope, b.Scope))
	})
	return out
}

// Log flushes the Set and writes one record per summary.
func (s *Set) Log(logger *slog.Logger) {
	for _, m := range s.FlushLevels() {
		logger.Info("latency",
			"stage", m.Stage,
			"scope", m.Scope,
			"count", m.Count,
			"p50", m.P50,
			"p95", m.P95,
			"p99", m.P99,
			"max", m.Max,
		)
	}
	for _, m := range s.FlushCounts() {
		logger.Info("latency",
			"stage", m.Stage,
			"scope", m.Scope,
			"count", m.Total,
			"per_second", math.Round(m.PerSecond*100)/100,
			"peak_per_second", m.PeakPerSecond,
		)
	}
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
func percentile[T int | time.Duration](sorted []T, p int) T {
	rank := (p*len(sorted) + 99) / 100
	return sorted[max(rank, 1)-1]
}

func millis(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}
