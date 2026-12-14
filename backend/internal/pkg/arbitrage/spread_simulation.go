package arbitrage

import (
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// SpreadQuantity is the quantity, in base units, that a spread simulation's size
// buys on each leg at the middle of the two quotes, and so the one to walk the
// books with. It is zero when there is no price.
func SpreadQuantity(arb domain.SpreadArbitrage, req domain.SpreadSimulationRequest) decimal.Decimal {
	mid := arb.BuyAsk.Add(arb.SellBid).Div(dec2)
	if !mid.IsPositive() {
		return decimal.Zero
	}
	return req.PositionSize.Div(mid)
}

// SimulateSpread computes the P&L simulation for a spread arbitrage opportunity.
// This is a pure function — it does not touch the store.
//
// The two spreads are at different prices: the entry spread at the ones for
// opening, and the target at the ones for closing (domain.ExitSpreadPct, which is
// also what a position's target is compared with). Both bid-ask widths are
// therefore already in the capture, so depth, both legs' books walked at
// SpreadQuantity, adds only what a fill loses beyond the best prices, each way.
// req.SlippagePct is charged on top. Without a figure a way needs, its cost, the
// total, the net and the break-even are left unknown; depth is nil when the books
// could not be used.
func SimulateSpread(arb domain.SpreadArbitrage, req domain.SpreadSimulationRequest, depth *domain.PairDepth) domain.SpreadSimulationResult {
	size := req.PositionSize
	slippage := req.SlippagePct

	entrySpreadPct := arb.SpreadPct
	targetSpreadPct := req.TargetSpreadPct

	// Spread capture: the percentage points of spread we expect to capture
	// when spread narrows from entry to target.
	spreadCapturePct := entrySpreadPct.Sub(targetSpreadPct)
	spreadCaptureUsd := spreadCapturePct.Div(dec100).Mul(size)

	var entryBook, exitBook bookPcts
	if depth != nil {
		entryBook = bookPcts{depth.Long.In.BeyondBestPct, depth.Short.In.BeyondBestPct}
		exitBook = bookPcts{depth.Long.Out.BeyondBestPct, depth.Short.Out.BeyondBestPct}
	}
	entryDepthCost := entryBook.cost(size)
	exitDepthCost := exitBook.cost(size)

	// Entry cost: open fees, the book and the allowance. Exit cost the same.
	openFeesUsd := arb.Fees.OpenFeesPct.Div(dec100).Mul(size)
	closeFeesUsd := arb.Fees.CloseFeesPct.Div(dec100).Mul(size)
	allowance := slippage.Div(dec100).Mul(size)

	var entryCost, exitCost, totalCost decimal.NullDecimal
	if entryDepthCost.Valid {
		entryCost = decimal.NewNullDecimal(openFeesUsd.Add(allowance).Add(entryDepthCost.Decimal))
	}
	if exitDepthCost.Valid {
		exitCost = decimal.NewNullDecimal(closeFeesUsd.Add(allowance).Add(exitDepthCost.Decimal))
	}
	if entryCost.Valid && exitCost.Valid {
		totalCost = decimal.NewNullDecimal(entryCost.Decimal.Add(exitCost.Decimal))
	}

	grossPnl := spreadCaptureUsd

	// Breakeven: the target spread at which net P&L = 0.
	// breakeven_spread = entry_spread - (total_cost / size * 100)
	var netPnl, netPnlPct, breakevenSpreadPct decimal.NullDecimal
	if totalCost.Valid {
		netPnl = decimal.NewNullDecimal(grossPnl.Sub(totalCost.Decimal))
		netPnlPct = decimal.NewNullDecimal(decimal.Zero)
		breakevenSpreadPct = decimal.NewNullDecimal(decimal.Zero)
		if size.IsPositive() {
			netPnlPct = decimal.NewNullDecimal(netPnl.Decimal.Div(size).Mul(dec100))
			breakevenSpreadPct = decimal.NewNullDecimal(entrySpreadPct.Sub(totalCost.Decimal.Div(size).Mul(dec100)))
		}
	}

	return domain.SpreadSimulationResult{
		PositionSize:       size,
		EntrySpreadPct:     entrySpreadPct,
		TargetSpreadPct:    targetSpreadPct,
		SpreadCapturePct:   spreadCapturePct,
		SpreadCaptureUsd:   spreadCaptureUsd,
		EntryCost:          entryCost,
		ExitCost:           exitCost,
		TotalCost:          totalCost,
		EntryDepthCost:     entryDepthCost,
		ExitDepthCost:      exitDepthCost,
		AllowanceCost:      allowance,
		Depth:              depth,
		GrossPnl:           grossPnl,
		NetPnl:             netPnl,
		NetPnlPct:          netPnlPct,
		BreakevenSpreadPct: breakevenSpreadPct,
	}
}
