package arbitrage

import (
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// topOfBook gives what can be traded on both legs of a pair at the quoted
// prices, in USD (issue #174). Going in, the long leg lifts its ask and the short
// leg hits its bid; coming out, each takes the other side. Each value is the
// smaller of the two legs', and is null when either size is unknown: an unknown
// size is not an empty book.
func topOfBook(long, short domain.Ticker) (entry, exit decimal.NullDecimal) {
	entry = smallerValue(long.Ask, long.AskQty, short.Bid, short.BidQty)
	exit = smallerValue(long.Bid, long.BidQty, short.Ask, short.AskQty)
	return entry, exit
}

// smallerValue is the smaller of qtyA at priceA and qtyB at priceB.
func smallerValue(priceA decimal.Decimal, qtyA decimal.NullDecimal, priceB decimal.Decimal, qtyB decimal.NullDecimal) decimal.NullDecimal {
	if !qtyA.Valid || !qtyB.Valid {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(decimal.Min(qtyA.Decimal.Mul(priceA), qtyB.Decimal.Mul(priceB)))
}
