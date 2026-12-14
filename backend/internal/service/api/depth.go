package api

// Depth at size for one pair (issue #176): both legs' order books are read when
// a simulation or an open preflight asks, walked with internal/pkg/depth, and
// thrown away. Nothing here sends an order or uses a credential.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/depth"
)

const (
	// depthLevels is how many levels a side are read: Binance's cheapest tier,
	// and enough up to $1,000 on the pairs measured on #162.
	depthLevels = 50
	// depthTimeout bounds one book read; a venue's first also loads its markets.
	// It is under the server's default write timeout, so that the reply says
	// which book was slow.
	depthTimeout = 8 * time.Second
	// depthErrorLimit bounds how much of a venue's error a reply repeats.
	depthErrorLimit = 200
)

// bookBudget is how often the API reads one venue's books: so many a second,
// with a burst of so many.
type bookBudget struct {
	perSecond float64
	burst     int
}

// depthBudgets keeps the API's book reads to about a tenth of each venue's
// documented IP limit (#162 §4), which the collectors on the same address also
// spend: a script looping over pairs is refused here, and they are not starved.
var depthBudgets = map[string]bookBudget{
	"bybit":   {10, 20}, // ~600 requests in 5 s, shared by the market endpoints
	"binance": {2, 10},  // 2,400 weight a minute, and a 50-level book weighs 2
	"okx":     {2, 10},  // 40 requests in 2 s
	"gate":    {2, 10},  // 200 requests in 10 s
}

// defaultBookBudget is for a venue that has no budget of its own.
var defaultBookBudget = bookBudget{1, 5}

// bookLimiter is a token bucket per venue. It never waits: a read over budget is
// refused, and whoever asked is told to come back.
type bookLimiter struct {
	mu      sync.Mutex
	buckets map[string]*bookBucket
}

type bookBucket struct {
	tokens float64
	at     time.Time // when tokens was last brought up to date
}

// take takes one read from each venue's budget, from all of them or from none.
// When one has none left it is returned, with how long until it has.
func (l *bookLimiter) take(venues ...string) (refused string, wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*bookBucket{}
	}
	now := time.Now()
	want := map[string]float64{}
	for _, v := range venues {
		want[v]++
	}
	for _, v := range venues {
		budget, ok := depthBudgets[v]
		if !ok {
			budget = defaultBookBudget
		}
		b := l.buckets[v]
		if b == nil {
			b = &bookBucket{tokens: float64(budget.burst), at: now}
			l.buckets[v] = b
		}
		b.tokens = math.Min(float64(budget.burst), b.tokens+now.Sub(b.at).Seconds()*budget.perSecond)
		b.at = now
		if missing := want[v] - b.tokens; missing > 0 {
			return v, time.Duration(missing / budget.perSecond * float64(time.Second))
		}
	}
	for v, n := range want {
		l.buckets[v].tokens -= n
	}
	return "", 0
}

// depthRefused is a read the API's own budget refused.
type depthRefused struct {
	venue string
	wait  time.Duration
}

func (e *depthRefused) Error() string {
	return fmt.Sprintf("too many order book reads of %s; try again in %s", e.venue, e.wait.Round(100*time.Millisecond))
}

// writeDepthRefused answers a request whose books the budget refused.
func writeDepthRefused(w http.ResponseWriter, e *depthRefused) {
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(e.wait.Seconds()))))
	writeErr(w, http.StatusTooManyRequests, "depth_rate_limited", e.Error())
}

// WithDepthReaders sets the order book reader of each venue, in place of the
// registry's adapters.
func WithDepthReaders(readers map[string]base.DepthReader) HandlerOption {
	return func(h *Handler) { h.depthReaders = readers }
}

// WithDepthWarnImpact sets the impact, in percent, above which an open preflight
// warns that a leg is thin. One that is not positive is ignored.
func WithDepthWarnImpact(pct decimal.Decimal) HandlerOption {
	return func(h *Handler) {
		if pct.IsPositive() {
			h.depthWarnImpact = pct
		}
	}
}

// depthReader is the book reader of a venue: its public adapter, when that reads
// books.
func (h *Handler) depthReader(exchangeID string) (base.DepthReader, bool) {
	if h.depthReaders != nil {
		r, ok := h.depthReaders[exchangeID]
		return r, ok
	}
	if h.registry == nil {
		return nil, false
	}
	ex, err := h.registry.Get(exchangeID)
	if err != nil {
		return nil, false
	}
	r, ok := ex.(base.DepthReader)
	return r, ok
}

// WarmDepth loads, in the background, what each registered venue's first book
// read would otherwise wait for: its market list, seconds of it on some venues.
// A venue that fails is loaded again by a later read.
func (h *Handler) WarmDepth() {
	if h.registry == nil {
		return
	}
	for _, ex := range h.registry.All() {
		warmer, ok := ex.(base.DepthWarmer)
		if !ok {
			continue
		}
		go func() {
			if err := warmer.WarmDepth(); err != nil {
				slog.Warn("warm order books", "exchange", ex.ID(), "error", err)
			}
		}()
	}
}

