// Package marginrisk works out what a venue's figures say of a leg's margin and
// of how far it is from liquidation (issue #352). It reads nothing and sends
// nothing.
package marginrisk

import (
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var two = decimal.NewFromInt(2)

// Added says whether a venue's position, read before and after a transfer, shows
// that amount of margin was added to it. contractSize turns its contracts into
// base units, and leg is "long" or "short".
//
// It never takes a move of the price for the transfer, so where it cannot tell it
// says no. Two things show a transfer:
//
//   - The margin itself. Some venues count unrealized P&L in the collateral and
//     some do not, so both the collateral and the collateral less the P&L have to
//     have risen by half of amount: one of the two is the change of the margin
//     alone, whichever venue it is.
//   - The liquidation price, which on isolated margin does not follow the price:
//     it has moved away by at least half of what amount buys, amount over twice
//     the leg's base units. A long leg's that is stated no more, with the margin
//     up, has moved below zero.
//
// Neither is looked for when the leg's size changed between the reads.
func Added(before, after domain.MarginFigures, leg string, contractSize, amount decimal.Decimal) bool {
	if !after.Contracts.IsPositive() || !after.Contracts.Equal(before.Contracts) || !amount.IsPositive() {
		return false
	}
	half := amount.Div(two)

	var rose, roseWithoutPnL decimal.Decimal
	if before.Collateral.IsPositive() && after.Collateral.IsPositive() {
		rose = after.Collateral.Sub(before.Collateral)
		roseWithoutPnL = rose.Sub(after.UnrealizedPnL.Sub(before.UnrealizedPnL))
	}
	if rose.GreaterThanOrEqual(half) && roseWithoutPnL.GreaterThanOrEqual(half) {
		return true
	}

	qty := after.Contracts.Mul(contractSize)
	if !before.LiquidationPrice.IsPositive() || !qty.IsPositive() {
		return false
	}
	if !after.LiquidationPrice.IsPositive() {
		return leg == "long" && rose.IsPositive() && roseWithoutPnL.IsPositive()
	}
	moved := after.LiquidationPrice.Sub(before.LiquidationPrice)
	if leg == "long" {
		moved = moved.Neg()
	}
	return moved.GreaterThanOrEqual(half.Div(qty))
}
