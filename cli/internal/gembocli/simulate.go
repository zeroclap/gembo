package gembocli

// What a trade would make, before it is entered (issue #135). The API computes
// it; this asks and prints. It sends no order and creates nothing.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const simulateUsage = `Usage:
  gembo opportunities simulate funding [flags]   expected P&L of a funding position held for a time
  gembo opportunities simulate spread [flags]    expected P&L of a spread trade that closes at a target
`

func (a *app) simulate(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("opportunities simulate needs funding or spread\n\n%s", simulateUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case kindFunding:
		return a.simulateFunding(ctx, rest)
	case kindSpread:
		return a.simulateSpread(ctx, rest)
	}
	return usagef("unknown opportunities simulate subcommand %q\n\n%s", sub, simulateUsage)
}

// pairOf checks the flags that name a trade.
func pairOf(kind, symbol, long, short, longFlag, shortFlag string) (pairRef, error) {
	p := pairRef{
		kind: kind, symbol: strings.TrimSpace(symbol),
		long: strings.ToLower(strings.TrimSpace(long)), short: strings.ToLower(strings.TrimSpace(short)),
	}
	switch {
	case p.symbol == "":
		return p, usagef("-symbol is required")
	case p.long == "" || p.short == "":
		return p, usagef("-%s and -%s are required", longFlag, shortFlag)
	case p.long == p.short:
		return p, usagef("-%s and -%s must be different exchanges", longFlag, shortFlag)
	}
	return p, nil
}

// numberFlag reads a flag that must be a number.
func numberFlag(name, value string) (decimal.Decimal, error) {
	if strings.TrimSpace(value) == "" {
		return decimal.Zero, usagef("-%s is required", name)
	}
	d, err := decimal.NewFromString(strings.TrimSpace(value))
	if err != nil {
		return decimal.Zero, usagef("-%s %q is not a number", name, value)
	}
	return d, nil
}

func sizeAndSlippage(size, slippage string) (decimal.Decimal, decimal.Decimal, error) {
	s, err := numberFlag("size", size)
	if err != nil {
		return s, s, err
	}
	if !s.IsPositive() {
		return s, s, usagef("-size must be more than 0")
	}
	slip, err := numberFlag("slippage", slippage)
	if err != nil {
		return s, slip, err
	}
	if slip.IsNegative() {
		return s, slip, usagef("-slippage must not be negative")
	}
	return s, slip, nil
}

// runSimulation asks the API what a trade on the pair would make. The
// opportunities are read first, so that a pair with none is told what there is,
// the opposite trade included; the pair's opportunity is returned with the
// result.
func (a *app) runSimulation(ctx context.Context, pair pairRef, request any) (*opportunityRow, json.RawMessage, error) {
	opp, err := a.readPairOpportunity(ctx, pair)
	if err != nil {
		return nil, nil, err
	}
	gone := func() error {
		return fmt.Errorf("%s: nothing to simulate. See what there is with %q",
			opp.missing(), a.command("opportunities "+pair.kind+" -symbol "+shellWord(pair.symbol)))
	}
	if opp.row == nil {
		return nil, nil, gone()
	}
	raw, err := a.call(ctx, http.MethodPost, "/v1/arbitrage/"+pair.kind+"/simulate", nil, request)
	// It can go between the two requests.
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		return nil, nil, fmt.Errorf("%w\n%w", gone(), err)
	}
	return opp.row, raw, err
}

const simulateFundingDescription = `Work out what a funding position of a size would make if it were held for a
time, as the API computes it from the opportunity it has now. It sends no order
and creates nothing, so it asks nothing first.

  -size, -size-type  as in positions preflight: base units, or money, which is
                     floored to whole contracts here
  -slippage          an allowance for the book moving between reading it and
                     filling, in percent, on the way in and again on the way
                     out; it is on top of what the books say
  -hold              how long it is held, like 30h; without it the API takes 24h
  -enter-at          enter at this time instead of now, like
                     2026-12-31T08:01:00Z, and close when an entry now would be
                     closed: -hold is counted from now for both. The result is
                     set beside entering now. The books and rates are today's
                     for both, and the opportunity may be gone by then

What filling the size costs comes from both venues' order books, 50 levels read
when you ask. Going in and coming out, the whole distance from the middle of each
book to the average fill is charged. Going in, the gap between the two books'
middles is charged as well when the long venue is the dearer; a gap the other
way is never counted. It is today's book: the one you close into is not known.
When a book cannot be used, or its levels do not hold the size, no cost is made
up: the costs, break-even and net are unknown, the reason is printed, and the
command exits 1.

