package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
)

// The cadence mode (issue #254) listens to each venue's tickers through Gembo's
// own adapter, as the collector does, and says how often the venue's quotes move
// and how long they take to arrive. It sends nothing and uses no keys.
//
// It goes through the registry (exchanges.BuildPublicRegistry), so that a venue
// added to Gembo is measured with no change here.

// quoteSource is what the cadence mode needs of a venue's public adapter.
type quoteSource interface {
	ID() string
	Run(ctx context.Context) error
	Markets(ctx context.Context) ([]domain.Market, error)
	Tickers(ctx context.Context, symbols []string) (<-chan domain.Ticker, error)
}

// cadenceOptions is what the cadence mode was asked for.
type cadenceOptions struct {
	venues   []string
	symbols  []string // none: every market the filter lets through is read, and liquidSymbols are reported
	duration time.Duration
	timeout  time.Duration // for markets, and for a venue's first ticker
	filter   domain.MarketFilter
}

// quoteTrack follows what one symbol's messages said.
type quoteTrack struct {
	messages int // every ticker message, whether or not it carried a quote
	changes  int // quotes whose bid or ask differs from the quote before

	haveQuote  bool
	bid, ask   decimal.Decimal
	lastChange time.Time
	gaps       []time.Duration // between one change and the next
	ages       []time.Duration // exchange time to receipt, of messages that brought a quote

}

// cadence accumulates the messages of one venue. It is not safe for concurrent
// use: the loop that reads the stream is its only user.
type cadence struct {
	tracks map[string]*quoteTrack
	now    func() time.Time // for a message that carries no receipt time
}

func newCadence() *cadence {
	return &cadence{tracks: make(map[string]*quoteTrack), now: time.Now}
}

// observe takes in one ticker message.
//
// A change is a bid or an ask that differs from the quote the symbol held
// before, so a venue that repeats its quote in every message (a price update, a
// heartbeat) has many messages and few changes. The first quote of a symbol is
// only remembered: it is the venue's state when we joined, not a change. The gap
// between two changes is the time between the messages that brought them, by the
// time the adapter received each; the first change has no gap before it.
func (c *cadence) observe(t domain.Ticker) {
	tr := c.tracks[t.Symbol]
	if tr == nil {
		tr = &quoteTrack{}
		c.tracks[t.Symbol] = tr
	}
	tr.messages++
	// A message with no bid or no ask, such as a price update before the book
	// has arrived, is not a quote.
	if !t.Bid.IsPositive() || !t.Ask.IsPositive() {
		return
	}
	at := t.ReceivedAt
	if at.IsZero() {
		at = c.now()
	}

	// The same rule as the collector's exchange_to_collector stage: only a
	// message that brought the quote it carries says how long a quote took.
	if !t.SourceTime.IsZero() && !t.ReceivedAt.IsZero() && t.QuoteReceivedAt.Equal(t.ReceivedAt) {
		tr.ages = append(tr.ages, t.ReceivedAt.Sub(t.SourceTime))
	}

	if !tr.haveQuote {
		tr.haveQuote, tr.bid, tr.ask = true, t.Bid, t.Ask
		return
	}
	if t.Bid.Equal(tr.bid) && t.Ask.Equal(tr.ask) {
		return
	}
	tr.bid, tr.ask = t.Bid, t.Ask
	tr.changes++
	if !tr.lastChange.IsZero() {
		tr.gaps = append(tr.gaps, at.Sub(tr.lastChange))
	}
	tr.lastChange = at
}

// symbolCadence is what the messages of one symbol came to.
type symbolCadence struct {
	symbol    string
	messages  int
	changes   int
	perSecond float64 // messages a second over the window

	gaps         int // how many gaps the percentiles are of
	gap50, gap95 time.Duration
	ages         int
	age50, age95 time.Duration
}

// rows summarises every symbol seen over a window, in order of symbol.
func (c *cadence) rows(window time.Duration) []symbolCadence {
	out := make([]symbolCadence, 0, len(c.tracks))
	for symbol, tr := range c.tracks {
		r := symbolCadence{
			symbol:   symbol,
			messages: tr.messages,
			changes:  tr.changes,
			gaps:     len(tr.gaps),
			ages:     len(tr.ages),
		}
		if window > 0 {
			r.perSecond = float64(tr.messages) / window.Seconds()
		}
		if len(tr.gaps) > 0 {
			r.gap50, r.gap95, _ = agePercentiles(tr.gaps)
		}
		if len(tr.ages) > 0 {
			r.age50, r.age95, _ = agePercentiles(tr.ages)
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b symbolCadence) int { return cmp.Compare(a.symbol, b.symbol) })
	return out
}

// liquidSymbols are the contracts that a run with no -symbols reports: the
// perpetuals with the deepest books on every venue, the same on each so that the
// venues can be compared. They are named, not ranked by volume: a venue states
// volume in contracts or in coins and nothing here checks which (OKX's BTC volume
// is in contracts of 0.01, so it reads a hundred times too large), and ranking by
// how often a quote moves picks the flickering contracts rather than the liquid
// ones. A venue that lists none of them is reported with no row; name -symbols.
var liquidSymbols = []string{
	"BTC/USDT:USDT", "ETH/USDT:USDT", "SOL/USDT:USDT", "XRP/USDT:USDT", "DOGE/USDT:USDT",
}

