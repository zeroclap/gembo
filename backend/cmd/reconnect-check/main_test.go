package main

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// scenario feeds a tracker the way a venue with separate price and book streams
// would.
type scenario struct {
	tr    *tracker
	quote time.Time
}

func (s *scenario) book(symbol string, at time.Time) { // an update that moves the quote's time
	s.quote = s.quote.Add(time.Millisecond)
	s.tr.observe(domain.Ticker{Symbol: symbol, QuoteReceivedAt: s.quote}, at)
}

func (s *scenario) price(symbol string, at time.Time) { // one that leaves it
	s.tr.observe(domain.Ticker{Symbol: symbol, QuoteReceivedAt: s.tr.quoted[symbol]}, at)
}

func TestTrackerJudgesPriceAndQuoteStreamsApart(t *testing.T) {
	start := time.Now()
	s := &scenario{tr: newTracker(), quote: start}

	s.book("BTC", start)
	s.book("ETH", start)
	s.tr.setPhase(baseline, start)
	for range busyUpdates {
		s.book("BTC", start)
		s.price("BTC", start)
		s.book("ETH", start)
	}
	s.book("XRP", start) // too quiet to be judged alone
	s.tr.setPhase(control, start)
	for range busyUpdates {
		s.book("BTC", start)
		s.price("BTC", start)
		s.book("ETH", start)
	}
	s.book("XRP", start)
	s.tr.setPhase(outages, start)
	s.book("ETH", start) // not counted as a resumption

	over := start.Add(time.Minute)
	s.tr.setPhase(recovering, over)
	// BTC's price comes back, its book does not; ETH's book does.
	s.price("BTC", over.Add(3*time.Second))
	s.book("ETH", over.Add(7*time.Second))

	results := s.tr.results()
	if len(results) != 2 {
		t.Fatalf("results = %v, want quote and price", results)
	}
	q, p := results[0], results[1]
	if q.kind != quote || q.streams != 3 || q.before != 3 || q.after != 1 || q.busy != 2 {
		t.Errorf("quote = %+v", q)
	}
	if want := []string{"BTC"}; !slices.Equal(q.stuck, want) {
		t.Errorf("stuck = %v, want %v", q.stuck, want)
	}
	if q.slowest != 7*time.Second || q.median != 7*time.Second {
		t.Errorf("median %s, slowest %s, want 7s", q.median, q.slowest)
	}
	if q.failure() != "1 busy quote streams did not resume" {
		t.Errorf("failure = %q", q.failure())
	}
	if p.kind != price || p.busy != 1 || len(p.stuck) != 0 || p.failure() != "" {
		t.Errorf("price = %+v, failure %q", p, p.failure())
	}
	if !strings.Contains(q.String(), "2 busy, 1 not resumed") || !strings.Contains(q.String(), "BTC") {
		t.Errorf("report = %q", q)
	}
}

// A stream that was busy only in a burst is not judged alone.
func TestBusyHoldsThroughBothWindows(t *testing.T) {
	start := time.Now()
	s := &scenario{tr: newTracker(), quote: start}
	s.tr.setPhase(baseline, start)
	for range busyUpdates {
		s.book("BURST", start)
	}
	s.tr.setPhase(control, start)
	s.book("BURST", start)

	if got := s.tr.results()[0]; got.busy != 0 || len(got.stuck) != 0 {
		t.Errorf("busy = %d, stuck = %v, want none", got.busy, got.stuck)
	}
}

// Quiet streams are judged together: about as many must be heard from after the
// outages as in an equal window before them.
func TestQuietStreamsAreComparedWithTheControlWindow(t *testing.T) {
	judge := func(lost int) string {
		start := time.Now()
		s := &scenario{tr: newTracker(), quote: start}
		symbols := make([]string, 100)
		for i := range symbols {
			symbols[i] = "S" + strconv.Itoa(i)
		}
		for _, p := range []phase{baseline, control, recovering} {
			s.tr.setPhase(p, start)
			for i, symbol := range symbols {
				if p == recovering && i < lost {
					continue
				}
				s.book(symbol, start)
			}
		}
		return s.tr.results()[0].failure()
	}

	slack := int(shareSlack * 100)
	if got := judge(slack); got != "" {
		t.Errorf("%d%% fewer: failure = %q, want none", slack, got)
	}
	if got := judge(slack + 1); got != "94 of 100 quote streams were heard from after the outages, 100 before them" {
		t.Errorf("%d%% fewer: failure = %q", slack+1, got)
	}
}

func TestRunRefusesAnUnknownExchange(t *testing.T) {
	err := run(context.Background(), config{exchanges: []string{"nope"}}, slog.New(slog.NewTextHandler(io.Discard, nil)), io.Discard)
	if err == nil || !strings.Contains(err.Error(), `unknown exchange "nope"`) {
		t.Errorf("err = %v", err)
	}
}
