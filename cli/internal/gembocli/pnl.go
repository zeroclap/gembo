package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const pnlUsage = `Usage:
  gembo pnl show ID [-fills]           one position's net P&L: price, funding and fees, per leg, beside what was expected
  gembo pnl summary [-from D] [-to D] [-by close-reason|venue]  net P&L by UTC day, venue and strategy; -by adds hold time or entry slippage
  gembo pnl recompute                  compute the stored P&L again from the stored fills; asks no venue
  gembo pnl reconcile ID [-entries]    one position's P&L against what each venue's own ledger says
  gembo pnl equity [-from D] [-to D]   each account's equity change against the P&L of its positions
`

func (a *app) pnl(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("pnl needs a subcommand\n\n%s", pnlUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "show":
		return a.pnlShow(ctx, rest)
	case "summary":
		return a.pnlSummary(ctx, rest)
	case "recompute":
		return a.pnlRecompute(ctx, rest)
	case "reconcile":
		return a.pnlReconcile(ctx, rest)
	case "equity":
		return a.pnlEquity(ctx, rest)
	}
	return usagef("unknown pnl subcommand %q\n\n%s", sub, pnlUsage)
}

// positionPnL is what GET /v1/positions/{id}/pnl serves: the report and the
// fills it was computed from. Realized P&L only; unrealized is not part of it.
type positionPnL struct {
	PositionPnL
	Fills []Fill `json:"fills"`
}

func (a *app) pnlShow(ctx context.Context, args []string) error {
	var fills bool
	fs := a.flags("pnl show", "gembo pnl show ID [-fills]", "Show one position's realized net P&L, as Gembo computed it from the venues' trades\nand funding payments: price P&L + funding - fees, per leg, in the settle currency.\nNothing is estimated: a report that misses something says so, and the command\nexits 1. It reads what is stored and asks no venue.\n")
	fs.BoolVar(&fills, "fills", false, "also list the venue fills the P&L was computed from")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID("pnl show", rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, positionPath(id, "/pnl"), nil, nil)
	if err != nil {
		return err
	}
	var r positionPnL
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("read P&L: %w", err)
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else {
		var out bytes.Buffer
		r.render(&out, fills)
		a.write(out.Bytes())
	}
	if !r.Complete {
		a.eprintf("gembo: the P&L of position %s is incomplete (%d issue(s)): its net leaves out what the issues name\n", clean(r.PositionID), len(r.Issues))
		return errReported
	}
	return nil
}

func (r positionPnL) render(out *bytes.Buffer, withFills bool) {
	fmt.Fprintf(out, "P&L of position %s\n", clean(r.PositionID))
	fmt.Fprintf(out, "  symbol      %s (%s arbitrage, %s), settled in %s\n",
		clean(r.Symbol), clean(string(r.Strategy)), clean(string(r.Status)), orDash(r.Currency))
	fmt.Fprintf(out, "  price P&L   %s\n", r.PricePnL)
	fmt.Fprintf(out, "  funding     %s\n", r.Funding)
	fmt.Fprintf(out, "  fees        %s (paid)\n", r.Fees)
	fmt.Fprintf(out, "  net         %s\n", r.Net)
	if how := oneForOne(r.Currency); how != "" {
		fmt.Fprintf(out, "  note        long leg in %s, short leg in %s; %s\n", orDash(r.Long.Currency), orDash(r.Short.Currency), how)
	}
	if r.Complete {
		fmt.Fprintln(out, "  complete    yes")
	} else {
		fmt.Fprintln(out, "  complete    NO: the net leaves out what is listed here")
		for _, issue := range r.Issues {
			fmt.Fprintf(out, "  issue       %s\n", clean(issue))
		}
	}

	fmt.Fprintln(out, "Legs:")
	tw := newTable(out)
	tw.row("  LEG\tEXCHANGE\tOPENED/CLOSED (BASE)\tENTRY\tEXIT\tPRICE P&L\tFUNDING\tFEES (PAID)\tNET")
	for _, leg := range []struct {
		name string
		pnl  LegPnL
	}{{"long", r.Long}, {"short", r.Short}} {
		l := leg.pnl
		tw.row("  %s\t%s\t%s/%s\t%s\t%s\t%s\t%s\t%s\t%s", leg.name, orDash(l.ExchangeID),
			l.OpenedBaseQty, l.ClosedBaseQty, dec(l.EntryPrice), dec(l.ExitPrice), l.PricePnL, l.Funding, l.Fees, l.Net)
	}
	tw.flush()
	for _, leg := range []struct {
		name string
		pnl  LegPnL
	}{{"long", r.Long}, {"short", r.Short}} {
		if len(leg.pnl.UnconvertedFees) == 0 {
			continue
		}
		var parts []string
		for _, currency := range slices.Sorted(maps.Keys(leg.pnl.UnconvertedFees)) {
			parts = append(parts, fmt.Sprintf("%s %s", leg.pnl.UnconvertedFees[currency], clean(currency)))
		}
		fmt.Fprintf(out, "  not in the fees above (no recorded price to convert them): %s leg, %s\n", leg.name, strings.Join(parts, ", "))
	}

	r.renderExpected(out)
	r.renderPredicted(out)

	switch {
	case withFills:
		r.renderFills(out)
	case len(r.Fills) == 0:
		fmt.Fprintln(out, "Fills: none stored")
	default:
		fmt.Fprintf(out, "Fills: %d stored (-fills lists them)\n", len(r.Fills))
	}
	fmt.Fprintf(out, "Computed %s\n", ts(r.ComputedAt))
}

