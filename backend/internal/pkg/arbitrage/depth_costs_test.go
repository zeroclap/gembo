package arbitrage

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// bookFigures is one way of one leg: the impact from the middle, and what of it
// lies beyond the best price. "" is a figure the books do not have.
func bookFigures(impact, beyond string) domain.DepthFill {
	opt := func(s string) decimal.NullDecimal {
		if s == "" {
			return decimal.NullDecimal{}
		}
		return decimal.NewNullDecimal(d(s))
	}
	return domain.DepthFill{ImpactPct: opt(impact), BeyondBestPct: opt(beyond), Exhausted: impact == ""}
}

// unevenBooks differ on every leg and way, so that a figure charged in the
// wrong place shows.
func unevenBooks() *domain.PairDepth {
	return &domain.PairDepth{
		Long:  domain.LegDepth{In: bookFigures("0.2", "0.1"), Out: bookFigures("0.3", "0.2")},
		Short: domain.LegDepth{In: bookFigures("0.15", "0.05"), Out: bookFigures("0.25", "0.2")},
	}
}

// fundingTrade is bought at 100 on one venue and sold at 99.9 on the other, so
// the spread is 0.1 % against the trade, with taker fees of 0.055 % a leg.
func fundingTrade() (domain.FundingArbitrage, domain.SimulationRequest) {
	arb := domain.FundingArbitrage{
		Long:       mergeLeg(testLegDefaults(), domain.ArbitrageLeg{ExchangeID: "bybit", Price: d("100"), TakerFeePct: d("0.055")}),
		Short:      mergeLeg(testLegDefaults(), domain.ArbitrageLeg{ExchangeID: "okx", Price: d("100"), TakerFeePct: d("0.055")}),
		NetRate8h:  d("0.0001"),
		OpenSpread: d("-0.1"),
		Fees:       domain.ArbitrageFees{OpenFeesPct: d("0.11"), CloseFeesPct: d("0.11")},
	}
	return arb, domain.SimulationRequest{SizeType: domain.SizeTypeQuantity, Quantity: d("10"), SlippagePct: d("0.05")}
}

// Going in, the open spread is already at the best prices, so only what lies
// beyond them is added; coming out, the whole impact is. The allowance is added
// each way.
func TestSimulateChargesWhatTheBooksSay(t *testing.T) {
	arb, req := fundingTrade()
	r := Simulate(arb, req, unevenBooks(), time.Now())

	// 1000 a leg: (0.1 + 0.05) % in, and (0.3 + 0.25) % out.
	assertDecimalEqual(t, "EntryDepthCost", d("1.5"), r.EntryDepthCost)
	assertDecimalEqual(t, "ExitDepthCost", d("5.5"), r.ExitDepthCost)
	assertDecimalEqual(t, "AllowanceCost", d("0.5"), r.AllowanceCost)
	// Spread 1, fees 1.1, allowance 0.5, books 1.5.
	assertDecimalEqual(t, "EntryCost", d("4.1"), r.EntryCost)
	// Fees 1.1, allowance 0.5, books 5.5.
	assertDecimalEqual(t, "ExitCost", d("7.1"), r.ExitCost)
	assertDecimalEqual(t, "TotalCost", d("11.2"), r.TotalCost)
	// 0.1 per 8h.
	assertDecimalEqual(t, "BreakevenHours", d("896"), r.BreakevenHours)

	for _, loop := range []domain.LoopSimulation{r.CleanLoop, r.HoldSimulation} {
		open, close := loop.Rows[0], loop.Rows[len(loop.Rows)-1]
		assertDecimalEqual(t, "open row", d("-4.1"), open.PnlUsd)
		assertDecimalEqual(t, "close row", d("-7.1"), close.PnlUsd)
		// The legs of a fee row add up to it.
		for _, row := range []domain.SimulationRow{open, close} {
			sum := decimal.Zero
			for _, e := range row.Events {
				sum = sum.Add(e.PnlUsd)
			}
			assertDecimalEqual(t, "events of "+row.Label, row.PnlUsd, sum)
		}
	}
}