The net over the hold counts the funding times that fall within it, at today's
rates, less the fees, the costs of filling and a price gap between the venues
that is against you. Rates change from one funding to the next, and the prices
you close at are not known.

A charge marked "avoidable" is one that no later payment of the hold makes up
for: closing before the first of them would have paid more. "enter" is when the
funding alone says to enter, and "paid lately" what the pair really paid at its
latest payments.

Beside it is what the pair actually paid: over 24 hours and 7 days as a year's
rate, and per 8 hours over the last day. A warning is printed when the current
APR is more than 3 times what was paid over 7 days, or when the pair paid
nothing or the wrong way over them: the projection then assumes a rate the pair
has not paid recently. Paid is not earned: price moves and fees are not in it.
`

// fundingSimulateRequest is the body of POST /v1/arbitrage/funding/simulate.
type fundingSimulateRequest struct {
	Symbol          string `json:"symbol"`
	LongExchangeID  string `json:"long_exchange_id"`
	ShortExchangeID string `json:"short_exchange_id"`
	SizeType        string `json:"size_type"`
	PositionSize    string `json:"position_size,omitempty"` // size_type price
	Quantity        string `json:"quantity,omitempty"`      // size_type quantity
	SlippagePct     string `json:"slippage_pct"`
	HoldHours       string `json:"hold_hours,omitempty"`
	EnterAt         string `json:"enter_at,omitempty"` // RFC 3339
}

func (a *app) simulateFunding(ctx context.Context, args []string) error {
	var symbol, long, short, size, sizeType, slippage, enterAt string
	var hold time.Duration
	fs := a.flags("opportunities simulate funding",
		"gembo opportunities simulate funding -symbol S -long A -short B -size N [-size-type quantity|price] [-slippage PCT] [-hold 30h] [-enter-at TIME]",
		simulateFundingDescription)
	fs.StringVar(&symbol, "symbol", "", "the perpetual, like BTC/USDT:USDT (required)")
	fs.StringVar(&long, "long", "", "the exchange to go long on (required)")
	fs.StringVar(&short, "short", "", "the exchange to go short on (required)")
	fs.StringVar(&size, "size", "", "the size (required)")
	fs.StringVar(&sizeType, "size-type", string(SizeTypeQuantity), "what -size is: quantity (base units) or price (money, floored to whole contracts)")
	fs.StringVar(&slippage, "slippage", "0", slippageFlag)
	fs.DurationVar(&hold, "hold", 0, "how long the position is held, like 30h (without it: the API's 24h)")
	fs.StringVar(&enterAt, "enter-at", "", "enter at this time instead of now, like 2026-12-31T08:01:00Z")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("opportunities simulate funding takes flags only, not %q", rest[0])
	}
	pair, err := pairOf(kindFunding, symbol, long, short, "long", "short")
	if err != nil {
		return err
	}
	sizeValue, slippageValue, err := sizeAndSlippage(size, slippage)
	if err != nil {
		return err
	}
	req := fundingSimulateRequest{
		Symbol: pair.symbol, LongExchangeID: pair.long, ShortExchangeID: pair.short,
		SizeType: sizeType, SlippagePct: slippageValue.String(),
	}
	switch SizeType(sizeType) {
	case SizeTypeQuantity:
		req.Quantity = sizeValue.String()
	case SizeTypePrice:
		req.PositionSize = sizeValue.String()
	default:
		return usagef("-size-type must be %s or %s", SizeTypeQuantity, SizeTypePrice)
	}
	if flagSet(fs, "hold") {
		// The API reads 0 hours as its default, so it is not sent as one.
		if hold <= 0 {
			return usagef("-hold must be more than 0")
		}
		req.HoldHours = decimal.NewFromInt(int64(hold)).Div(decimal.NewFromInt(int64(time.Hour))).String()
	}
	if flagSet(fs, "enter-at") {
		at, err := time.Parse(time.RFC3339, enterAt)
		if err != nil {
			return usagef("-enter-at %q is not a time like 2026-12-31T08:01:00Z", enterAt)
		}
		req.EnterAt = at.UTC().Format(time.RFC3339)
	}

	row, raw, err := a.runSimulation(ctx, pair, req)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emitSimulation(raw)
	}
	var res SimulationResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("read simulation: %w", err)
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Funding simulation on %s: %s\n", a.target, pair)
	fmt.Fprintln(&out, "A what-if: nothing was sent or created.")
	renderSimulation(&out, res, row.arb.Funding, slippageValue)
	a.write(out.Bytes())
	return a.incomplete(res.DepthIssues)
}

const slippageFlag = "an allowance on top of the books, on the way in and again on the way out, in percent"

// emitSimulation prints a simulation as the API sent it, and fails like the
// printed form does when it is incomplete.
func (a *app) emitSimulation(raw json.RawMessage) error {
	if err := a.emit(raw); err != nil {
		return err
	}
	var res struct {
		DepthIssues []DepthIssue `json:"depth_issues"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("read simulation: %w", err)
	}
	return a.incomplete(res.DepthIssues)
}

