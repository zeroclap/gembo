package latency

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestFlushSummarisesPerStageAndScopeAndStartsOver(t *testing.T) {
	s := NewSet()
	for i := 100; i >= 1; i-- {
		s.Add("b_stage", "x", time.Duration(i)*time.Millisecond)
	}
	s.Add("a_stage", "y", 7*time.Millisecond)

	got := s.Flush()
	want := []Summary{
		{Stage: "a_stage", Scope: "y", Count: 1, P50: 7 * time.Millisecond, P95: 7 * time.Millisecond, P99: 7 * time.Millisecond, Max: 7 * time.Millisecond},
		{Stage: "b_stage", Scope: "x", Count: 100, P50: 50 * time.Millisecond, P95: 95 * time.Millisecond, P99: 99 * time.Millisecond, Max: 100 * time.Millisecond},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d summaries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("summary %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if again := s.Flush(); len(again) != 0 {
		t.Errorf("second flush = %+v, want nothing", again)
	}
}

func TestLogWritesMilliseconds(t *testing.T) {
	var buf bytes.Buffer
	s := NewSet()
	s.Add("redis_write", "bybit", 1500*time.Microsecond)

	s.Log(slog.New(slog.NewJSONHandler(&buf, nil)))

	for _, want := range []string{`"msg":"latency"`, `"stage":"redis_write"`, `"scope":"bybit"`, `"count":1`, `"p50_ms":1.5`, `"max_ms":1.5`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log %s lacks %s", buf.String(), want)
		}
	}
}

func TestNilSetDiscards(t *testing.T) {
	var s *Set
	s.Add("stage", "scope", time.Second)
	if got := s.Flush(); got != nil {
		t.Errorf("flush of a nil set = %+v, want nil", got)
	}
}

func TestIntervalFromEnv(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"":     DefaultInterval,
		"5m":   5 * time.Minute,
		"0":    0,
		"-1s":  0,
		"soon": DefaultInterval,
	} {
		t.Setenv("LATENCY_LOG_INTERVAL", value)
		if got := IntervalFromEnv(); got != want {
			t.Errorf("IntervalFromEnv(%q) = %s, want %s", value, got, want)
		}
	}
}

func TestFlushLevelsSummarisesReadingsPerStageAndScopeAndStartsOver(t *testing.T) {
	s := NewSet()
	for i := 100; i >= 1; i-- {
		s.AddLevel("collector_backlog", "okx", i)
	}
	s.AddLevel("collector_backlog", "bybit", 0)

	got := s.FlushLevels()
	want := []LevelSummary{
		{Stage: "collector_backlog", Scope: "bybit", Count: 1},
		{Stage: "collector_backlog", Scope: "okx", Count: 100, P50: 50, P95: 95, P99: 99, Max: 100},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d summaries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("summary %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if again := s.FlushLevels(); len(again) != 0 {
		t.Errorf("second flush = %+v, want nothing", again)
	}
	// A level is not a duration: the two are flushed apart.
	if d := s.Flush(); len(d) != 0 {
		t.Errorf("levels came out as durations: %+v", d)
	}
}

func TestFlushCountsGivesTotalRateAndBusiestSecond(t *testing.T) {
	s := NewSet()
	t0 := time.Unix(1_700_000_000, 0)
	s.since = t0
	s.clock = func() time.Time { return t0.Add(10 * time.Second) }

	s.Count("opportunity_writes", "worker", 3, t0.Add(100*time.Millisecond))
	s.Count("opportunity_writes", "worker", 1, t0.Add(900*time.Millisecond)) // the same second
	s.Count("opportunity_writes", "worker", 4, t0.Add(5*time.Second))
	s.Count("superseded", "okx", 0, t0)

	got := s.FlushCounts()
	want := []CountSummary{
		{Stage: "opportunity_writes", Scope: "worker", Total: 8, PerSecond: 0.8, PeakPerSecond: 4},
		{Stage: "superseded", Scope: "okx"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d summaries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("summary %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// The next interval starts at the flush, and nothing is carried over.
	s.clock = func() time.Time { return t0.Add(14 * time.Second) }
	s.Count("opportunity_writes", "worker", 2, t0.Add(11*time.Second))
	got = s.FlushCounts()
	if len(got) != 1 || got[0].Total != 2 || got[0].PerSecond != 0.5 {
		t.Fatalf("second interval = %+v, want 2 events at 0.5 a second", got)
	}
}

func TestLogWritesLevelsAndCountsWithoutAUnit(t *testing.T) {
	var buf bytes.Buffer
	s := NewSet()
	s.AddLevel("collector_backlog", "okx", 7)
	s.Count("superseded", "okx", 0, time.Now())
	s.Count("opportunity_writes", "worker", 5, time.Now())

	s.Log(slog.New(slog.NewJSONHandler(&buf, nil)))

	for _, want := range []string{
		`"msg":"latency"`,
		`"stage":"collector_backlog","scope":"okx","count":1,"p50":7,"p95":7,"p99":7,"max":7`,
		`"stage":"superseded","scope":"okx","count":0,"per_second":0,"peak_per_second":0`,
		`"stage":"opportunity_writes","scope":"worker","count":5`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log %s lacks %s", buf.String(), want)
		}
	}
	if strings.Contains(buf.String(), `"collector_backlog","scope":"okx","count":1,"p50_ms"`) {
		t.Errorf("a level was logged in milliseconds: %s", buf.String())
	}
}

func TestNilSetDiscardsLevelsAndCounts(t *testing.T) {
	var s *Set
	s.AddLevel("stage", "scope", 3)
	s.Count("stage", "scope", 3, time.Now())
	if got := s.FlushLevels(); got != nil {
		t.Errorf("levels of a nil set = %+v, want nil", got)
	}
	if got := s.FlushCounts(); got != nil {
		t.Errorf("counts of a nil set = %+v, want nil", got)
	}
}