// A figure the books do not have leaves every cost that needs it unknown, with
// no total and no running P&L; what the funding pays needs no book.
func TestSimulateWithoutAFillIsIncomplete(t *testing.T) {
	arb, req := fundingTrade()
	exhaustedOut := unevenBooks()
	exhaustedOut.Short.Out = bookFigures("", "")

	for name, tc := range map[string]struct {
		depth      *domain.PairDepth
		entryKnown bool
	}{
		"no books":                       {nil, false},
		"a leg exhausted on the way out": {exhaustedOut, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := Simulate(arb, req, tc.depth, time.Now())
			if r.EntryCost.Valid != tc.entryKnown || r.EntryDepthCost.Valid != tc.entryKnown {
				t.Errorf("entry cost %v and of the books %v, want known: %v", r.EntryCost, r.EntryDepthCost, tc.entryKnown)
			}
			if r.ExitCost.Valid || r.ExitDepthCost.Valid || r.TotalCost.Valid || r.BreakevenHours.Valid {
				t.Errorf("exit %v, total %v, break-even %v, want unknown", r.ExitCost, r.TotalCost, r.BreakevenHours)
			}
			for _, loop := range []domain.LoopSimulation{r.CleanLoop, r.HoldSimulation} {
				if loop.Rows == nil || len(loop.Rows) != 0 || loop.NetPnlUsd.Valid || loop.NetPnlPct.Valid {
					t.Errorf("loop = %+v, want no rows and no net", loop)
				}
			}
			assertDecimalEqual(t, "Funding8h", d("0.1"), r.Funding8h)
			assertDecimalEqual(t, "AllowanceCost", d("0.5"), r.AllowanceCost)
		})
	}
}

// A size that buys no contract fills nothing, so it needs no book.
func TestSimulateOfNoContractNeedsNoBook(t *testing.T) {
	arb, req := fundingTrade()
	req.SizeType, req.PositionSize = domain.SizeTypePrice, d("0.5")
	if qty := SimulatedQuantity(arb, req); !qty.IsZero() {
		t.Fatalf("quantity = %s, want 0", qty)
	}
	r := Simulate(arb, req, nil, time.Now())
	assertDecimalEqual(t, "TotalCost", decimal.Zero, r.TotalCost)
}

// Both spreads are at the prices they are filled at, so the books add only what
// lies beyond them, on both ways.
func TestSimulateSpreadChargesWhatLiesBeyondTheBestPrices(t *testing.T) {
	arb := domain.SpreadArbitrage{
		BuyAsk: d("99"), SellBid: d("101"), SpreadPct: d("2"),
		Fees: domain.SpreadArbitrageFees{OpenFeesPct: d("0.11"), CloseFeesPct: d("0.11")},
	}
	req := domain.SpreadSimulationRequest{PositionSize: d("1000"), TargetSpreadPct: d("0.5"), SlippagePct: d("0.05")}
	if qty := SpreadQuantity(arb, req); !qty.Equal(d("10")) {
		t.Errorf("quantity = %s, want 10 at the middle of 100", qty)
	}

	r := SimulateSpread(arb, req, unevenBooks())
	assertDecimalEqual(t, "EntryDepthCost", d("1.5"), r.EntryDepthCost)
	assertDecimalEqual(t, "ExitDepthCost", d("4"), r.ExitDepthCost) // (0.2 + 0.2) %
	assertDecimalEqual(t, "TotalCost", d("8.7"), r.TotalCost)       // fees 2.2, allowance 1, books 5.5
	assertDecimalEqual(t, "NetPnl", d("6.3"), r.NetPnl)             // 1.5 % of 1000 less the costs
	assertDecimalEqual(t, "BreakevenSpreadPct", d("1.13"), r.BreakevenSpreadPct)

	r = SimulateSpread(arb, req, nil)
	if r.EntryCost.Valid || r.ExitCost.Valid || r.TotalCost.Valid || r.NetPnl.Valid || r.NetPnlPct.Valid || r.BreakevenSpreadPct.Valid {
		t.Errorf("result = %+v, want the costs unknown", r)
	}
	assertDecimalEqual(t, "GrossPnl", d("15"), r.GrossPnl)
}