// incomplete says that a simulation gives no cost, and makes the run fail, as an
// incomplete P&L does: a script must not take it for a result.
func (a *app) incomplete(issues []DepthIssue) error {
	if len(issues) == 0 {
		return nil
	}
	a.eprintf("gembo: the simulation is incomplete (%d issue(s)): the books could not say what the size fills at\n", len(issues))
	return errReported
}

// unknown is what a figure the API could not work out prints as.
const unknown = "unknown"

func amountOr(d decimal.NullDecimal) string {
	if !d.Valid {
		return unknown
	}
	return amount(d.Decimal)
}

// fillText is what one way of one leg costs, from the middle of its book.
func fillText(f DepthFill) string {
	switch {
	case !f.Exhausted && f.ImpactPct.Valid:
		return fmt.Sprintf("%s at %s", pct(f.ImpactPct.Decimal), amountOr(f.AvgPrice))
	case f.ImpactOverPct.Valid:
		return "over " + pct(f.ImpactOverPct.Decimal) + " (the levels run out)"
	}
	return unknown
}

// bookAge is how old a book was when it was read.
func bookAge(l LegDepth) string { return fmt.Sprintf("%.1fs old", float64(l.AgeMs)/1000) }

func spreadAtSize(d decimal.NullDecimal) string {
	if !d.Valid {
		return unknown
	}
	return signed(d.Decimal.Round(4)) + "%"
}

// renderBooks says what both books say of the size, and why when they cannot.
// There are none and no reason when there was nothing to fill.
func renderBooks(out *bytes.Buffer, d *PairDepth, issues []DepthIssue) {
	switch {
	case d != nil:
		fmt.Fprintf(out, "  books        %s base walked in each leg's book; impact from its middle, and the average fill\n", d.Quantity.Round(8))
		for _, leg := range []struct {
			side string
			leg  LegDepth
		}{{"long", d.Long}, {"short", d.Short}} {
			fmt.Fprintf(out, "    %s %-6s in %s, out %s; book %s\n",
				clean(leg.leg.ExchangeID), leg.side, fillText(leg.leg.In), fillText(leg.leg.Out), bookAge(leg.leg))
		}
		fmt.Fprintf(out, "    spread       at this size in %s, out %s (a gain is positive)\n",
			spreadAtSize(d.EntrySpreadPct), spreadAtSize(d.ExitSpreadPct))
	case len(issues) > 0:
		fmt.Fprintln(out, "  books        cannot say what the size fills at")
	default:
		fmt.Fprintln(out, "  books        not read: there is nothing to fill")
	}
	for _, i := range issues {
		fmt.Fprintf(out, "    %s %s: %s\n", clean(i.ExchangeID), clean(i.Side), clean(i.Message))
	}
}

// bookCosts is the line of the costs that the books add.
func bookCosts(entry, exit decimal.NullDecimal) string {
	return fmt.Sprintf("    of it      the books add %s to go in and %s to come out\n", amountOr(entry), amountOr(exit))
}

// amount prints money the API computed, without the digits a division leaves.
func amount(d decimal.Decimal) string { return d.Round(6).String() }

func signedAmount(d decimal.Decimal) string { return signed(d.Round(6)) }

const unknownNet = unknown + ": the costs are not complete"

// netText is a net result with its share of the size, which the API gives as a
// fraction.
func netText(l LoopSimulation) string {
	if !l.NetPnlUsd.Valid || !l.NetPnlPct.Valid {
		return unknownNet
	}
	return fmt.Sprintf("%s (%s of the size)", signedAmount(l.NetPnlUsd.Decimal), pct(l.NetPnlPct.Decimal.Mul(decimal.NewFromInt(100))))
}

