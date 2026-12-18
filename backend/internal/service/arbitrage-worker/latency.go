package arbitrageworker

import (
	"context"
	"log/slog"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/latency"
	"github.com/zeroclap/gembo/internal/store"
)

// workerScope is the scope of the stages that belong to the worker as a whole.
const workerScope = "worker"

// Timings measures the worker's recomputes and how long a quote takes to show in
// an opportunity (issue #33). It is a store.Store, which is how it sees every
// opportunity written and removed: the worker stores through it. It is not safe
// for concurrent use; the worker's loop is its only user.
type Timings struct {
	store.Store

	set   *latency.Set
	every time.Duration

	// What a pass has spent so far: computing, by strategy, and storing.
	compute  map[domain.ArbitrageType]time.Duration
	write    time.Duration
	wrote    bool // the pass stored something, however fast
	lastPass time.Time
	seen     map[reflected]time.Time // newest quote each opportunity side has carried
	read     map[contract]time.Time  // newest quote of each contract a recompute has read
}

// contract is one venue's market for one symbol.
type contract struct{ exchange, symbol string }

// reflected is one side of one opportunity.
type reflected struct {
	arbType                      domain.ArbitrageType
	symbol, exchangeA, exchangeB string
	exchange                     string
}

// NewTimings wraps st, logging every interval. A zero interval passes calls
// through and measures nothing.
func NewTimings(st store.Store, every time.Duration) *Timings {
	t := &Timings{
		Store: st, every: every,
		compute: make(map[domain.ArbitrageType]time.Duration),
		seen:    make(map[reflected]time.Time),
		read:    make(map[contract]time.Time),
	}
	if every > 0 {
		t.set = latency.NewSet()
	}
	return t
}

func (t *Timings) enabled() bool { return t != nil && t.set != nil }

// quoteComputed records how old the exchange time of a quote is at now, if it is
// newer than the one a recompute used of the same contract before: the age at
// which a recompute acts on it (issue #254). A quote is counted once, by the
// first recompute that uses it, so that a contract that has not moved does not
// fill the distribution with its age, and the first quote of a contract is only
// remembered, as in observe.
func (t *Timings) quoteComputed(exchangeID string, tk domain.Ticker, now time.Time) {
	if !t.enabled() || tk.SourceTime.IsZero() {
		return
	}
	k := contract{exchangeID, tk.Symbol}
	prev, ok := t.read[k]
	if ok && !tk.SourceTime.After(prev) {
		return
	}
	t.read[k] = tk.SourceTime
	if ok {
		t.set.Add("quote_age_at_compute", exchangeID, now.Sub(tk.SourceTime))
	}
}

// dirtyWait records how long a symbol waited, from its first change to its
// recompute starting.
func (t *Timings) dirtyWait(d time.Duration) {
	if t.enabled() {
		t.set.Add("dirty_wait", workerScope, d)
	}
}

// updateRead counts a Pub/Sub message the worker read, and whether it changed an
// input of an opportunity.
func (t *Timings) updateRead(changed bool, at time.Time) {
	if !t.enabled() {
		return
	}
	t.set.Count("updates", workerScope, 1, at)
	if !changed {
		t.set.Count("updates_unchanged", workerScope, 1, at)
	}
}

// snapshotLoaded records how long reading every venue's markets, tickers and
// funding rates from the store took.
func (t *Timings) snapshotLoaded(d time.Duration) {
	if t.enabled() {
		t.set.Add("snapshot_load", workerScope, d)
	}
}

// computed adds the time Compute took for one strategy to the pass in progress.
func (t *Timings) computed(kind domain.ArbitrageType, d time.Duration) {
	if t.enabled() {
		t.compute[kind] += d
	}
}