// renderExpected writes what the opportunity snapshot taken at open promised,
// beside what was filled.
func (r positionPnL) renderExpected(out *bytes.Buffer) {
	e := r.Expected
	if e == nil {
		note := r.ExpectedNote
		if note == "" {
			note = "no snapshot to compare with"
		}
		fmt.Fprintf(out, "Expected at open: nothing to compare with (%s)\n", clean(note))
		return
	}
	fmt.Fprintln(out, "Expected at open, against what was filled:")
	if r.ExpectedNote != "" {
		fmt.Fprintf(out, "  note            %s\n", clean(r.ExpectedNote))
	}
	fmt.Fprintf(out, "  entry spread    expected %s%%, filled %s%%\n", e.EntrySpreadPct, e.FilledEntrySpreadPct)
	for _, leg := range []struct {
		name string
		s    LegSlippage
	}{{"long", e.Long}, {"short", e.Short}} {
		fmt.Fprintf(out, "  %-5s slippage  quoted %s, filled %s: %s%%, cost %s %s (positive is worse than the quote)\n",
			leg.name, dec(leg.s.ExpectedPrice), dec(leg.s.FilledPrice), leg.s.SlippagePct, leg.s.SlippageCost, orDash(r.Currency))
	}
	if e.Funding == nil {
		fmt.Fprintf(out, "  funding         the snapshot holds no funding rates; %d of %d expected payment(s) recorded\n",
			e.FundingRecorded, e.FundingSettlements)
	} else {
		fmt.Fprintf(out, "  funding         expected %s over %d settlement(s); %d payment(s) recorded\n",
			*e.Funding, e.FundingSettlements, e.FundingRecorded)
	}
	fmt.Fprintf(out, "  fees            expected %s (the snapshot's taker rates on what was filled)\n", e.Fees)
}

// renderPredicted writes what the books said right before the open orders beside
// what they filled. A position opened with no max impact has none.
func (r positionPnL) renderPredicted(out *bytes.Buffer) {
	p := r.Predicted
	if p == nil {
		return
	}
	fmt.Fprintln(out, "Books at each open order, against what it filled:")
	for _, leg := range []struct {
		name string
		p    *LegPrediction
	}{{"long", p.Long}, {"short", p.Short}} {
		if leg.p == nil {
			fmt.Fprintf(out, "  %-5s no order with both a book and a fill\n", leg.name)
			continue
		}
		fmt.Fprintf(out, "  %-5s quoted %s, predicted %s, filled %s (of %s base)\n",
			leg.name, leg.p.QuotedPrice, leg.p.PredictedPrice, leg.p.FilledPrice, leg.p.BaseQty)
	}
}