func renderSimulation(out *bytes.Buffer, r SimulationResult, opp *FundingArbitrage, slippage decimal.Decimal) {
	fmt.Fprintf(out, "  size         %s: %s base, %s contracts\n", amount(r.ActualPositionSize), amount(r.Quantity), amount(r.Contracts))
	if r.ActualPositionSize.IsZero() {
		fmt.Fprintln(out, "  The size buys no whole contract, so every amount below is 0.")
	}
	fmt.Fprintf(out, "  open spread  %s\n", pct(r.OpenSpreadPct))
	renderBooks(out, r.Depth, r.DepthIssues)
	fmt.Fprintf(out, "  costs        entry %s, exit %s, total %s (fees, a price gap against you, the books, %s%% slippage each way)\n",
		amountOr(r.EntryCost), amountOr(r.ExitCost), amountOr(r.TotalCost), slippage)
	out.WriteString(bookCosts(r.EntryDepthCost, r.ExitDepthCost))
	fmt.Fprintf(out, "  funding      %s per 8h at today's net rate, %s over %sh at that rate; next payment %s\n",
		signedAmount(r.Funding8h), signedAmount(r.FundingHold), amount(r.HoldHours), signedAmount(r.NextPnL))
	fmt.Fprintf(out, "  enter        %s\n", entryText(opp.Timing, time.Time{}))
	renderPaid(out, opp, r.FundingRange24h)
	renderRecent(out, &r.RecentPayments)
	breakEven := "never: the funding does not earn"
	switch {
	case !r.BreakevenHours.Valid:
		breakEven = unknownNet
	case !r.BreakevenHours.Decimal.IsNegative():
		breakEven = fmt.Sprintf("after %sh of funding", r.BreakevenHours.Decimal.Round(1))
	}
	fmt.Fprintf(out, "  break even   %s\n", breakEven)

	// Without the costs there is no running P&L to show.
	if !r.TotalCost.Valid {
		fmt.Fprintf(out, "\nExpected net over the hold: %s\n", unknownNet)
		if warning := paidWarning(opp); warning != "" {
			fmt.Fprintf(out, "\n%s\n", warning)
		}
		return
	}

	if r.EnterAt != nil {
		fmt.Fprintf(out, "\nEntered at %s.", ts(*r.EnterAt))
	}
	fmt.Fprintf(out, "\nHeld for %sh, with each funding time in it:\n", amount(r.HoldSimulation.DurationHours))
	tw := newTable(out)
	tw.row("  TIME\tWHAT\tP&L\tTOTAL")
	for _, row := range r.HoldSimulation.Rows {
		at := "-"
		if row.At != nil {
			at = ts(*row.At)
		}
		tw.row("  %s\t%s\t%s\t%s", at, simulationRowText(row), signedAmount(row.PnlUsd), signedAmount(row.CumulativeUsd))
	}
	tw.flush()
	fmt.Fprintf(out, "\nExpected net over the hold: %s\n", netText(r.HoldSimulation))
	if r.EnterNow != nil && r.WaitingGainUsd.Valid {
		fmt.Fprintf(out, "Entered now and closed at the same time: %s; waiting makes a difference of %s\n", netText(*r.EnterNow), signedAmount(r.WaitingGainUsd.Decimal))
	}
	if !r.CleanLoop.DurationHours.IsZero() {
		fmt.Fprintf(out, "One whole funding cycle of %sh, opened and closed around it: %s\n", amount(r.CleanLoop.DurationHours), netText(r.CleanLoop))
	}
	if warning := paidWarning(opp); warning != "" {
		fmt.Fprintf(out, "\n%s\n", warning)
	}
}

// simulationRowText says what happens in a row; for a funding time, on which
// legs.
func simulationRowText(r SimulationRow) string {
	if r.Kind != RowKindFunding {
		return clean(r.Label)
	}
	legs := make([]string, len(r.Events))
	for i, e := range r.Events {
		legs[i] = fmt.Sprintf("%s (%s) %s", clean(e.ExchangeID), clean(e.Side), signedAmount(e.PnlUsd))
	}
	text := "funding: " + strings.Join(legs, ", ")
	if r.Avoidable {
		text += " (avoidable: close before it)"
	}
	return text
}

