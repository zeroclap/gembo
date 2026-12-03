package main

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// busyUpdates is how many updates a stream needs, in the baseline and again
	// in the control window, to be busy enough to be judged alone. Measured on
	// live Gate books with nothing wrong: of those with 10 updates in 30 s, 5 in
	// 593 later paused for more than 60 s; of those with 30, none of 311 did.
	busyUpdates = 30
	// shareSlack is how far the share of streams heard from after the outages
	// may fall below the share heard from in an equal window before them. It
	// covers the quiet streams, which cannot be judged one by one.
	shareSlack = 0.05
)

type phase int

const (
	warming    phase = iota // not counted
	baseline                // says which streams exist and which are busy
	control                 // nothing wrong; shorter than the recovery by the time to reconnect
	outages                 // not counted
	recovering              // after the last outage
)

// kind tells apart the two things a venue keeps sending about a symbol. A venue
// with separate price and book streams (Binance, Gate) can lose one and keep
// the other: an update that moved the quote's time came from the book, one that
// did not came from the price stream. A venue with one stream has only quotes.
type kind int

const (
	quote kind = iota
	price
)

var kindNames = [...]string{quote: "quote", price: "price"}

type stream struct {
	symbol string
	kind   kind
}

type tracker struct {
	mu      sync.Mutex
	phase   phase
	since   time.Time // start of the phase
	quoted  map[string]time.Time
	updates map[stream]int           // during the baseline
	control map[stream]int           // updates in the control window
	resumed map[stream]time.Duration // first update while recovering
}

func newTracker() *tracker {
	return &tracker{
		quoted:  make(map[string]time.Time),
		updates: make(map[stream]int),
		control: make(map[stream]int),
		resumed: make(map[stream]time.Duration),
	}
}

func (t *tracker) setPhase(p phase, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.phase, t.since = p, now
}

func (t *tracker) observe(u domain.Ticker, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := stream{symbol: u.Symbol, kind: quote}
	if u.QuoteReceivedAt.Equal(t.quoted[u.Symbol]) {
		s.kind = price
	}
	t.quoted[u.Symbol] = u.QuoteReceivedAt

	switch t.phase {
	case baseline:
		t.updates[s]++
	case control:
		t.control[s]++
	case recovering:
		if _, ok := t.resumed[s]; !ok {
			t.resumed[s] = now.Sub(t.since)
		}
	}
}

// result is one kind of stream on one venue. Only streams heard from in the
// baseline are counted.
type result struct {
	kind            kind
	streams         int
	before, after   int // heard from in the control window, and after the outages
	busy            int
	stuck           []string      // busy and not heard from after the outages
	median, slowest time.Duration // busy streams' first update after the outages
}

func (t *tracker) results() []result {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []result
	for _, k := range []kind{quote, price} {
		r := result{kind: k}
		var waits []time.Duration
		for s, n := range t.updates {
			if s.kind != k {
				continue
			}
			r.streams++
			if t.control[s] > 0 {
				r.before++
			}
			wait, back := t.resumed[s]
			if back {
				r.after++
			}
			if n < busyUpdates || t.control[s] < busyUpdates {
				continue
			}
			r.busy++
			if back {
				waits = append(waits, wait)
			} else {
				r.stuck = append(r.stuck, s.symbol)
			}
		}
		if r.streams == 0 {
			continue
		}
		if len(waits) > 0 {
			slices.Sort(waits)
			r.median, r.slowest = waits[len(waits)/2], waits[len(waits)-1]
		}
		slices.Sort(r.stuck)
		out = append(out, r)
	}
	return out
}

// failure says what is wrong with the result, if anything.
func (r result) failure() string {
	switch {
	case len(r.stuck) > 0:
		return fmt.Sprintf("%d busy %s streams did not resume", len(r.stuck), kindNames[r.kind])
	case float64(r.before-r.after) > shareSlack*float64(r.streams):
		return fmt.Sprintf("%d of %d %s streams were heard from after the outages, %d before them",
			r.after, r.streams, kindNames[r.kind], r.before)
	}
	return ""
}

func (r result) String() string {
	share := func(n int) float64 { return 100 * float64(n) / float64(max(r.streams, 1)) }
	out := fmt.Sprintf("%s: %d streams, heard from %.1f%% before the outages and %.1f%% after; %d busy, %d not resumed",
		kindNames[r.kind], r.streams, share(r.before), share(r.after), r.busy, len(r.stuck))
	if r.busy > len(r.stuck) {
		out += fmt.Sprintf(", resumed after median %s, slowest %s",
			r.median.Round(100*time.Millisecond), r.slowest.Round(100*time.Millisecond))
	}
	if len(r.stuck) > 0 {
		out += fmt.Sprintf("; e.g. %v", r.stuck[:min(len(r.stuck), 10)])
	}
	return out
}
