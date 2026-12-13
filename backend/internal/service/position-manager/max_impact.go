package positionmanager

// The max impact of an open (issue #177). An operator may give one, the most
// that the average fill of an order may be from the middle of its book. The API
// refuses the position when it is created if a book is already over it; here
// both books are read again right before each order that opens, at the size of
// that order: the pair of a single open, and each portion of a stepped one. An
// order over the limit, or one that cannot be checked, is not sent, and what is
// already open stays as the venues have it.
//
// The check comes before the order guard's approval for the order and before
// anything is written. It changes nothing the guard decides, and it sends
// nothing: internal/pkg/pairbooks reads public books only.
//
// No close reads a book, so none is held back for depth: not an operator's, the
// reactor's, the spread monitor's, a rollback or reconciliation. The executor
// takes one request at a time, so a close asked for while an open is under way
// waits for it, its book reads included (at most pairbooks.Timeout each). A size
// increase takes no max impact and is not checked.

import (
	"context"
	"errors"
	"fmt"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pairbooks"
)

// errMaxImpact is in the error of an order that the max impact kept from being
// sent.
var errMaxImpact = errors.New("max impact")

// WithDepthReaders sets the public order book reader of each venue, which an
// open with a max impact reads before each of its orders. Without one for a
// leg's venue, such an order is not sent.
func WithDepthReaders(readers map[string]base.DepthReader) Option {
	return func(t *Trader) { t.depthReaders = readers }
}

func (t *Trader) depthReader(exchangeID string) (base.DepthReader, bool) {
	r, ok := t.depthReaders[exchangeID]
	return r, ok
}

// openBooks is what both books said right before an order that opens.
type openBooks struct {
	longQuoted, longPredicted   decimal.Decimal
	shortQuoted, shortPredicted decimal.Decimal
	// The impact of closing all each leg holds once the order fills. Null when
	// the levels read cannot fill it.
	longExit, shortExit decimal.NullDecimal
}

// checkMaxImpact reads both books and says whether an order of qty base units on
// each leg may be sent under the position's max impact; longHeld and shortHeld
// are what the legs hold before it. It returns nil and no error for a position
// without a max impact, for which nothing is read.
func (t *Trader) checkMaxImpact(ctx context.Context, p *domain.Position, qty, longHeld, shortHeld decimal.Decimal) (*openBooks, error) {
	if !p.MaxImpactPct.IsPositive() {
		return nil, nil
	}
	refuse := func(why string) error {
		return fmt.Errorf("%w of %s%% not met, the order was not sent: %s", errMaxImpact, p.MaxImpactPct, why)
	}
	if t.marketStore == nil {
		return nil, refuse("no market data store, so the books cannot be checked")
	}

	books, issues, err := pairbooks.Source{Markets: t.marketStore, Reader: t.depthReader, Quality: t.quality}.
		Read(ctx, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	if err != nil {
		return nil, refuse(err.Error())
	}
	if books == nil {
		return nil, refuse(pairbooks.Describe(issues))
	}
	walked, err := books.Walk(qty)
	if err != nil {
		return nil, refuse(err.Error())
	}
	if over := pairbooks.OverLimit(walked, p.MaxImpactPct); len(over) > 0 {
		return nil, refuse(pairbooks.Describe(over))
	}

	out := &openBooks{
		longPredicted:  walked.Long.In.AvgPrice.Decimal,
		shortPredicted: walked.Short.In.AvgPrice.Decimal,
	}
	out.longQuoted, out.shortQuoted = books.Best()
	// For display: nothing is decided by what closing would cost.
	if w, err := books.Walk(longHeld.Add(qty)); err == nil {
		out.longExit = w.Long.Out.ImpactPct
	}
	if w, err := books.Walk(shortHeld.Add(qty)); err == nil {
		out.shortExit = w.Short.Out.ImpactPct
	}
	return out, nil
}

// predict writes on the records of the two open orders the price each was quoted
// and predicted at. A nil openBooks writes nothing.
func (b *openBooks) predict(long, short *domain.ExchangeOrder) {
	if b == nil {
		return
	}
	long.QuotedPrice, long.PredictedPrice = decimal.NewNullDecimal(b.longQuoted), decimal.NewNullDecimal(b.longPredicted)
	short.QuotedPrice, short.PredictedPrice = decimal.NewNullDecimal(b.shortQuoted), decimal.NewNullDecimal(b.shortPredicted)
}

// recordExit writes on the position what closing it was expected to cost when
// the order that just filled was sent. A nil openBooks writes nothing.
func (b *openBooks) recordExit(p *domain.Position) {
	if b == nil {
		return
	}
	p.LongExitImpactPct, p.ShortExitImpactPct = b.longExit, b.shortExit
}