// pick is the rows of the named symbols that the venue lists, in that order. One
// that sent nothing has a row with no messages.
func pick(rows []symbolCadence, symbols []string, listed map[string]struct{}) []symbolCadence {
	bySymbol := make(map[string]symbolCadence, len(rows))
	for _, r := range rows {
		bySymbol[r.symbol] = r
	}
	var out []symbolCadence
	for _, s := range symbols {
		if _, ok := listed[s]; !ok {
			continue
		}
		r, ok := bySymbol[s]
		if !ok {
			r = symbolCadence{symbol: s}
		}
		out = append(out, r)
	}
	return out
}

// cadenceReport is what one venue's stream came to.
type cadenceReport struct {
	venue      string
	err        error // why there is nothing to report
	window     time.Duration
	subscribed int             // symbols asked for
	all        []symbolCadence // every symbol that sent a message
	shown      []symbolCadence // the ones to print
	missing    []string        // asked for, and not listed by the venue
}

// total is the messages the venue sent over the window.
func (r cadenceReport) total() int {
	n := 0
	for _, s := range r.all {
		n += s.messages
	}
	return n
}

// quiet is how many symbols said something and never moved their quote.
func (r cadenceReport) quiet() int {
	n := 0
	for _, s := range r.all {
		if s.changes == 0 {
			n++
		}
	}
	return n
}

// runCadence is the cadence mode. It reports on w and returns an error when a
// venue could not be measured.
func runCadence(ctx context.Context, w io.Writer, o cadenceOptions, cfg *config.Config, logger *slog.Logger) error {
	if o.duration <= 0 {
		return errors.New("-duration must be positive")
	}
	reg := exchanges.BuildPublicRegistry(registryFor(cfg, o.venues), logger)
	reports := measureVenues(ctx, o, func(venue string) (quoteSource, error) {
		ex, err := reg.Get(venue)
		if err != nil {
			return nil, fmt.Errorf("%w: it is not a registered exchange", err)
		}
		return ex, nil
	})
	writeCadenceReport(w, o, reports)

	failed := 0
	for _, r := range reports {
		if r.err != nil {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d venues could not be measured", failed, len(reports))
	}
	return nil
}

// registryFor is cfg with exactly the venues asked for enabled, each with its
// own settings from the config where it has them.
func registryFor(cfg *config.Config, venues []string) *config.Config {
	own := *cfg
	own.Exchanges = nil
	for _, id := range venues {
		entry := config.ExchangeCfg{ID: id}
		for _, e := range cfg.Exchanges {
			if e.ID == id {
				entry = e
			}
		}
		// Public data only: whatever keys the config holds are not given to it.
		entry.Enabled, entry.APIKey, entry.Secret, entry.Passphrase = true, "", "", ""
		own.Exchanges = append(own.Exchanges, entry)
	}
	return &own
}

// measureVenues listens to every venue at once, as the collector runs them, and
// returns one report for each in the order asked for.
func measureVenues(ctx context.Context, o cadenceOptions, open func(venue string) (quoteSource, error)) []cadenceReport {
	reports := make([]cadenceReport, len(o.venues))
	var wg sync.WaitGroup
	for i, venue := range o.venues {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ex, err := open(venue)
			if err != nil {
				reports[i] = cadenceReport{venue: venue, err: err}
				return
			}
			reports[i] = measureCadence(ctx, ex, o)
		}()
	}
	wg.Wait()
	return reports
}

// measureCadence subscribes to the venue's tickers and reads them for the
// duration, which starts with the first message so that connecting is not part
// of it.
func measureCadence(ctx context.Context, ex quoteSource, o cadenceOptions) cadenceReport {
	rep := cadenceReport{venue: ex.ID()}

	mctx, cancel := context.WithTimeout(ctx, o.timeout)
	markets, err := ex.Markets(mctx)
	cancel()
	if err != nil {
		rep.err = fmt.Errorf("read markets: %w", err)
		return rep
	}
	filtered := domain.FilterMarkets(markets, o.filter)
	symbols, missing := cadenceSymbols(filtered, o.symbols)
	listed := make(map[string]struct{}, len(filtered))
	for _, m := range filtered {
		listed[m.Symbol] = struct{}{}
	}
	rep.missing = missing
	rep.subscribed = len(symbols)
	if len(missing) > 0 {
		rep.err = fmt.Errorf("does not list %s", strings.Join(missing, ", "))
		return rep
	}
	if len(symbols) == 0 {
		rep.err = errors.New("lists no market to read")
		return rep
	}

	sctx, stop := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = ex.Run(sctx)
	}()
	defer func() {
		stop()
		select { // the adapter closes its sockets for up to 3 s
		case <-runDone:
		case <-time.After(5 * time.Second):
		}
	}()

	ch, err := ex.Tickers(sctx, symbols)
	if err != nil {
		rep.err = fmt.Errorf("subscribe: %w", err)
		return rep
	}

	acc := newCadence()
	var (
		first    time.Time
		waitTime = time.NewTimer(o.timeout)
		deadline <-chan time.Time
		waitC    = waitTime.C // nil once the first ticker has come
	)
	defer waitTime.Stop()
