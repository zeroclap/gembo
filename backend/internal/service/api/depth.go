package api

// Depth at size for one pair (issues #176 and #177): both legs' order books are
// read when a simulation, an open preflight or an open with a max impact asks,
// walked with internal/pkg/depth, and thrown away. Nothing here sends an order or
// uses a credential. internal/pkg/pairbooks reads them, and position-manager
// reads them the same way before each order. The read under the API's budget,
// and the simulation's walk, are internal/pkg/marketapi/books.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/marketapi/books"
	"github.com/zeroclap/gembo/internal/pkg/pairbooks"
)

// The codes of an open refused for its max impact.
const (
	codeDepthLimit       = "depth_limit"       // a leg is over the limit, or cannot be filled
	codeDepthUnavailable = "depth_unavailable" // the limit cannot be checked
)

// parseMaxImpact reads the max impact of an open from max_impact_pct, or from
// slippage_pct, the older name for it. Zero is no limit, which is what neither
// field gives: one that is given must be a positive number.
func parseMaxImpact(maxImpact, slippage string) (decimal.Decimal, error) {
	name, value := "max_impact_pct", maxImpact
	if slippage != "" {
		if maxImpact != "" {
			return decimal.Zero, errors.New("give max_impact_pct or slippage_pct, not both: they are one limit")
		}
		name, value = "slippage_pct", slippage
	}
	if value == "" {
		return decimal.Zero, nil
	}
	limit, err := decimal.NewFromString(value)
	if err != nil || !limit.IsPositive() {
		return decimal.Zero, fmt.Errorf("%s must be a positive number; leave it out for no limit", name)
	}
	return limit, nil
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

// books reads the books of a pair under this API's own budget: for the market
// handlers' simulations, and for the preflight and the create of a position.
func (h *Handler) books() books.Reader {
	return books.Reader{Markets: h.store, Venue: h.depthReader, Quality: h.quality, Budget: &h.bookLimit}
}

// readPairBooks reads both legs' books for a request, against the API's own
// budget. The error is a *marketapi.Busy when the budget refuses the read, and
// otherwise the store's.
func (h *Handler) readPairBooks(ctx context.Context, symbol, longID, shortID string) (*pairbooks.Books, []domain.DepthIssue, error) {
	return h.books().Read(ctx, symbol, longID, shortID)
}

// preflightDepth is what the books say of an open: of the whole size and, when
// it goes in several orders, of one portion of it. books are what they were read
// from, nil when they could not be used.
type preflightDepth struct {
	books          *pairbooks.Books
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
	out.books = books
	if out.whole, err = books.Walk(whole); err != nil {
		return out, err
	}
	if portion.IsPositive() {
		if out.portion, err = books.Walk(portion); err != nil {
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
			code, what = domain.WarningDepthExhausted, fmt.Sprintf("the %d levels read cannot fill it", pairbooks.Levels)
		}
		message := fmt.Sprintf("%s %s leg: at the whole size of %s the impact is %s going in and %s coming out, %s",
			leg.whole.ExchangeID, leg.name, d.whole.Quantity.Round(8), pairbooks.ImpactText(in), pairbooks.ImpactText(out), what)
		if d.portion != nil {
			message += fmt.Sprintf("; at one portion of %s it is %s and %s",
				d.portion.Quantity.Round(8), pairbooks.ImpactText(leg.portion.In), pairbooks.ImpactText(leg.portion.Out))
		}
		warns = append(warns, openPreflightItem{Code: code, Exchange: leg.whole.ExchangeID, Field: "depth", Message: message})
	}
	return warns
}

// limitRefusals is why an open with a max impact of limit percent, sent in
// orders of these base quantities, is refused (issue #177): the books could not
// be used, or one leg's fill of the largest order is over the limit going in.
// The preflight reports them and position creation enforces them, and
// position-manager checks the same again before each order.
func (d preflightDepth) limitRefusals(limit decimal.Decimal, orders []decimal.Decimal) ([]openPreflightItem, error) {
	item := func(code string, issue domain.DepthIssue) openPreflightItem {
		return openPreflightItem{Code: code, Exchange: issue.ExchangeID, Field: "depth",
			Message: fmt.Sprintf("%s %s leg: %s", issue.ExchangeID, issue.Side, issue.Message)}
	}
	var out []openPreflightItem
	if d.books == nil {
		for _, issue := range d.issues {
			out = append(out, item(codeDepthUnavailable, issue))
		}
		return out, nil
	}
	largest := decimal.Zero
	for _, q := range orders {
		largest = decimal.Max(largest, q)
	}
	// An order floored to nothing has no size to walk; the size limits refuse it.
	if !largest.IsPositive() {
		return nil, nil
	}
	walked, err := d.books.Walk(largest)
	if err != nil {
		return nil, err
	}
	for _, issue := range pairbooks.OverLimit(walked, limit) {
		out = append(out, item(codeDepthLimit, issue))
	}
	return out, nil
}
