// Package depth says what a market order of a given size would fill at in an
// order book, and how much rests near the best price (issue #175). It is pure
// arithmetic on levels already read: it reads nothing.
//
// Levels hold contracts, as order amounts do, and the caller gives the market's
// contract size. Every quantity that goes in or comes out is in base units, and
// every value is in the quote currency. OKX's BTC contract is 0.01 BTC and
// Gate's 0.0001 BTC, so a level read as base units would be 100 or 10,000 times
// too deep: a contract size that is not positive is an error, never taken as 1.
//
// Nothing is extrapolated. When the levels hold less than the size there is no
// price, only a bound: the impact is more than what it would be if the rest
// filled at the last level, which it cannot, since every level not read is
// worse.
//
// A walk is of one snapshot of a book. An order sent later pays what is in the
// book when it arrives.
package depth

import (
	"errors"
	"fmt"

	"github.com/shopspring/decimal"
)

var hundred = decimal.NewFromInt(100)

// Level is one price level of an order book: the price, and the size resting at
// it in contracts. Both are positive.
type Level struct {
	Price  decimal.Decimal `json:"price"`
	Amount decimal.Decimal `json:"amount"`
}

// Side is one side of an order book.
type Side int

// The two sides of a book. A market sell walks the bids, which reach down from
// the best price; a market buy walks the asks, which reach up.
const (
	Bids Side = iota + 1
	Asks
)

// Book is one market's order book, each side best price first, with what one of
// its contracts holds.
type Book struct {
	Bids         []Level
	Asks         []Level
	ContractSize decimal.Decimal // base units in one contract
}

// Mid is the middle of the best bid and the best ask. It reports false when a
// side is empty.
func (b Book) Mid() (decimal.Decimal, bool) {
	if len(b.Bids) == 0 || len(b.Asks) == 0 {
		return decimal.Zero, false
	}
	return b.Bids[0].Price.Add(b.Asks[0].Price).Div(decimal.NewFromInt(2)), true
}

// Result is what a market order would take from one side of a book.
type Result struct {
	// Filled is what the levels gave, in base units: the size asked for, or
	// less when they are exhausted.
	Filled decimal.Decimal
	// Exhausted says the levels hold less than the size asked for.
	Exhausted bool

	// AvgPrice is the average fill price, WorstPrice the price of the deepest
	// level touched and ImpactPct how far AvgPrice is from the mid, in percent
	// of the mid. BeyondBestPct is how far AvgPrice is from the best price, in
	// the same percent: the impact less half the bid-ask width, for a caller
	// whose prices are already the best ones. All four are null when the levels
	// are exhausted.
	AvgPrice      decimal.NullDecimal
	WorstPrice    decimal.NullDecimal
	ImpactPct     decimal.NullDecimal
	BeyondBestPct decimal.NullDecimal

	// ImpactOverPct is set only when the levels are exhausted: the impact of
	// the size is more than this. Null when there were no levels at all.
	ImpactOverPct decimal.NullDecimal
}

// Fill walks levels, best price first, for qty base units. mid is the middle of
// the book the levels are one side of, which the impact is measured from.
func Fill(levels []Level, mid, contractSize, qty decimal.Decimal) (Result, error) {
	switch {
	case !qty.IsPositive():
		return Result{}, fmt.Errorf("size %s is not positive", qty)
	case !contractSize.IsPositive():
		return Result{}, fmt.Errorf("contract size %s is not positive", contractSize)
	case !mid.IsPositive():
		return Result{}, fmt.Errorf("mid price %s is not positive", mid)
	}

	remaining, cost := qty, decimal.Zero
	var last decimal.Decimal
	for _, l := range levels {
		take := decimal.Min(remaining, l.Amount.Mul(contractSize))
		cost = cost.Add(take.Mul(l.Price))
		remaining = remaining.Sub(take)
		last = l.Price
		if remaining.IsZero() {
			break
		}
	}

	res := Result{Filled: qty.Sub(remaining), Exhausted: remaining.IsPositive()}
	impact := func(avg decimal.Decimal) decimal.NullDecimal {
		return decimal.NewNullDecimal(avg.Sub(mid).Abs().Div(mid).Mul(hundred))
	}
	if !res.Exhausted {
		avg := cost.Div(qty)
		res.AvgPrice = decimal.NewNullDecimal(avg)
		res.WorstPrice = decimal.NewNullDecimal(last)
		res.ImpactPct = impact(avg)
		res.BeyondBestPct = decimal.NewNullDecimal(avg.Sub(levels[0].Price).Abs().Div(mid).Mul(hundred))
		return res, nil
	}
	if len(levels) > 0 {
		res.ImpactOverPct = impact(cost.Add(remaining.Mul(last)).Div(qty))
	}
	return res, nil
}

