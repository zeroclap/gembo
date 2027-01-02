package domain

import (
	"slices"
	"strings"
)

// ArbitrageQuery says which of the stored opportunities of one strategy a read
// returns (issues #231 and #232). Rows come in the order of their members (see
// ArbitrageMember): a fixed order that does not move when a row is recomputed,
// so that a client that reads page after page sees every row that is stored
// throughout its read once, which an order by APR would not give.
type ArbitrageQuery struct {
	// Type is the strategy. Nothing matches without it.
	Type ArbitrageType
	// Symbol limits the read to that symbol's rows, spelled as the rows spell
	// it. Empty reads every symbol.
	Symbol string
	// After starts the read after that member: the Next of the page before. Empty
	// starts at the first.
	After string
	// Limit is the most rows to return. Zero reads every row.
	Limit int
}

// ArbitragePage is what a read returns.
type ArbitragePage struct {
	// Rows are the opportunities, in the order of their members. A member whose
	// row expired between the two steps of a read has none, so a page may hold
	// fewer rows than the limit while more follow.
	Rows []Arbitrage
	// Next is the After of the page that follows, empty when this one is the
	// last. It is a member, so a row stored later than this page was read, or
	// removed, changes nothing about the pages already read.
	Next string
}

// ArbitrageMember names a stored pair: the symbol, the strategy and the two
// exchanges in alphabetical order, as one string. It is what the set of stored
// pairs holds, and the position of a row in a read by pages: the pair is the
// same whichever way round its opportunity goes.
func ArbitrageMember(arbType ArbitrageType, symbol, exchangeA, exchangeB string) string {
	exchangeA, exchangeB = SortedExchanges(exchangeA, exchangeB)
	return symbol + "|" + string(arbType) + "|" + exchangeA + "|" + exchangeB
}

// SortedExchanges returns the two exchange IDs of a pair in alphabetical order,
// as they are in the key of its opportunity whichever is long.
func SortedExchanges(a, b string) (string, string) {
	if a <= b {
		return a, b
	}
	return b, a
}

// Pick chooses from the members of every stored pair those that the query
// reads, in order, and the Next of the page they make. A member that is not of
// the shape ArbitrageMember makes is left out.
func (q ArbitrageQuery) Pick(members []string) (picked []string, next string) {
	for _, m := range members {
		// symbol|type|exchangeA|exchangeB, taken apart without allocating: the
		// store holds a member for every pair of every symbol, and a read of one
		// symbol looks at them all.
		symbol, rest, ok := strings.Cut(m, "|")
		if !ok {
			continue
		}
		arbType, exchanges, ok := strings.Cut(rest, "|")
		if !ok || !strings.Contains(exchanges, "|") || arbType != string(q.Type) {
			continue
		}
		if (q.Symbol != "" && symbol != q.Symbol) || (q.After != "" && m <= q.After) {
			continue
		}
		picked = append(picked, m)
	}
	slices.Sort(picked)
	if q.Limit > 0 && len(picked) > q.Limit {
		picked = picked[:q.Limit]
		next = picked[len(picked)-1]
	}
	return picked, next
}