// legBook is one leg's book, read and checked.
type legBook struct {
	exchangeID   string
	side         domain.PositionSide
	contractSize decimal.Decimal
	book         base.OrderBook
}

func (b legBook) issue(reason, message string) domain.DepthIssue {
	return domain.DepthIssue{ExchangeID: b.exchangeID, Side: b.side, Reason: reason, Message: message}
}

// pairBooks are the books of both legs, each read once and usable.
type pairBooks struct{ long, short legBook }

// readPairBooks reads both legs' books, in parallel. It returns them only when
// both can be used, and otherwise says why not: nothing is worked out from one
// book, or from a book that is old or is none. The error is a *depthRefused when
// the API's budget refuses the read, and otherwise the store's.
func (h *Handler) readPairBooks(ctx context.Context, symbol, longID, shortID string) (*pairBooks, []domain.DepthIssue, error) {
	pair := &pairBooks{
		long:  legBook{exchangeID: longID, side: domain.PositionSideLong},
		short: legBook{exchangeID: shortID, side: domain.PositionSideShort},
	}
	legs := []*legBook{&pair.long, &pair.short}

	// What can be told without asking a venue comes first, so that a pair that
	// cannot be walked spends nothing.
	issues := []domain.DepthIssue{}
	readers := make([]base.DepthReader, len(legs))
	for i, leg := range legs {
		reader, ok := h.depthReader(leg.exchangeID)
		if !ok {
			issues = append(issues, leg.issue(domain.DepthNoReader, "no order book is read for this exchange"))
			continue
		}
		readers[i] = reader
		m, err := h.store.GetMarket(ctx, leg.exchangeID, symbol)
		if err != nil {
			return nil, nil, fmt.Errorf("load market %s/%s: %w", leg.exchangeID, symbol, err)
		}
		switch {
		case m == nil:
			issues = append(issues, leg.issue(domain.DepthNoMarket, "the market is not known"))
		case m.SettleAsset != m.QuoteAsset:
			issues = append(issues, leg.issue(domain.DepthNoMarket, "not a linear contract: its sizes are not in the base asset"))
		case !m.ContractSize.IsPositive():
			// Never taken as 1: see internal/pkg/depth.
			issues = append(issues, leg.issue(domain.DepthNoMarket, "the market states no contract size"))
		default:
			leg.contractSize = m.ContractSize
		}
	}
	if len(issues) > 0 {
		return nil, issues, nil
	}

	if venue, wait := h.bookLimit.take(longID, shortID); venue != "" {
		return nil, nil, &depthRefused{venue: venue, wait: wait}
	}

	failed := make([]*domain.DepthIssue, len(legs))
	var wg sync.WaitGroup
	for i, leg := range legs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			requestCtx, cancel := context.WithTimeout(ctx, depthTimeout)
			defer cancel()
			// CCXT cannot be cancelled: a call that outlives the request is left
			// to end on its own.
			book, err := ccxtutil.WatchWithContext(requestCtx, func() (base.OrderBook, error) {
				return readers[i].FetchOrderBook(requestCtx, symbol, depthLevels)
			})
			if err != nil {
				slog.Warn("read order book", "exchange", leg.exchangeID, "symbol", symbol, "error", err)
				issue := leg.issue(domain.DepthReadFailed, "the book could not be read: "+shortError(err))
				failed[i] = &issue
				return
			}
			if err := book.CheckUsable(time.Now(), h.quality); err != nil {
				issue := leg.issue(domain.DepthUnusableBook, "the book cannot be used: "+err.Error())
				failed[i] = &issue
				return
			}
			leg.book = book
		}()
	}
	wg.Wait()

	for _, f := range failed {
		if f != nil {
			issues = append(issues, *f)
		}
	}
	if len(issues) > 0 {
		return nil, issues, nil
	}
	return pair, issues, nil
}

// shortError is a venue's error on one line and no longer than a reply should
// repeat. CCXT can put a whole page in one.
func shortError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("no answer in %s", depthTimeout)
	}
	text := []rune(strings.Join(strings.Fields(err.Error()), " "))
	if len(text) > depthErrorLimit {
		return string(text[:depthErrorLimit]) + "..."
	}
	return string(text)
}

// walk walks qty base units in and out of both books.
func (p *pairBooks) walk(qty decimal.Decimal) (*domain.PairDepth, error) {
	w, err := depth.WalkPair(p.long.book.Depth(p.long.contractSize), p.short.book.Depth(p.short.contractSize), qty)
	if err != nil {
		return nil, fmt.Errorf("walk the order books: %w", err)
	}
	return &domain.PairDepth{
		Quantity:       qty,
		Long:           p.long.depth(w.LongIn, w.LongOut),
		Short:          p.short.depth(w.ShortIn, w.ShortOut),
		EntrySpreadPct: w.EntrySpreadPct,
		ExitSpreadPct:  w.ExitSpreadPct,
	}, nil
}

