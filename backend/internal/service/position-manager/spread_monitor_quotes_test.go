package positionmanager

// Which quotes the spread monitor acts on (issue #60), and at which prices it
// reads them (issue #61).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

const spreadSymbol = "BTC/USDT:USDT"

// quote is one leg's book, and how long ago the exchange stamped it.
type quote struct {
	bid, ask string
	age      time.Duration
	missing  bool
}

type spreadFixture struct {
	monitor  *SpreadMonitor
	trader   *Trader
	store    *mockPositionStore
	market   *mockMarketStore
	position *domain.Position
	logs     *bytes.Buffer
}

// newSpreadFixture is a monitor over one open spread position with the given
// thresholds ("0" = not set), long on binance and short on bybit.
func newSpreadFixture(target, stopLoss string) *spreadFixture {
	ps, ms := newMockPositionStore(), newMockMarketStore()
	tr, sm := newSpreadTestTrader(ps, ms)
	p := newSpreadPosition("pos-quotes", func(p *domain.Position) {
		p.TargetSpreadPct = dec(target)
		p.StopLossSpreadPct = dec(stopLoss)
	})
	ps.positions[p.ID] = p
	logs := &bytes.Buffer{}
	sm.logger = slog.New(slog.NewJSONHandler(logs, nil))
	return &spreadFixture{monitor: sm, trader: tr, store: ps, market: ms, position: p, logs: logs}
}

func (f *spreadFixture) quotes(long, short quote) {
	for venue, q := range map[string]quote{"binance": long, "bybit": short} {
		if !q.missing {
			f.market.setQuote(venue, spreadSymbol, dec(q.bid), dec(q.ask), q.age)
		}
	}
}

func (f *spreadFixture) evaluate() {
	f.monitor.evaluateSpreadPosition(context.Background(), f.position)
}

func (f *spreadFixture) wantOpen(t *testing.T) {
	t.Helper()
	if f.position.Status != domain.PositionStatusOpen {
		t.Errorf("status %s (%s), want open", f.position.Status, f.position.CloseReason)
	}
}

func (f *spreadFixture) wantClosing(t *testing.T, reason domain.CloseReason) {
	t.Helper()
	got := f.store.positions[f.position.ID]
	if got.Status != domain.PositionStatusClosing || got.CloseReason != reason {
		t.Errorf("status %s, reason %q; want closing, %q", got.Status, got.CloseReason, reason)
	}
}

// warnings returns the "not evaluated" log records.
func (f *spreadFixture) warnings(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(f.logs.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec["msg"] == "spread monitor: target and stop-loss not evaluated" {
			out = append(out, rec)
		}
	}
	return out
}

// The example of issue #61. At the prices for opening the spread is
// (100.30 - 100.00) / 100.15 = 0.30%; closing gets (100.40 - 99.90) / 100.15 =
// 0.50%.
func TestSpreadMonitor_ThresholdsAreJudgedAtExitPrices(t *testing.T) {
	long := quote{bid: "99.90", ask: "100.00"}
	short := quote{bid: "100.30", ask: "100.40"}

	t.Run("a target met only at entry prices does not fire", func(t *testing.T) {
		f := newSpreadFixture("0.30", "0")
		f.quotes(long, short)
		f.evaluate()
		f.wantOpen(t)
	})
	t.Run("a target met at exit prices fires", func(t *testing.T) {
		f := newSpreadFixture("0.50", "0")
		f.quotes(long, short)
		f.evaluate()
		f.wantClosing(t, domain.CloseReasonTargetReached)
	})
	t.Run("a stop-loss met only at exit prices fires", func(t *testing.T) {
		f := newSpreadFixture("0", "0.45")
		f.quotes(long, short)
		f.evaluate()
		f.wantClosing(t, domain.CloseReasonStopLoss)
	})
	t.Run("a stop-loss above the exit spread does not fire", func(t *testing.T) {
		f := newSpreadFixture("0", "0.60")
		f.quotes(long, short)
		f.evaluate()
		f.wantOpen(t)
	})
}