// WriteArbitrage times the write of a pass's batch, measures the quotes each
// opportunity in it carries, and counts what it stored, removed and published: an
// opportunity stored is one write and one publish, a removal a publish and a
// removal (issue #250).
func (t *Timings) WriteArbitrage(ctx context.Context, b store.ArbitrageBatch) error {
	start := time.Now()
	err := t.Store.WriteArbitrage(ctx, b)
	end := time.Now()
	if t.enabled() {
		t.write += end.Sub(start)
		t.wrote = true
	}
	if err == nil && t.enabled() {
		for _, a := range b.Set {
			t.observe(a, end)
		}
		t.set.Count("opportunity_writes", workerScope, len(b.Set), end)
		t.set.Count("opportunity_removals", workerScope, len(b.Remove), end)
		t.set.Count("opportunity_publishes", workerScope, len(b.Set)+len(b.Remove), end)
	}
	return err
}

// observe records, for each side of an opportunity written at now whose quote is
// newer than the one it carried before, the time since that quote. The first
// quote of a side is only remembered: it may be much older than this process.
// A quote replaced before any recompute is never carried, so it is not counted.
func (t *Timings) observe(a domain.Arbitrage, now time.Time) {
	var exchanges [2]string
	var quotes [2]domain.QuoteTimes
	switch {
	case a.Funding != nil:
		exchanges = [2]string{a.Funding.Long.ExchangeID, a.Funding.Short.ExchangeID}
		quotes = [2]domain.QuoteTimes{a.Funding.Long.Quote, a.Funding.Short.Quote}
	case a.Spread != nil:
		exchanges = [2]string{a.Spread.BuyExchangeID, a.Spread.SellExchangeID}
		quotes = [2]domain.QuoteTimes{a.Spread.BuyQuote, a.Spread.SellQuote}
	default:
		return
	}

	scope := string(a.Type) + " " + a.ExchangeA + "-" + a.ExchangeB
	t.set.Add("quote_skew", scope, quotes[0].SourceTime.Sub(quotes[1].SourceTime).Abs())
	for i, q := range quotes {
		k := reflected{a.Type, a.Symbol, a.ExchangeA, a.ExchangeB, exchanges[i]}
		prev, ok := t.seen[k]
		if ok && !q.SourceTime.After(prev) {
			continue
		}
		t.seen[k] = q.SourceTime
		if !ok {
			continue
		}
		t.set.Add("exchange_to_opportunity", scope, now.Sub(q.SourceTime))
		t.set.Add("received_to_opportunity", scope, now.Sub(q.ReceivedAt))
	}
}

// passDone records a pass: one go at the symbols that were due, between two reads
// of what is waiting. symbols is how many it recomputed.
func (t *Timings) passDone(start time.Time, symbols int) {
	if !t.enabled() {
		return
	}
	for _, kind := range []domain.ArbitrageType{domain.ArbitrageTypeFunding, domain.ArbitrageTypeSpread} {
		t.set.Add(string(kind)+"_compute", workerScope, t.compute[kind])
	}
	// A pass that stored nothing has no write to time.
	if t.wrote {
		t.set.Add("pass_write", workerScope, t.write)
	}
	clear(t.compute)
	t.write, t.wrote = 0, false
	t.set.Add("pass_total", workerScope, time.Since(start))
	t.set.AddLevel("pass_symbols", workerScope, symbols)
	if !t.lastPass.IsZero() {
		t.set.Add("pass_period", workerScope, start.Sub(t.lastPass))
	}
	t.lastPass = start
}

func (t *Timings) log(logger *slog.Logger) {
	if t.enabled() {
		// An interval in which nothing was written says so, instead of leaving
		// the line out.
		now := time.Now()
		t.set.Count("opportunity_writes", workerScope, 0, now)
		t.set.Count("opportunity_removals", workerScope, 0, now)
		t.set.Count("opportunity_publishes", workerScope, 0, now)
		t.set.Count("updates", workerScope, 0, now)
		t.set.Count("updates_unchanged", workerScope, 0, now)
		t.set.Log(logger)
	}
}