listen:
	for {
		select {
		case <-ctx.Done():
			break listen
		case <-waitC:
			rep.err = fmt.Errorf("sent no ticker in %s", o.timeout)
			return rep
		case <-deadline:
			break listen
		case t, ok := <-ch:
			if !ok {
				if first.IsZero() {
					rep.err = errors.New("ticker stream closed without a ticker")
					return rep
				}
				break listen
			}
			if first.IsZero() {
				first = time.Now()
				deadline = time.After(o.duration)
				waitC = nil
			}
			acc.observe(t)
		}
	}
	if first.IsZero() {
		rep.err = ctx.Err()
		return rep
	}

	rep.window = time.Since(first)
	rep.all = acc.rows(rep.window)
	named := o.symbols
	if len(named) == 0 {
		named = liquidSymbols
	}
	rep.shown = pick(rep.all, named, listed)
	return rep
}

// cadenceSymbols is the symbols to subscribe to: the ones asked for, or every
// market the filter let through. missing are the asked-for ones that are not
// listed.
func cadenceSymbols(markets []domain.Market, asked []string) (symbols, missing []string) {
	listed := make(map[string]struct{}, len(markets))
	for _, m := range markets {
		listed[m.Symbol] = struct{}{}
	}
	if len(asked) == 0 {
		for _, m := range markets {
			symbols = append(symbols, m.Symbol)
		}
		slices.Sort(symbols)
		return symbols, nil
	}
	for _, s := range asked {
		if _, ok := listed[s]; ok {
			symbols = append(symbols, s)
		} else {
			missing = append(missing, s)
		}
	}
	return symbols, missing
}

// writeCadenceReport prints the report as markdown, to be pasted into an issue.
func writeCadenceReport(w io.Writer, o cadenceOptions, reports []cadenceReport) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	p("## Quote cadence\n\n")
	p("%d s read of each venue's tickers through Gembo's adapters, all venues at once. Times are as the adapter received them.\n\n", int(o.duration.Seconds()))
	for _, r := range reports {
		if r.err != nil {
			p("### %s\n\nNot measured: %v.\n\n", r.venue, r.err)
			continue
		}
		p("### %s\n\n", r.venue)
		p("%d messages in %.1f s from %d of %d symbols: **%s msg/s**; %d of them never moved their quote.\n\n",
			r.total(), r.window.Seconds(), len(r.all), r.subscribed, fmtRate(float64(r.total())/r.window.Seconds()), r.quiet())
		if len(r.shown) == 0 {
			continue
		}
		p("| symbol | msg/s | changes | gap p50 | gap p95 | exchange→received p50 | exchange→received p95 |\n")
		p("|---|---:|---:|---:|---:|---:|---:|\n")
		for _, s := range r.shown {
			p("| %s | %.1f | %d | %s | %s | %s | %s |\n",
				s.symbol, s.perSecond, s.changes,
				fmtDuration(s.gap50, s.gaps), fmtDuration(s.gap95, s.gaps),
				fmtDuration(s.age50, s.ages), fmtDuration(s.age95, s.ages))
		}
		p("\n")
	}
	if len(o.symbols) == 0 {
		p("Without -symbols every venue's USDT perpetuals are read, as the collector reads them, and the table is %s: the contracts with the deepest books everywhere. Name others with -symbols.\n\n", strings.Join(shortNames(liquidSymbols), ", "))
	}
	p("A gap is the time between one change of a symbol's bid or ask and the next, so `-` means it changed fewer than twice. exchange→received compares the venue's clock with this host's.\n")
}

// shortNames are the base assets of symbols such as BTC/USDT:USDT.
func shortNames(symbols []string) []string {
	out := make([]string, len(symbols))
	for i, s := range symbols {
		out[i], _, _ = strings.Cut(s, "/")
	}
	return out
}

// fmtRate prints a rate with the digits that mean something: a venue's total is
// in the thousands, a quiet symbol's is a fraction.
func fmtRate(perSecond float64) string {
	if perSecond >= 100 {
		return fmt.Sprintf("%.0f", perSecond)
	}
	return fmt.Sprintf("%.1f", perSecond)
}

// fmtDuration prints d, or "-" when it is a percentile of no samples.
func fmtDuration(d time.Duration, samples int) string {
	switch {
	case samples == 0:
		return "-"
	case d >= time.Second || d <= -time.Second:
		return fmt.Sprintf("%.2f s", d.Seconds())
	default:
		return fmt.Sprintf("%.0f ms", float64(d.Microseconds())/1000)
	}
}