// Wherever there are two quotes, taking them at face value would meet the target.
func TestSpreadMonitor_UnusableLegTriggersNothingAndIsLogged(t *testing.T) {
	good := quote{bid: "50000", ask: "50010"}
	stale := quote{bid: "50000", ask: "50010", age: 11 * time.Second}
	tests := []struct {
		name                  string
		long, short           quote
		leg, exchange, reason string
	}{
		{"stale long", stale, good, "long", "binance", "stale"},
		{"stale short", good, stale, "short", "bybit", "stale"},
		{"crossed long", quote{bid: "50020", ask: "50010"}, good, "long", "binance", "bid must be < ask"},
		{"short without a bid", good, quote{bid: "0", ask: "50010"}, "short", "bybit", "bid must be > 0"},
		{"short without an ask", good, quote{bid: "50000", ask: "0"}, "short", "bybit", "ask must be > 0"},
		{"missing long", quote{missing: true}, good, "long", "binance", "no ticker"},
		{"missing short", good, quote{missing: true}, "short", "bybit", "no ticker"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSpreadFixture("0.5", "0")
			f.quotes(tc.long, tc.short)
			f.evaluate()

			f.wantOpen(t)
			warnings := f.warnings(t)
			if len(warnings) != 1 {
				t.Fatalf("%d warnings, want 1: %s", len(warnings), f.logs)
			}
			w := warnings[0]
			if w["level"] != "WARN" || w["position_id"] != f.position.ID || w["symbol"] != spreadSymbol ||
				w["leg"] != tc.leg || w["exchange"] != tc.exchange {
				t.Errorf("warning %v, want leg %s on %s", w, tc.leg, tc.exchange)
			}
			if got, _ := w["error"].(string); !strings.Contains(got, tc.reason) {
				t.Errorf("reason %q, want it to say %q", got, tc.reason)
			}
		})
	}
}

type failingTickers struct{ *mockMarketStore }

func (failingTickers) GetTicker(context.Context, string, string) (*domain.Ticker, error) {
	return nil, errors.New("redis is down")
}

func TestSpreadMonitor_UnreadableTickerIsLogged(t *testing.T) {
	f := newSpreadFixture("0.5", "0")
	f.monitor.store = failingTickers{f.market}
	f.evaluate()

	f.wantOpen(t)
	if w := f.warnings(t); len(w) != 1 || w[0]["leg"] != "long" || w[0]["error"] != "redis is down" {
		t.Errorf("warnings %v", w)
	}
}

func TestSpreadMonitor_UnevaluatedWarningIsRateLimited(t *testing.T) {
	f := newSpreadFixture("0.5", "0")
	now := time.Now()
	f.monitor.now = func() time.Time { return now }

	f.evaluate()
	now = now.Add(unevaluatedWarnPeriod - time.Second)
	f.evaluate()
	if got := len(f.warnings(t)); got != 1 {
		t.Fatalf("%d warnings within the period, want 1", got)
	}

	now = now.Add(time.Second)
	f.evaluate()
	if got := len(f.warnings(t)); got != 2 {
		t.Errorf("%d warnings after the period, want 2", got)
	}
}

// Without a threshold there is nothing to evaluate, so nothing to warn about.
func TestSpreadMonitor_NoThresholdsNoWarning(t *testing.T) {
	f := newSpreadFixture("0", "0")
	f.evaluate()
	if got := f.warnings(t); len(got) != 0 {
		t.Errorf("warnings %v, want none", got)
	}
}

func TestSpreadMonitor_UsesTheConfiguredQualityPolicy(t *testing.T) {
	old := quote{bid: "50000", ask: "50010", age: 30 * time.Second}
	f := newSpreadFixture("0.5", "0")
	f.trader.quality.MaxTickerAge = time.Minute
	f.quotes(old, old)
	f.evaluate()
	f.wantClosing(t, domain.CloseReasonTargetReached)

	configured := domain.QualityPolicy{MaxTickerAge: time.Minute}
	tr := New(nil, f.store, nil, slog.New(slog.DiscardHandler), f.trader.cfg, WithQualityPolicy(configured))
	if tr.quality != configured {
		t.Errorf("quality %+v, want %+v", tr.quality, configured)
	}
	tr = New(nil, f.store, nil, slog.New(slog.DiscardHandler), f.trader.cfg)
	if tr.quality != domain.DefaultQualityPolicy() {
		t.Errorf("default quality %+v", tr.quality)
	}
}

func TestSpreadMonitor_MaxHoldNeedsNoQuotes(t *testing.T) {
	f := newSpreadFixture("0.5", "3.5")
	openedAt := time.Now().UTC().Add(-2 * time.Hour)
	f.position.OpenedAt = &openedAt
	f.position.MaxHoldDuration = int64(time.Hour / time.Second)
	f.quotes(quote{bid: "50020", ask: "50010", age: time.Hour}, quote{missing: true})

	if err := f.monitor.reconcileSpreadPositions(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	f.wantClosing(t, domain.CloseReasonTimeout)
}
