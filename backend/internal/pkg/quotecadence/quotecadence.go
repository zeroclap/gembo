// Package quotecadence says how often a venue's quotes move. It is the one
// definition behind two readers: `exchange-probe -cadence` (issue #254), which
// prints it for any venue, and `venuetest.CheckQuoteCadence` (issue #253), which
// holds every venue's integration test to it. They are the same numbers because
// they are the same code.
//
// What it measures:
//
//   - A message is any ticker the adapter handed over for the symbol.
//   - A quote is a message with a positive bid and ask. A price-only update, such
//     as Binance's before a symbol's book has arrived, is not one.
//   - A change is a quote whose bid or ask differs from the symbol's quote before
//     it. A size that moved alone is not a change, and neither is a venue
//     repeating its quote. The first quote of a symbol is only remembered: it is
//     where the venue stood when the stream began, not a change.
//   - A gap is the time between one change and the next, by when the adapter
//     received each message (Ticker.ReceivedAt). The first change has no gap
//     before it, so a symbol that changed once has none.
//
// The fast gap is the fastest tenth of the gaps (FastGapPercentile): the spacing
// a venue's channel can deliver changes at. The median gap says how active the
// market was as much as how fast the channel is, so it does not tell a slow
// channel from a quiet market: on ten minutes of BTC the median gap of a fast
// channel (Bybit, OKX) was over a second in one 30 s window of eight, and under
// the same market a channel that sends a symbol once every 5 s (Binance's
// aggregate !bookTicker) has no gap shorter than 5 s at all. A channel that
// conflates to a second cannot show two changes closer than a second, whatever
// the market does, and a fast one shows bursts whenever the market moves.
//
// The gap is the cadence of the quotes, not of the messages: a venue that repeats
// its quote ten times a second and moves it once a second has a gap of a second.
// It is also what the adapter did with the venue's channel, not the channel
// alone: Binance's connections hand on the newest book of a contract that has
// changed since the last they gave, so changes that come faster than that are
// folded into one.
package quotecadence

import (
	"math"
	"slices"
	"sort"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// FastGapPercentile is the percentile of the gaps that is the fast gap.
const FastGapPercentile = 0.10

// Track is what one symbol's messages said.
type Track struct {
	Messages int // every ticker message, whether or not it carried a quote
	Changes  int // quotes whose bid or ask differs from the quote before
	// Gaps are between one change and the next. A symbol that changed fewer than
	// twice has none.
	Gaps []time.Duration
	// Ages are the exchange time to receipt of the messages that brought a quote.
	Ages []time.Duration

	haveQuote  bool
	bid, ask   decimal.Decimal
	lastChange time.Time
}

// Tracker accumulates the messages of one venue. It is not safe for concurrent
// use: the loop that reads the stream is its only user.
type Tracker struct {
	// Now stamps a message that carries no receipt time. A test replaces it.
	Now func() time.Time

	tracks map[string]*Track
}

// New returns an empty tracker.
func New() *Tracker {
	return &Tracker{Now: time.Now, tracks: make(map[string]*Track)}
}

// Observe takes in one ticker message.
func (c *Tracker) Observe(t domain.Ticker) {
	tr := c.tracks[t.Symbol]
	if tr == nil {
		tr = &Track{}
		c.tracks[t.Symbol] = tr
	}
	tr.Messages++
	// A message with no bid or no ask, such as a price update before the book
	// has arrived, is not a quote.
	if !t.Bid.IsPositive() || !t.Ask.IsPositive() {
		return
	}
	at := t.ReceivedAt
	if at.IsZero() {
		at = c.Now()
	}

	// The same rule as the collector's exchange_to_collector stage: only a
	// message that brought the quote it carries says how long a quote took.
	if !t.SourceTime.IsZero() && !t.ReceivedAt.IsZero() && t.QuoteReceivedAt.Equal(t.ReceivedAt) {
		tr.Ages = append(tr.Ages, t.ReceivedAt.Sub(t.SourceTime))
	}

	if !tr.haveQuote {
		tr.haveQuote, tr.bid, tr.ask = true, t.Bid, t.Ask
		return
	}
	if t.Bid.Equal(tr.bid) && t.Ask.Equal(tr.ask) {
		return
	}
	tr.bid, tr.ask = t.Bid, t.Ask
	tr.Changes++
	if !tr.lastChange.IsZero() {
		tr.Gaps = append(tr.Gaps, at.Sub(tr.lastChange))
	}
	tr.lastChange = at
}

// Track is what a symbol's messages said, or nil if it sent none.
func (c *Tracker) Track(symbol string) *Track { return c.tracks[symbol] }

// Symbols are the symbols that sent a message, in order.
func (c *Tracker) Symbols() []string {
	out := make([]string, 0, len(c.tracks))
	for symbol := range c.tracks {
		out = append(out, symbol)
	}
	slices.Sort(out)
	return out
}

// Percentile is the nearest-rank percentile p (0 to 1) of ds: the median is
// Percentile(ds, 0.5), which for an even count is the lower of the middle two.
// ds must be non-empty and is not changed.
func Percentile(ds []time.Duration, p float64) time.Duration {
	sorted := slices.Clone(ds)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	return sorted[idx]
}