func (r positionPnL) renderFills(out *bytes.Buffer) {
	if len(r.Fills) == 0 {
		fmt.Fprintln(out, "Fills: none stored")
		return
	}
	fmt.Fprintln(out, "Fills:")
	tw := newTable(out)
	tw.row("  FILLED AT\tLEG\tACTION\tEXCHANGE\tSIDE\tQTY (CONTRACTS)\tPRICE\tFEE\tLIQUIDITY\tSENT BY GEMBO\tTRADE ID")
	for _, f := range r.Fills {
		tw.row("  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s %s\t%s\t%s\t%s", ts(f.FilledAt), clean(f.Leg), clean(f.Action),
			clean(f.ExchangeID), f.Side, f.Qty, f.Price, f.FeeCost, orDash(f.FeeCurrency), orDash(f.Liquidity),
			yesNo(f.OrderID != ""), orDash(f.TradeID))
	}
	tw.flush()
}

// What -by of pnl summary names: a breakdown with the figures that belong to it.
const (
	byCloseReason = "close-reason"
	byVenue       = "venue"
)

func (a *app) pnlSummary(ctx context.Context, args []string) error {
	var from, to, by string
	fs := a.flags("pnl summary", "gembo pnl summary [-from DAY] [-to DAY] [-by close-reason|venue]", `Add up the stored P&L of every position by UTC day, venue and strategy. A day
is like 2026-12-01 and both ends are included. Amounts are in each position's
settle currency and are realized only. A summary that leaves out a position, or
holds one that misses something, says so, and the command exits 1.

-by close-reason shows the P&L by why each position closed, and how long
positions were held, from opening to closing; a position is placed in the day it
closed. -by venue shows the P&L by venue, and, per venue, how the opening fills
compare with the quotes of the offers that opened the positions (basis points,
weighted by what the quotes were worth, which is the cost of the fills against
the quotes over their value; positive is worse than the quote), and the spread
the offers showed beside the spread the fills gave; a position is placed in the
day it opened. These are read from what is stored and nothing is estimated: a position
whose P&L is incomplete, or that has no offer to compare with, is named with the
reason and is in none of the figures. -json prints all of it, whatever -by says.
`)
	fs.StringVar(&from, "from", "", "the first UTC day, like 2026-12-01")
	fs.StringVar(&to, "to", "", "the last UTC day, like 2026-12-31")
	fs.StringVar(&by, "by", "", "show one breakdown with its figures: close-reason (and hold time) or venue (and entry slippage and spread)")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("pnl summary takes flags only, not %q", rest[0])
	}
	from, to, by = strings.TrimSpace(from), strings.TrimSpace(to), strings.TrimSpace(by)
	for _, d := range []struct{ flag, day string }{{"from", from}, {"to", to}} {
		if _, err := time.Parse(time.DateOnly, d.day); d.day != "" && err != nil {
			return usagef("-%s %q is not a day like 2026-12-01", d.flag, d.day)
		}
	}
	if from != "" && to != "" && from > to {
		return usagef("-from %s is after -to %s", from, to)
	}
	if by != "" && by != byCloseReason && by != byVenue {
		return usagef("-by %q is not %s or %s", by, byCloseReason, byVenue)
	}
	query := url.Values{}
	if from != "" {
		query.Set("from", from)
	}
	if to != "" {
		query.Set("to", to)
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/pnl/summary", query, nil)
	if err != nil {
		return err
	}
	var s PnLSummary
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("read P&L summary: %w", err)
	}
	if a.asJSON {
		if err := a.emit(raw); err != nil {
			return err
		}
	} else {
		var out bytes.Buffer
		renderPnLSummary(&out, s, by)
		a.write(out.Bytes())
	}
	if len(s.Incomplete) > 0 || len(s.NotComputed) > 0 {
		a.eprintf("gembo: the summary misses something: %d incomplete position(s), %d without a stored P&L\n", len(s.Incomplete), len(s.NotComputed))
		return errReported
	}
	return nil
}

