package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

var exitNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func exitQuote(bid, ask string, age time.Duration) *Ticker {
	return &Ticker{
		Bid:        decimal.RequireFromString(bid),
		Ask:        decimal.RequireFromString(ask),
		SourceTime: exitNow.Add(-age),
	}
}

// The example of issue #61: (100.40 - 99.90) / 100.15, not the
// (100.30 - 100.00) / 100.15 of the prices for opening.
func TestExitSpreadPct(t *testing.T) {
	got, err := ExitSpreadPct(exitQuote("99.90", "100.00", 0), exitQuote("100.30", "100.40", 0),
		exitNow, DefaultQualityPolicy())
	if err != nil {
		t.Fatalf("exit spread: %v", err)
	}
	if want := "0.4993"; got.StringFixed(4) != want {
		t.Errorf("exit spread %s, want %s", got.StringFixed(4), want)
	}
}

func TestExitSpreadPct_UnusableLeg(t *testing.T) {
	good := exitQuote("100", "101", 0)
	tests := []struct {
		name        string
		long, short *Ticker
		leg         string
		want        error
	}{
		{"missing long", nil, good, "long", ErrNoTicker},
		{"missing short", good, nil, "short", ErrNoTicker},
		{"stale long", exitQuote("100", "101", DefaultMaxTickerAge+time.Millisecond), good, "long", ErrStaleQuote},
		{"crossed short", good, exitQuote("101", "100", 0), "short", ErrCrossedQuote},
		{"short without a source time", good, &Ticker{Bid: good.Bid, Ask: good.Ask}, "short", ErrMissingSource},
		{"long from the future", exitQuote("100", "101", -time.Minute), good, "long", ErrSourceInFuture},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spread, err := ExitSpreadPct(tc.long, tc.short, exitNow, DefaultQualityPolicy())
			var legErr *LegQuoteError
			if !errors.As(err, &legErr) || legErr.Leg != tc.leg || !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %s leg: %v", err, tc.leg, tc.want)
			}
			if !spread.IsZero() {
				t.Errorf("spread %s with an error", spread)
			}
		})
	}
}

func TestPosition_SpreadCloseReason(t *testing.T) {
	tests := []struct {
		target, stopLoss, spread string
		want                     CloseReason
	}{
		{"0.5", "2", "0.5", CloseReasonTargetReached},
		{"0.5", "2", "0.51", ""},
		{"0.5", "2", "2", CloseReasonStopLoss},
		{"0.5", "2", "1.99", ""},
		{"0", "2", "-1", ""},  // no target
		{"0.5", "0", "9", ""}, // no stop-loss
		{"-0.1", "0", "-0.2", CloseReasonTargetReached},
	}
	for _, tc := range tests {
		p := &Position{
			TargetSpreadPct:   decimal.RequireFromString(tc.target),
			StopLossSpreadPct: decimal.RequireFromString(tc.stopLoss),
		}
		got, met := p.SpreadCloseReason(decimal.RequireFromString(tc.spread))
		if got != tc.want || met != (tc.want != "") {
			t.Errorf("target %s, stop-loss %s, spread %s: %q, %v; want %q",
				tc.target, tc.stopLoss, tc.spread, got, met, tc.want)
		}
	}
}
