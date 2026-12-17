package arbitrageworker

import (
	"context"
	"log/slog"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/latency"
	"github.com/zeroclap/gembo/internal/store"
)

// cycleScope is the scope of the stages that belong to a recompute as a whole.
const cycleScope = "worker"

// Timings measures the worker's recomputes and how long a quote takes to show in
// an opportunity (issue #33). It is a store.Store: the calculators must be built
// on it, which is how it sees every read and every opportunity written. It is not
// safe for concurrent use; the worker's loop is its only user.
type Timings struct {
	store.Store

	set   *latency.Set
	every time.Duration

	load, write time.Duration // spent in the store since the last phase
	lastStart   time.Time
	seen        map[reflected]time.Time // newest quote each opportunity side has carried
	read        map[contract]time.Time  // newest quote of each contract a recompute has read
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
		seen: make(map[reflected]time.Time),
		read: make(map[contract]time.Time),
	}
	if every > 0 {
		t.set = latency.NewSet()
	}
	return t
}

func (t *Timings) enabled() bool { return t != nil && t.set != nil }

// ListMarkets times the read as load.
func (t *Timings) ListMarkets(ctx context.Context, exchangeID string) ([]domain.Market, error) {
	defer t.addLoad(time.Now())
	return t.Store.ListMarkets(ctx, exchangeID)
}

// ListTickers times the read as load, and measures how old the quotes it brings
// are.
func (t *Timings) ListTickers(ctx context.Context, exchangeID string) ([]domain.Ticker, error) {
	start := time.Now()
	tickers, err := t.Store.ListTickers(ctx, exchangeID)
	end := time.Now()
	t.load += end.Sub(start)
	if err == nil && t.enabled() {
		t.observeQuotes(exchangeID, tickers, end)
	}
	return tickers, err
}

// observeQuotes records, for each quote a recompute reads at now that is newer
// than the one it read of the same contract before, how old its exchange time
// is: the age at which the recompute acts on it (issue #254). A quote is counted
// once, by the first recompute that reads it, so that a contract that has not
// moved does not fill the distribution with its age, and the first quote of a
// contract is only remembered, as in observe.
func (t *Timings) observeQuotes(exchangeID string, tickers []domain.Ticker, now time.Time) {
	for _, tk := range tickers {
		if tk.SourceTime.IsZero() {
			continue
		}
		k := contract{exchangeID, tk.Symbol}
		prev, ok := t.read[k]
		if ok && !tk.SourceTime.After(prev) {
			continue
		}
		t.read[k] = tk.SourceTime
		if ok {
			t.set.Add("quote_age_at_compute", exchangeID, now.Sub(tk.SourceTime))
		}
	}
}

// ListFundingRates times the read as load.
func (t *Timings) ListFundingRates(ctx context.Context, exchangeID string) ([]domain.FundingRate, error) {
	defer t.addLoad(time.Now())
	return t.Store.ListFundingRates(ctx, exchangeID)
}

// SetArbitrage times the write, measures the quotes the opportunity carries and
// counts the write and the publish it is. The store does both in one call, so
// the two counts are equal until the worker writes and publishes apart
// (issue #250).
func (t *Timings) SetArbitrage(ctx context.Context, a domain.Arbitrage) error {
	start := time.Now()
	err := t.Store.SetArbitrage(ctx, a)
	end := time.Now()
	t.write += end.Sub(start)
	if err == nil && t.enabled() {
		t.observe(a, end)
		t.set.Count("opportunity_writes", cycleScope, 1, end)
		t.set.Count("opportunity_publishes", cycleScope, 1, end)
	}
	return err
}

func (t *Timings) addLoad(start time.Time) { t.load += time.Since(start) }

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

// cycleStarted records how long the first update of this cycle waited, and the
// time since the previous recompute started.
func (t *Timings) cycleStarted(firstEvent, start time.Time) {
	if !t.enabled() {
		return
	}
	t.set.Add("cycle_wait", cycleScope, start.Sub(firstEvent))
	if !t.lastStart.IsZero() {
		t.set.Add("cycle_period", cycleScope, start.Sub(t.lastStart))
	}
	t.lastStart = start
}

// phase records where the time since start went for the calculator that just
// ran: reading from the store, writing to it, and everything else.
func (t *Timings) phase(name string, start time.Time) {
	if t.enabled() {
		total := time.Since(start)
		t.set.Add(name+"_load", cycleScope, t.load)
		t.set.Add(name+"_compute", cycleScope, total-t.load-t.write)
		t.set.Add(name+"_write", cycleScope, t.write)
	}
	if t != nil {
		t.load, t.write = 0, 0
	}
}

func (t *Timings) cycleDone(start time.Time) {
	if t.enabled() {
		t.set.Add("cycle_total", cycleScope, time.Since(start))
	}
}

func (t *Timings) log(logger *slog.Logger) {
	if t.enabled() {
		// An interval in which nothing was written says so, instead of leaving
		// the line out.
		now := time.Now()
		t.set.Count("opportunity_writes", cycleScope, 0, now)
		t.set.Count("opportunity_publishes", cycleScope, 0, now)
		t.set.Log(logger)
	}
}
