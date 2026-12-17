package arbitrage

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/depth"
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
// wrong place shows. The long book's middle is 0.1 above the short's, 0.1 % of
// the 100 they are around.
func unevenBooks() *domain.PairDepth {
	return &domain.PairDepth{
		Long:  domain.LegDepth{Mid: d("100.05"), In: bookFigures("0.2", "0.1"), Out: bookFigures("0.3", "0.2")},
		Short: domain.LegDepth{Mid: d("99.95"), In: bookFigures("0.15", "0.05"), Out: bookFigures("0.25", "0.2")},
	}
}

// fundingTrade is a quantity of 10 at 100, with taker fees of 0.055 % a leg. The
// books say what it costs to get in and out of it; its OpenSpread is what the
// quotes said, and is not a cost.
func fundingTrade() (domain.FundingArbitrage, domain.SimulationRequest) {
	arb := domain.FundingArbitrage{
		Long:       mergeLeg(testLegDefaults(), domain.ArbitrageLeg{ExchangeID: "bybit", Price: d("100"), TakerFeePct: d("0.055")}),
		Short:      mergeLeg(testLegDefaults(), domain.ArbitrageLeg{ExchangeID: "okx", Price: d("100"), TakerFeePct: d("0.055")}),
		NetRate8h:  d("0.0001"),
		OpenSpread: d("-0.5"),
		Fees:       domain.ArbitrageFees{OpenFeesPct: d("0.11"), CloseFeesPct: d("0.11")},
	}
	return arb, domain.SimulationRequest{SizeType: domain.SizeTypeQuantity, Quantity: d("10"), SlippagePct: d("0.05")}
}

// The whole impact of each leg is charged both ways. Going in so is the gap
// between the books' middles, which is against the trade here, and no spread
// from the opportunity's quotes. The allowance is added each way.
func TestSimulateChargesWhatTheBooksSay(t *testing.T) {
	arb, req := fundingTrade()
	r := Simulate(arb, req, unevenBooks(), time.Now())

	// 1000 a leg: (0.2 + 0.15) % in, and (0.3 + 0.25) % out.
	assertDecimalEqual(t, "EntryDepthCost", d("3.5"), r.EntryDepthCost)
	assertDecimalEqual(t, "ExitDepthCost", d("5.5"), r.ExitDepthCost)
	assertDecimalEqual(t, "AllowanceCost", d("0.5"), r.AllowanceCost)
	// The gap 1 (0.1 % of 1000), fees 1.1, allowance 0.5, books 3.5.
	assertDecimalEqual(t, "EntryCost", d("6.1"), r.EntryCost)
	// Fees 1.1, allowance 0.5, books 5.5.
	assertDecimalEqual(t, "ExitCost", d("7.1"), r.ExitCost)
	assertDecimalEqual(t, "TotalCost", d("13.2"), r.TotalCost)
	// 0.1 per 8h.
	assertDecimalEqual(t, "BreakevenHours", d("1056"), r.BreakevenHours)

	for _, loop := range []domain.LoopSimulation{r.CleanLoop, r.HoldSimulation} {
		open, close := loop.Rows[0], loop.Rows[len(loop.Rows)-1]
		assertDecimalEqual(t, "open row", d("-6.1"), open.PnlUsd)
		assertDecimalEqual(t, "close row", d("-7.1"), close.PnlUsd)
		// The legs of a fee row add up to it.
		for _, row := range []domain.SimulationRow{open, close} {
			sum := decimal.Zero
			for _, e := range row.Events {
				sum = sum.Add(e.PnlUsd)
			}
			assertDecimalEqual(t, "events of "+row.Label, row.PnlUsd, sum)
		}
		// The gap is on the long leg: its fee 0.055, half the allowance 0.025, its
		// impact 0.2 and the gap 0.1, in percent of 1000. The short leg has none.
		assertDecimalEqual(t, "long leg of the open row", d("-3.8"), open.Events[0].PnlUsd)
		assertDecimalEqual(t, "short leg of the open row", d("-2.3"), open.Events[1].PnlUsd)
	}
}

// A gap between the books' middles in the trade's favour, the long venue being
// the cheaper, is never counted (issue #202). It would pay for the half widths
// of the entry, and nothing says it is still there when the position closes.
func TestSimulateDoesNotCountAGapInTheTradesFavour(t *testing.T) {
	arb, req := fundingTrade()
	against, level, favour := unevenBooks(), unevenBooks(), unevenBooks()
	level.Long.Mid, level.Short.Mid = d("100"), d("100")
	favour.Long.Mid, favour.Short.Mid = d("99.95"), d("100.05")

	for name, tc := range map[string]struct {
		books *domain.PairDepth
		entry string
	}{
		"against the trade":     {against, "6.1"}, // 1 for the gap
		"none":                  {level, "5.1"},
		"in the trade's favour": {favour, "5.1"}, // the same: no gain is taken
	} {
		t.Run(name, func(t *testing.T) {
			r := Simulate(arb, req, tc.books, time.Now())
			assertDecimalEqual(t, "EntryCost", d(tc.entry), r.EntryCost)
			assertDecimalEqual(t, "EntryDepthCost", d("3.5"), r.EntryDepthCost) // the books alone
			assertDecimalEqual(t, "ExitCost", d("7.1"), r.ExitCost)
		})
	}
}