// renderPnLSummary writes the totals and then the breakdowns: by day, venue and
// strategy, or, for a -by, the one breakdown and the figures that go with it.
func renderPnLSummary(out *bytes.Buffer, s PnLSummary, by string) {
	period := "all days"
	switch {
	case s.From != "" && s.To != "":
		period = "from " + clean(s.From) + " to " + clean(s.To)
	case s.From != "":
		period = "from " + clean(s.From)
	case s.To != "":
		period = "up to " + clean(s.To)
	}
	fmt.Fprintf(out, "Realized P&L, %s (UTC days; each amount in its position's settle currency)\n", period)
	if len(s.Total) == 0 {
		fmt.Fprintln(out, "no P&L recorded")
	}
	renderPnLTotals(out, "Total", "", s.Total)
	for _, t := range s.Total {
		if how := oneForOne(t.Currency); how != "" {
			fmt.Fprintln(out, how)
		}
	}
	switch by {
	case byCloseReason:
		renderCloseReasons(out, s)
	case byVenue:
		renderPnLTotals(out, "By venue", "VENUE", s.ByVenue)
		renderEntryFigures(out, s)
	default:
		renderPnLTotals(out, "By day", "DAY", s.ByDay)
		renderPnLTotals(out, "By venue", "VENUE", s.ByVenue)
		renderPnLTotals(out, "By strategy", "STRATEGY", s.ByStrategy)
	}
	if len(s.Incomplete) > 0 {
		fmt.Fprintf(out, "Incomplete, counted above but each misses something (gembo pnl show ID says what): %s\n", cleanList(s.Incomplete))
	}
	if len(s.NotComputed) > 0 {
		fmt.Fprintf(out, "Not computed, closed with no stored P&L so counted nowhere (gembo pnl recompute works them out from the stored fills): %s\n", cleanList(s.NotComputed))
	}
}

// noCloseReason is how the table names a position that has none.
const noCloseReason = "(none)"

// renderCloseReasons writes the P&L by why each position closed, and how long
// the closed ones were held.
func renderCloseReasons(out *bytes.Buffer, s PnLSummary) {
	rows := slices.Clone(s.ByCloseReason)
	var none bool
	for i := range rows {
		if rows[i].Key == "" {
			rows[i].Key, none = noCloseReason, true
		}
	}
	renderPnLTotals(out, "By close reason", "CLOSE REASON", rows)
	if none {
		fmt.Fprintf(out, "  %s is a position that has no close reason, such as one still held\n", noCloseReason)
	}

	if s.HoldTime == nil {
		fmt.Fprintln(out, "Hold time: no closed position to measure in these days")
	} else {
		fmt.Fprintln(out, "Hold time of closed positions, from opening to closing (a position is placed in the day it closed):")
		tw := newTable(out)
		tw.row("  CLOSE REASON\tPOSITIONS\tMEAN\tMEDIAN\tSHORTEST\tLONGEST")
		row := func(label string, h HoldTime) {
			tw.row("  %s\t%d\t%s\t%s\t%s\t%s", label, h.Positions, holdText(h.MeanSecs), holdText(h.MedianSecs), holdText(h.MinSecs), holdText(h.MaxSecs))
		}
		row("all", *s.HoldTime)
		for _, h := range s.HoldByCloseReason {
			label := noCloseReason
			if h.CloseReason != "" {
				label = clean(h.CloseReason)
			}
			row(label, h)
		}
		tw.flush()
	}
	renderLeftOut(out, "Left out of the hold time", s.HoldLeftOut)
}

// holdText is a hold time given in seconds.
func holdText(secs int64) string { return spanText(time.Duration(secs) * time.Second) }

