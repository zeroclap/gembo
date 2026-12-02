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
}

// reflected is one side of one opportunity.
type reflected struct {
	arbType                      domain.ArbitrageType
	symbol, exchangeA, exchangeB string
	exchange                     string
}

// NewTimings wraps st, logging every interval. A zero interval passes calls
// through and measures nothing.
func NewTimings(st store.Store, every time.Duration) *Timings {
	t := &Timings{Store: st, every: every, seen: make(map[reflected]time.Time)}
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

// ListTickers times the read as load.
func (t *Timings) ListTickers(ctx context.Context, exchangeID string) ([]domain.Ticker, error) {
	defer t.addLoad(time.Now())
	return t.Store.ListTickers(ctx, exchangeID)
}

// ListFundingRates times the read as load.
func (t *Timings) ListFundingRates(ctx context.Context, exchangeID string) ([]domain.FundingRate, error) {
	defer t.addLoad(time.Now())
	return t.Store.ListFundingRates(ctx, exchangeID)
}

// SetArbitrage times the write and measures the quotes the opportunity carries.
func (t *Timings) SetArbitrage(ctx context.Context, a domain.Arbitrage) error {
	start := time.Now()
	err := t.Store.SetArbitrage(ctx, a)
	end := time.Now()
	t.write += end.Sub(start)
	if err == nil && t.enabled() {
		t.observe(a, end)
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
		t.set.Log(logger)
	}
}