// The gap is in percent of the middle of the two middles, as the opportunities
// state a spread, and is whatever the books say, not what the quotes said.
func TestAdverseGapPct(t *testing.T) {
	for name, tc := range map[string]struct {
		long, short string
		want        string // "" is unknown
	}{
		"the long venue the dearer":   {"100.5", "99.5", "1"},
		"half over a mean of 100.25":  {"100.5", "100", "0.4987531172"},
		"equal":                       {"100", "100", "0"},
		"the long venue the cheaper":  {"99.5", "100.5", "0"},
		"no middle on the long venue": {"0", "100", ""},
		"no middle on the short":      {"100", "0", ""},
		"a negative middle":           {"-100", "100", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := adverseGapPct(d(tc.long), d(tc.short))
			switch {
			case tc.want == "" && got.Valid:
				t.Errorf("gap = %s, want unknown", got.Decimal)
			case tc.want != "" && (!got.Valid || !got.Decimal.Round(10).Equal(d(tc.want))):
				t.Errorf("gap = %v, want %s", got, tc.want)
			}
		})
	}
}

// Books with no middle say nothing of the gap, so what it costs going in is
// unknown, not zero. Coming out needs no middle.
func TestSimulateWithoutAMiddleDoesNotGuessTheGap(t *testing.T) {
	arb, req := fundingTrade()
	books := unevenBooks()
	books.Long.Mid = decimal.Zero

	r := Simulate(arb, req, books, time.Now())
	if r.EntryCost.Valid || r.EntryDepthCost.Valid || r.TotalCost.Valid || r.BreakevenHours.Valid {
		t.Errorf("entry %v, books %v, total %v, break-even %v, want unknown", r.EntryCost, r.EntryDepthCost, r.TotalCost, r.BreakevenHours)
	}
	assertDecimalEqual(t, "ExitCost", d("7.1"), r.ExitCost)
}

// A book around mid whose best prices are 0.1 away and whose second level, which
// holds the rest, is 0.2 away, so that 2 base units fill 0.15 from the middle on
// every side.
func ladder(mid string) depth.Book {
	m := d(mid)
	return depth.Book{
		Bids:         []depth.Level{{Price: m.Sub(d("0.1")), Amount: d("1")}, {Price: m.Sub(d("0.2")), Amount: d("1000")}},
		Asks:         []depth.Level{{Price: m.Add(d("0.1")), Amount: d("1")}, {Price: m.Add(d("0.2")), Amount: d("1000")}},
		ContractSize: d("1"),
	}
}

// pairDepth is what the API gives of a walk of two books.
func pairDepth(w depth.PairWalk) *domain.PairDepth {
	fill := func(r depth.Result) domain.DepthFill {
		return domain.DepthFill{AvgPrice: r.AvgPrice, ImpactPct: r.ImpactPct, BeyondBestPct: r.BeyondBestPct, Exhausted: r.Exhausted}
	}
	return &domain.PairDepth{
		Long:  domain.LegDepth{Mid: w.LongMid, In: fill(w.LongIn), Out: fill(w.LongOut)},
		Short: domain.LegDepth{Mid: w.ShortMid, In: fill(w.ShortIn), Out: fill(w.ShortOut)},
	}
}

// roundTripCost is what going in and out of the books costs in the quote
// currency, with no fees and no funding: the long leg buys the asks and sells the
// bids, the short leg the other way round.
func roundTripCost(t *testing.T, qty decimal.Decimal, entryLong, entryShort, exitLong, exitShort depth.Book) decimal.Decimal {
	t.Helper()
	in, err := depth.WalkPair(entryLong, entryShort, qty)
	if err != nil {
		t.Fatal(err)
	}
	out, err := depth.WalkPair(exitLong, exitShort, qty)
	if err != nil {
		t.Fatal(err)
	}
	pnl := in.ShortIn.AvgPrice.Decimal.Sub(in.LongIn.AvgPrice.Decimal).
		Add(out.LongOut.AvgPrice.Decimal.Sub(out.ShortOut.AvgPrice.Decimal)).Mul(qty)
	return pnl.Neg()
}

// The simulation costs a round trip as the worse of what it really costs through
// the same levels, whether the gap between the venues is still there when the
// position closes or has closed (issue #202). Before, a long venue that was the
// cheaper let its gap pay for the entry's half widths, and the simulation fell
// below the cost of the gap staying. Size 2 at 100, the short venue's middle
// being 100; the figures are the issue's table, to a cent.
func TestSimulateIsTheWorseOfTheTwoRoundTrips(t *testing.T) {
	arb, _ := fundingTrade()
	arb.Long.Price, arb.Short.Price = d("100"), d("100")
	arb.Fees = domain.ArbitrageFees{} // what the books cost, as the table has it
	req := domain.SimulationRequest{SizeType: domain.SizeTypeQuantity, Quantity: d("2")}
	qty := d("2")
	shortMid := "100"
	tolerance := d("0.01") // the simulation costs in percent of a size at 100, not at each middle

	for _, tc := range []struct {
		longMid      string
		stays, close string
	}{
		{"100.5", "1.2", "2.2"},
		{"100.2", "1.2", "1.6"},
		{"100", "1.2", "1.2"},
		{"99.9", "1.2", "1"},
		{"99.8", "1.2", "0.8"},
		{"99.5", "1.2", "0.2"},
	} {
		t.Run("the long middle at "+tc.longMid, func(t *testing.T) {
			long, short := ladder(tc.longMid), ladder(shortMid)
			// The gap stays: the books are as they were. It closes: the long venue's
			// book comes to the short venue's.
			stays := roundTripCost(t, qty, long, short, long, short)
			closes := roundTripCost(t, qty, long, short, ladder(shortMid), short)
			assertDecimalClose(t, "round trip, the gap stays", d(tc.stays), stays, tolerance)
			assertDecimalClose(t, "round trip, the gap closes", d(tc.close), closes, tolerance)

			w, err := depth.WalkPair(long, short, qty)
			if err != nil {
				t.Fatal(err)
			}
			r := Simulate(arb, req, pairDepth(w), time.Now())
			assertDecimalClose(t, "TotalCost", decimal.Max(stays, closes), r.TotalCost, tolerance)
		})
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
