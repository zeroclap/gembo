package marginrisk

import (
	"errors"
	"fmt"

	"github.com/shopspring/decimal"
)

// The estimate of what margin does to a liquidation price, on isolated margin of
// a linear contract. With q base units, a maintenance margin of the share m of
// the notional, and margin M, a leg is liquidated at the price where
// M + PnL = m*q*price, so that each unit of margin moves that price away by
// 1/(q*(1-m)) for a long leg and 1/(q*(1+m)) for a short one. A venue's
// maintenance rate steps up with the notional and it may hold back a closing
// fee, so what comes of a transfer can differ a little.

var (
	one = decimal.NewFromInt(1)
	// The highest share of the notional taken for a maintenance rate, and how far
	// below 0 one worked out from rounded figures may be.
	maxRate  = decimal.RequireFromString("0.5")
	rounding = decimal.RequireFromString("-0.01")
)

// Held is what a venue stated of what a leg holds.
type Held struct {
	BaseQty           decimal.Decimal
	Collateral        decimal.Decimal // with unrealized P&L, as the venues state it
	MaintenanceMargin decimal.Decimal
	Notional          decimal.Decimal
}

// MaintenanceRate is the leg's maintenance margin as a share of its notional:
// the venue's two figures or, when it states no maintenance margin, what its
// liquidation price says of it.
func MaintenanceRate(l Leg, h Held) (decimal.Decimal, error) {
	var rate decimal.Decimal
	switch {
	case h.MaintenanceMargin.IsPositive() && h.Notional.IsPositive():
		rate = h.MaintenanceMargin.Div(h.Notional)
	case h.Collateral.IsPositive() && h.BaseQty.IsPositive() && l.LiquidationPrice.IsPositive() && l.MarkPrice.IsPositive():
		perUnit := h.Collateral.Div(h.BaseQty)
		moved := l.LiquidationPrice.Sub(l.MarkPrice)
		if l.Side == "short" {
			moved = moved.Neg()
		}
		rate = perUnit.Add(moved).Div(l.LiquidationPrice)
	default:
		return rate, errors.New("the venue states neither a maintenance margin nor the figures to work it out from")
	}
	if rate.LessThan(rounding) || rate.GreaterThan(maxRate) {
		return rate, fmt.Errorf("the venue's figures give a maintenance rate of %s, which cannot be right", rate.Round(4))
	}
	return decimal.Max(rate, decimal.Zero), nil
}

// perPrice is the margin that moves the liquidation price by 1.
func perPrice(side string, baseQty, rate decimal.Decimal) decimal.Decimal {
	if side == "short" {
		return baseQty.Mul(one.Add(rate))
	}
	return baseQty.Mul(one.Sub(rate))
}

// After is where amount of margin is expected to put the leg's liquidation
// price. A long leg's can reach 0: it cannot be liquidated then.
func After(l Leg, h Held, amount decimal.Decimal) (decimal.Decimal, error) {
	rate, err := MaintenanceRate(l, h)
	if err != nil {
		return decimal.Zero, err
	}
	if !l.LiquidationPrice.IsPositive() || !h.BaseQty.IsPositive() {
		return decimal.Zero, errors.New("the liquidation price or the size is not known")
	}
	move := amount.Div(perPrice(l.Side, h.BaseQty, rate))
	if l.Side == "short" {
		return l.LiquidationPrice.Add(move), nil
	}
	return decimal.Max(l.LiquidationPrice.Sub(move), decimal.Zero), nil
}

// ErrAlreadyThere is a distance the leg has already.
var ErrAlreadyThere = errors.New("the leg is that far from liquidation already")

// Needed is the margin that is expected to put the liquidation price distancePct
// of the leg's price away from it, rounded up to 4 decimals.
func Needed(l Leg, h Held, distancePct decimal.Decimal) (decimal.Decimal, error) {
	price := l.Price()
	if !price.Valid || !l.LiquidationPrice.IsPositive() || !h.BaseQty.IsPositive() {
		return decimal.Zero, errors.New("the price, the liquidation price or the size is not known")
	}
	rate, err := MaintenanceRate(l, h)
	if err != nil {
		return decimal.Zero, err
	}
	share := distancePct.Div(hundred)
	wanted := price.Decimal.Mul(one.Sub(share))
	gap := l.LiquidationPrice.Sub(wanted)
	if l.Side == "short" {
		wanted = price.Decimal.Mul(one.Add(share))
		gap = wanted.Sub(l.LiquidationPrice)
	}
	if !gap.IsPositive() {
		return decimal.Zero, ErrAlreadyThere
	}
	return gap.Mul(perPrice(l.Side, h.BaseQty, rate)).RoundCeil(4), nil
}