func (b legBook) depth(in, out depth.Result) domain.LegDepth {
	fill := func(r depth.Result) domain.DepthFill {
		return domain.DepthFill{
			AvgPrice:      r.AvgPrice,
			WorstPrice:    r.WorstPrice,
			ImpactPct:     r.ImpactPct,
			BeyondBestPct: r.BeyondBestPct,
			Exhausted:     r.Exhausted,
			ImpactOverPct: r.ImpactOverPct,
		}
	}
	return domain.LegDepth{
		ExchangeID: b.exchangeID,
		In:         fill(in),
		Out:        fill(out),
		BookTime:   b.book.SourceTime,
		AgeMs:      max(0, b.book.ReceivedAt.Sub(b.book.SourceTime).Milliseconds()),
	}
}

// simulationDepth is the depth of one simulated size. A size of zero buys
// nothing, so nothing is read. The issues say why the costs that need the books
// cannot be given: that they could not be used, or that a leg's levels do not
// hold the size.
func (h *Handler) simulationDepth(
	ctx context.Context, symbol, longID, shortID string, qty decimal.Decimal,
) (*domain.PairDepth, []domain.DepthIssue, error) {
	if !qty.IsPositive() {
		return nil, []domain.DepthIssue{}, nil
	}
	books, issues, err := h.readPairBooks(ctx, symbol, longID, shortID)
	if err != nil || books == nil {
		return nil, issues, err
	}
	d, err := books.walk(qty)
	if err != nil {
		return nil, nil, err
	}
	for _, leg := range []struct {
		book  legBook
		depth domain.LegDepth
	}{{books.long, d.Long}, {books.short, d.Short}} {
		for _, way := range []struct {
			name string
			fill domain.DepthFill
		}{{"going in", leg.depth.In}, {"coming out", leg.depth.Out}} {
			if !way.fill.Exhausted {
				continue
			}
			issues = append(issues, leg.book.issue(domain.DepthNotEnoughDepth, fmt.Sprintf(
				"%s, the %d levels read hold less than %s: the impact is %s",
				way.name, depthLevels, qty.Round(8), impactText(way.fill))))
		}
	}
	return d, issues, nil
}

// impactText is a fill's impact as a message states it.
func impactText(f domain.DepthFill) string {
	switch {
	case !f.Exhausted:
		return f.ImpactPct.Decimal.Round(4).String() + "%"
	case f.ImpactOverPct.Valid:
		return "over " + f.ImpactOverPct.Decimal.Round(4).String() + "%"
	}
	return "unknown, with no levels"
}

// preflightDepth is what the books say of an open: of the whole size and, when
// it goes in several orders, of one portion of it.
type preflightDepth struct {
	whole, portion *domain.PairDepth
	issues         []domain.DepthIssue
}

// openDepth reads the books once and walks them at the whole size of an open,
// and at one portion when it is stepped. portion is zero when it is not.
func (h *Handler) openDepth(ctx context.Context, symbol, longID, shortID string, whole, portion decimal.Decimal) (preflightDepth, error) {
	var out preflightDepth
	books, issues, err := h.readPairBooks(ctx, symbol, longID, shortID)
	out.issues = issues
	if err != nil || books == nil {
		return out, err
	}
	if out.whole, err = books.walk(whole); err != nil {
		return out, err
	}
	if portion.IsPositive() {
		if out.portion, err = books.walk(portion); err != nil {
			return out, err
		}
	}
	return out, nil
}

// warnings names each leg that is thin at the size of the open: one the levels
// read cannot fill, or else one whose impact, going in or coming out, is above
// limit. They never refuse an open (#162, D1).
func (d preflightDepth) warnings(limit decimal.Decimal) []openPreflightItem {
	if d.whole == nil {
		return nil
	}
	var warns []openPreflightItem
	for _, leg := range []struct {
		name           string
		whole, portion domain.LegDepth
	}{{name: "long", whole: d.whole.Long}, {name: "short", whole: d.whole.Short}} {
		if d.portion != nil {
			leg.portion = d.portion.Long
			if leg.name == "short" {
				leg.portion = d.portion.Short
			}
		}
		in, out := leg.whole.In, leg.whole.Out
		exhausted := in.Exhausted || out.Exhausted
		if !exhausted && !in.ImpactPct.Decimal.GreaterThan(limit) && !out.ImpactPct.Decimal.GreaterThan(limit) {
			continue
		}

		code, what := domain.WarningThinDepth, fmt.Sprintf("above %s%%", limit)
		if exhausted {
			code, what = domain.WarningDepthExhausted, fmt.Sprintf("the %d levels read cannot fill it", depthLevels)
		}
		message := fmt.Sprintf("%s %s leg: at the whole size of %s the impact is %s going in and %s coming out, %s",
			leg.whole.ExchangeID, leg.name, d.whole.Quantity.Round(8), impactText(in), impactText(out), what)
		if d.portion != nil {
			message += fmt.Sprintf("; at one portion of %s it is %s and %s",
				d.portion.Quantity.Round(8), impactText(leg.portion.In), impactText(leg.portion.Out))
		}
		warns = append(warns, openPreflightItem{Code: code, Exchange: leg.whole.ExchangeID, Field: "depth", Message: message})
	}
	return warns
}
