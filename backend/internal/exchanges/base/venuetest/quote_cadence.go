package venuetest

import (
	"context"
	"fmt"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/quotecadence"
)

// CadenceSymbol is the contract whose quotes are timed: the most liquid USDT
// perpetual every venue lists. It is the first of Symbols, so that the tickers
// integration tests already subscribe to it.
const CadenceSymbol = "BTC/USDT:USDT"

// MaxQuoteGap is the longest fast gap (the fastest tenth of the gaps between
// changes of CadenceSymbol's best bid or ask) that a venue may have unlisted
// (issue #253). A channel that cannot deliver two changes within a second keeps
// every quote it sends a second or more behind the market, whatever Gembo does
// with it afterwards: a venue's own channel is the part of the delay that no
// change in the collector or the worker removes, and this is what makes it
// visible when a venue is added.
//
// It is the fast gap and not the median that is held to the limit. The median
// says how active BTC was as much as how fast the channel is: over ten minutes
// of live BTC on 2026-12-18, the median gap of a 30 s window of Bybit was over a
// second in 12 % of windows and OKX's in 22 %, both channels that push every
// 100 ms. A channel that conflates to a second cannot show two changes closer
// than a second whatever the market does, and a fast one shows bursts whenever it
// moves: the fast gap was under a second in every one of those windows and over
// it in every window of Binance's aggregate !bookTicker (5 s). See
// quotecadence.FastGapPercentile.
const MaxQuoteGap = time.Second

// slowQuoteVenues are the venues whose quotes cannot be delivered within
// MaxQuoteGap, with the fast gap measured and why (issue #253). It is the pattern
// of ccxtutil's topOfBookVenues and change24hVenues, except that it lists a
// defect instead of a verification: a venue here is slow, knowingly, and the
// entry is how a reader finds out.
//
// CheckQuoteCadence fails for a venue over the limit that is not here, and for a
// venue here that measures within it, so the list stays true. Making a slow venue
// fast is a change to that venue's adapter, with its own issue; take the venue
// off the list in that change.
//
// Measure with `go run ./cmd/exchange-probe -cadence -exchanges <venue>`
// (backend/cmd/exchange-probe/README.md); the gap here is that run's gap p10 for
// BTC.
var slowQuoteVenues = map[string]slowQuoteVenue{
	"binance": {
		gap: 5 * time.Second,
		reason: "the adapter reads the aggregate !bookTicker stream (one channel for every symbol, which " +
			"avoids a goroutine leak in CCXT's multi-symbol watch), and Binance sends each symbol on it at " +
			"most once every 5 s. The per-symbol <symbol>@bookTicker streams are real time but are " +
			"not subscribed (issues #166 and #253)",
	},
}

type slowQuoteVenue struct {
	gap    time.Duration // the fast gap measured, to the nearest half second
	reason string
}

// QuoteCadence is what CadenceSymbol's messages in a stream said, by the rules of
// internal/pkg/quotecadence, which `exchange-probe -cadence` prints too.
type QuoteCadence struct {
	Symbol   string
	Messages int
	Changes  int
	Gaps     int           // between one change and the next
	Fast     time.Duration // the fast gap, which the check reads; zero when there are no gaps
	Median   time.Duration // of the gaps, for the reader; zero when there are none
	Window   time.Duration // from the symbol's first message to its last, by when they were received
}

func (c QuoteCadence) String() string {
	if c.Gaps == 0 {
		return fmt.Sprintf("%s: %d messages and %d changes over %s, no gap", c.Symbol, c.Messages, c.Changes, c.Window.Round(100*time.Millisecond))
	}
	return fmt.Sprintf("%s: fast gap (p10) %s, median gap %s over %d gaps (%d messages, %d changes) in %s",
		c.Symbol, c.Fast.Round(time.Millisecond), c.Median.Round(time.Millisecond), c.Gaps, c.Messages, c.Changes, c.Window.Round(100*time.Millisecond))
}