// renderEntryFigures writes how the opening fills compared with the offers'
// quotes: per venue, and the spread of each strategy.
func renderEntryFigures(out *bytes.Buffer, s PnLSummary) {
	if len(s.EntrySlippage) == 0 && len(s.EntrySpread) == 0 {
		fmt.Fprintln(out, "Entry: no position opened in these days could be compared with its offer")
	}
	if len(s.EntrySlippage) > 0 {
		fmt.Fprintln(out, "Entry slippage by venue, the offer's quote against the average fill, in basis points weighted by what the quotes were worth")
		fmt.Fprintln(out, "(positive is worse than the quote; a position is placed in the day it opened):")
		tw := newTable(out)
		tw.row("  VENUE\tLEGS\tSLIPPAGE (BP)")
		for _, v := range s.EntrySlippage {
			tw.row("  %s\t%d\t%s", orDash(v.Venue), v.Legs, v.SlippageBp.StringFixed(2))
		}
		tw.flush()
	}
	if len(s.EntrySpread) > 0 {
		fmt.Fprintln(out, "Entry spread, what the offer showed against what the fills gave, in percent, the mean over the positions of a strategy:")
		tw := newTable(out)
		tw.row("  STRATEGY\tPOSITIONS\tOFFERED\tFILLED\tFILLED - OFFERED")
		for _, e := range s.EntrySpread {
			tw.row("  %s\t%d\t%s\t%s\t%s", orDash(string(e.Strategy)), e.Positions,
				e.ExpectedPct.StringFixed(4), e.FilledPct.StringFixed(4), e.FilledPct.Sub(e.ExpectedPct).StringFixed(4))
		}
		tw.flush()
	}
	renderLeftOut(out, "Left out of the entry figures", s.EntryLeftOut)
}

// renderLeftOut names the positions a figure does not count, each with why.
func renderLeftOut(out *bytes.Buffer, title string, left []PnLLeftOut) {
	if len(left) == 0 {
		return
	}
	fmt.Fprintf(out, "%s, each named with why (nothing is estimated in its place):\n", title)
	for _, l := range left {
		fmt.Fprintf(out, "  %s  %s\n", clean(l.PositionID), clean(l.Reason))
	}
}

func cleanList(items []string) string {
	cleaned := make([]string, len(items))
	for i, s := range items {
		cleaned[i] = clean(s)
	}
	return strings.Join(cleaned, ", ")
}

// renderPnLTotals writes one table of totals. keyHeader is "" for the total,
// which has no key.
func renderPnLTotals(out *bytes.Buffer, title, keyHeader string, totals []PnLTotal) {
	if len(totals) == 0 {
		return
	}
	fmt.Fprintf(out, "%s:\n", title)
	tw := newTable(out)
	key := ""
	if keyHeader != "" {
		key = keyHeader + "\t"
	}
	tw.row("  %sCURRENCY\tPRICE P&L\tFUNDING\tFEES (PAID)\tNET", key)
	for _, t := range totals {
		cells := ""
		if keyHeader != "" {
			cells = orDash(t.Key) + "\t"
		}
		tw.row("  %s%s\t%s\t%s\t%s\t%s", cells, orDash(t.Currency), t.PricePnL, t.Funding, t.Fees, t.Net)
	}
	tw.flush()
}

// oneForOne says how an amount in two settle coins ("USDC+USDT") was added up,
// and nothing when its currency names one (issue #339).
func oneForOne(currency string) string {
	a, b, ok := strings.Cut(currency, "+")
	if !ok {
		return ""
	}
	return fmt.Sprintf("%s counts 1 %s as 1 %s", clean(currency), clean(a), clean(b))
}

// pnlRecomputed is what POST /v1/pnl/recompute answers.
type pnlRecomputed struct {
	Recomputed int      `json:"recomputed"`
	Incomplete []string `json:"incomplete"`
}

func (a *app) pnlRecompute(ctx context.Context, args []string) error {
	fs := a.flags("pnl recompute", "gembo pnl recompute", "Compute again, from the fills and funding payments Gembo has stored, the P&L\nof every position that has an order a venue accepted, and store it. It asks no\nvenue and sends no order. A position whose P&L still misses something is listed.\n")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("pnl recompute takes no arguments, not %q", rest[0])
	}
	raw, err := a.call(ctx, http.MethodPost, "/v1/pnl/recompute", nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var res pnlRecomputed
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("read recompute reply: %w", err)
	}
	a.printf("Computed the P&L of %d position(s) again from the stored fills and funding payments; no venue was asked.\n", res.Recomputed)
	if len(res.Incomplete) > 0 {
		a.printf("Still incomplete, each misses something (gembo pnl show ID says what): %s\n", cleanList(res.Incomplete))
	}
	return nil
}