const simulateSpreadDescription = `Work out what a spread trade of a size would make if its spread narrowed to a
target, as the API computes it from the opportunity it has now. It sends no
order and creates nothing, so it asks nothing first.

  -size           the size of each side, in money
  -target-spread  the spread you expect to close at, in percent, as a position's
                  -target-spread measures it: short ask less long bid
  -slippage       an allowance for the book moving between reading it and
                  filling, in percent, on the way in and again on the way out;
                  it is on top of what the books say

What filling the size costs comes from both venues' order books, 50 levels read
when you ask. Both spreads are already at the best prices, so what a fill loses
beyond them is added, on the way in and, from today's book, on the way out. When
a book cannot be used, or its levels do not hold the size, no cost is made up:
the costs, break-even and net are unknown, the reason is printed, and the
command exits 1.
`

// spreadSimulateRequest is the body of POST /v1/arbitrage/spread/simulate.
type spreadSimulateRequest struct {
	Symbol          string `json:"symbol"`
	BuyExchangeID   string `json:"buy_exchange_id"`
	SellExchangeID  string `json:"sell_exchange_id"`
	PositionSize    string `json:"position_size"`
	TargetSpreadPct string `json:"target_spread_pct"`
	SlippagePct     string `json:"slippage_pct"`
}

func (a *app) simulateSpread(ctx context.Context, args []string) error {
	var symbol, buy, sell, size, target, slippage string
	fs := a.flags("opportunities simulate spread",
		"gembo opportunities simulate spread -symbol S -buy A -sell B -size USD -target-spread PCT [-slippage PCT]",
		simulateSpreadDescription)
	fs.StringVar(&symbol, "symbol", "", "the perpetual, like BTC/USDT:USDT (required)")
	fs.StringVar(&buy, "buy", "", "the exchange to buy (go long) on (required)")
	fs.StringVar(&sell, "sell", "", "the exchange to sell (go short) on (required)")
	fs.StringVar(&size, "size", "", "the size of each side, in money (required)")
	fs.StringVar(&target, "target-spread", "", "the spread you expect to close at, in percent (required)")
	fs.StringVar(&slippage, "slippage", "0", slippageFlag)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("opportunities simulate spread takes flags only, not %q", rest[0])
	}
	pair, err := pairOf(kindSpread, symbol, buy, sell, "buy", "sell")
	if err != nil {
		return err
	}
	sizeValue, slippageValue, err := sizeAndSlippage(size, slippage)
	if err != nil {
		return err
	}
	targetValue, err := numberFlag("target-spread", target)
	if err != nil {
		return err
	}

	_, raw, err := a.runSimulation(ctx, pair, spreadSimulateRequest{
		Symbol: pair.symbol, BuyExchangeID: pair.long, SellExchangeID: pair.short,
		PositionSize: sizeValue.String(), TargetSpreadPct: targetValue.String(), SlippagePct: slippageValue.String(),
	})
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emitSimulation(raw)
	}
	var r SpreadSimulationResult
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("read simulation: %w", err)
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Spread simulation on %s: %s\n", a.target, pair)
	fmt.Fprintln(&out, "A what-if: nothing was sent or created.")
	fmt.Fprintf(&out, "  size         %s on each side\n", amount(r.PositionSize))
	fmt.Fprintf(&out, "  spread       entry %s, target %s, captured %s\n", pct(r.EntrySpreadPct), pct(r.TargetSpreadPct), pct(r.SpreadCapturePct))
	renderBooks(&out, r.Depth, r.DepthIssues)
	fmt.Fprintf(&out, "  costs        entry %s, exit %s, total %s (fees, the books, %s%% slippage each way)\n",
		amountOr(r.EntryCost), amountOr(r.ExitCost), amountOr(r.TotalCost), slippageValue)
	out.WriteString(bookCosts(r.EntryDepthCost, r.ExitDepthCost))
	fmt.Fprintf(&out, "  gross P&L    %s\n", signedAmount(r.GrossPnl))
	breakEven, net := unknownNet, unknownNet
	if r.BreakevenSpreadPct.Valid {
		breakEven = fmt.Sprintf("closing at a spread of %s; a gain needs it to be narrower", pct(r.BreakevenSpreadPct.Decimal))
	}
	if r.NetPnl.Valid && r.NetPnlPct.Valid {
		net = fmt.Sprintf("%s (%s of the size)", signedAmount(r.NetPnl.Decimal), pct(r.NetPnlPct.Decimal))
	}
	fmt.Fprintf(&out, "  break even   %s\n", breakEven)
	fmt.Fprintf(&out, "\nExpected net at the target: %s\n", net)
	a.write(out.Bytes())
	return a.incomplete(r.DepthIssues)
}