// MeasureQuoteCadence is what the messages of symbol in stream say about how
// often its bid or ask moved. Other symbols' messages are ignored.
func MeasureQuoteCadence(stream []domain.Ticker, symbol string) QuoteCadence {
	tracker := quotecadence.New()
	var first, last time.Time
	for _, t := range stream {
		if t.Symbol != symbol {
			continue
		}
		tracker.Observe(t)
		if !t.ReceivedAt.IsZero() {
			if first.IsZero() || t.ReceivedAt.Before(first) {
				first = t.ReceivedAt
			}
			if t.ReceivedAt.After(last) {
				last = t.ReceivedAt
			}
		}
	}
	out := QuoteCadence{Symbol: symbol, Window: last.Sub(first)}
	track := tracker.Track(symbol)
	if track == nil {
		return out
	}
	out.Messages, out.Changes, out.Gaps = track.Messages, track.Changes, len(track.Gaps)
	if len(track.Gaps) > 0 {
		out.Fast = quotecadence.Percentile(track.Gaps, quotecadence.FastGapPercentile)
		out.Median = quotecadence.Percentile(track.Gaps, 0.5)
	}
	return out
}

// CheckQuoteCadence asserts that the venue's quotes for symbol (CadenceSymbol,
// in the tickers integration test) can move within a second (issue #253): the
// fast gap between changes of its bid or ask, over what the adapter's stream sent
// in the test's window, is at most MaxQuoteGap, unless the venue is in
// slowQuoteVenues. A listed venue that measures within the limit fails too, so
// that the list stays true.
//
// A stream with fewer than two changes has no gap and fails with a message of
// its own: nothing was measured, which is not the same as a fast venue, and the
// check does not guess from a window in which the quote barely moved. A
// slow venue needs at least that many changes in the window to be listed.
func CheckQuoteCadence(exchangeID, symbol string, stream []domain.Ticker) error {
	c := MeasureQuoteCadence(stream, symbol)
	if c.Gaps == 0 {
		return fmt.Errorf("quote cadence %s %s: nothing to measure: %d messages and %d changes of the bid or ask over %s, "+
			"and a gap needs two changes. The stream sent no quote, or its quote barely moved (a dead market does that): "+
			"read it with `exchange-probe -cadence -exchanges %s` before listing or accepting the venue",
			exchangeID, symbol, c.Messages, c.Changes, c.Window.Round(100*time.Millisecond), exchangeID)
	}
	slow, listed := slowQuoteVenues[exchangeID]
	switch {
	case c.Fast > MaxQuoteGap && !listed:
		return fmt.Errorf("quote cadence %s %s: even the fastest tenth of the gaps between changes of the bid or ask is %s "+
			"(median %s, %d gaps), over the limit of %s: the channel cannot deliver two changes within a second, "+
			"and that is a delay in every opportunity that uses its quotes. If this is how the venue's channel works, "+
			"list the venue in slowQuoteVenues (internal/exchanges/base/venuetest/quote_cadence.go) with this gap and the reason, "+
			"and put the `exchange-probe -cadence` output in its PR; otherwise fix the adapter's subscription. "+
			"A dead market can look like this: read the venue with the probe at another time before listing it",
			exchangeID, symbol, c.Fast.Round(time.Millisecond), c.Median.Round(time.Millisecond), c.Gaps, MaxQuoteGap)
	case c.Fast <= MaxQuoteGap && listed:
		return fmt.Errorf("quote cadence %s %s: the fastest tenth of the gaps between changes of the bid or ask is %s "+
			"(median %s, %d gaps), within the limit of %s, but the venue is listed in slowQuoteVenues as slow (%s: %s). "+
			"The list is wrong or the venue got faster: remove it from the list",
			exchangeID, symbol, c.Fast.Round(time.Millisecond), c.Median.Round(time.Millisecond), c.Gaps, MaxQuoteGap, slow.gap, slow.reason)
	}
	return nil
}

// ReadStream reads ch until it closes or ctx ends, and returns every ticker it
// held. The tickers integration tests read the whole of their window with it:
// ObserveMerged stops at the number of quotes it needs, and the cadence is
// measured over all of it.
func ReadStream(ctx context.Context, ch <-chan domain.Ticker) []domain.Ticker {
	var out []domain.Ticker
	for {
		select {
		case <-ctx.Done():
			return out
		case t, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, t)
		}
	}
}

// Replay returns a closed channel that holds stream, so that a check written for
// an adapter's channel (ObserveMerged) can be run on what ReadStream read.
func Replay(stream []domain.Ticker) <-chan domain.Ticker {
	ch := make(chan domain.Ticker, len(stream))
	for _, t := range stream {
		ch <- t
	}
	close(ch)
	return ch
}