// Within is the value, in the quote currency, of what rests within bandPct
// percent of the best price on one side of a book.
func Within(side Side, levels []Level, contractSize, bandPct decimal.Decimal) decimal.Decimal {
	total := decimal.Zero
	if len(levels) == 0 {
		return total
	}
	best := levels[0].Price
	band := best.Mul(bandPct).Div(hundred)
	for _, l := range levels {
		within := l.Price.Sub(best).Abs().LessThanOrEqual(band)
		wrongWay := (side == Bids && l.Price.GreaterThan(best)) || (side == Asks && l.Price.LessThan(best))
		if !within || wrongWay {
			continue
		}
		total = total.Add(l.Price.Mul(l.Amount).Mul(contractSize))
	}
	return total
}

// PairWalk is one size walked through the books of a pair: long one market and
// short another, the same quantity on each.
type PairWalk struct {
	// LongMid and ShortMid are the middle of each book's best bid and best ask,
	// which its impacts are measured from. They are positive: a walk of a book
	// without one is an error.
	LongMid  decimal.Decimal
	ShortMid decimal.Decimal

	LongIn   Result // going in, the long leg buys the asks
	ShortIn  Result // and the short leg sells the bids
	LongOut  Result // coming out, the long leg sells the bids
	ShortOut Result // and the short leg buys the asks

	// The spreads at size, in percent of the middle of the two prices, as the
	// opportunities state the spread at the best prices: what is sold less what
	// is bought, so that a positive value is a gain. EntrySpreadPct is the
	// short's average less the long's going in, and ExitSpreadPct the long's
	// less the short's coming out. Each is null when a leg it needs is
	// exhausted.
	EntrySpreadPct decimal.NullDecimal
	ExitSpreadPct  decimal.NullDecimal
}

// WalkPair walks qty base units in and out of both legs. Each book must hold
// both sides.
func WalkPair(long, short Book, qty decimal.Decimal) (PairWalk, error) {
	longMid, ok := long.Mid()
	if !ok {
		return PairWalk{}, errors.New("long leg: a side of the book is empty")
	}
	shortMid, ok := short.Mid()
	if !ok {
		return PairWalk{}, errors.New("short leg: a side of the book is empty")
	}

	w := PairWalk{LongMid: longMid, ShortMid: shortMid}
	for _, walk := range []struct {
		name   string
		into   *Result
		levels []Level
		mid    decimal.Decimal
		size   decimal.Decimal
	}{
		{"long leg", &w.LongIn, long.Asks, longMid, long.ContractSize},
		{"short leg", &w.ShortIn, short.Bids, shortMid, short.ContractSize},
		{"long leg", &w.LongOut, long.Bids, longMid, long.ContractSize},
		{"short leg", &w.ShortOut, short.Asks, shortMid, short.ContractSize},
	} {
		res, err := Fill(walk.levels, walk.mid, walk.size, qty)
		if err != nil {
			return PairWalk{}, fmt.Errorf("%s: %w", walk.name, err)
		}
		*walk.into = res
	}

	w.EntrySpreadPct = spreadPct(w.ShortIn.AvgPrice, w.LongIn.AvgPrice)
	w.ExitSpreadPct = spreadPct(w.LongOut.AvgPrice, w.ShortOut.AvgPrice)
	return w, nil
}

// spreadPct is sell less buy, in percent of the middle of the two.
func spreadPct(sell, buy decimal.NullDecimal) decimal.NullDecimal {
	if !sell.Valid || !buy.Valid {
		return decimal.NullDecimal{}
	}
	mid := sell.Decimal.Add(buy.Decimal).Div(decimal.NewFromInt(2))
	if !mid.IsPositive() {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(sell.Decimal.Sub(buy.Decimal).Div(mid).Mul(hundred))
}
