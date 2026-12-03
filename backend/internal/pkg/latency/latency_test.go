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
