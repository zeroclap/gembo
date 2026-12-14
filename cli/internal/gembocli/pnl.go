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
  gembo pnl summary [-from D] [-to D]  net P&L by UTC day, venue and strategy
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

func (a *app) pnlSummary(ctx context.Context, args []string) error {
	var from, to string
	fs := a.flags("pnl summary", "gembo pnl summary [-from DAY] [-to DAY]", "Add up the stored P&L of every position by UTC day, venue and strategy. A day\nis like 2026-12-01 and both ends are included. Amounts are in each position's\nsettle currency and are realized only. A summary that leaves out a position, or\nholds one that misses something, says so, and the command exits 1.\n")
	fs.StringVar(&from, "from", "", "the first UTC day, like 2026-12-01")
	fs.StringVar(&to, "to", "", "the last UTC day, like 2026-12-31")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("pnl summary takes flags only, not %q", rest[0])
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	for _, d := range []struct{ flag, day string }{{"from", from}, {"to", to}} {
		if _, err := time.Parse(time.DateOnly, d.day); d.day != "" && err != nil {
			return usagef("-%s %q is not a day like 2026-12-01", d.flag, d.day)
		}
	}
	if from != "" && to != "" && from > to {
		return usagef("-from %s is after -to %s", from, to)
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
		renderPnLSummary(&out, s)
		a.write(out.Bytes())
	}
	if len(s.Incomplete) > 0 || len(s.NotComputed) > 0 {
		a.eprintf("gembo: the summary misses something: %d incomplete position(s), %d without a stored P&L\n", len(s.Incomplete), len(s.NotComputed))
		return errReported
	}
	return nil
}

func renderPnLSummary(out *bytes.Buffer, s PnLSummary) {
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
	renderPnLTotals(out, "By day", "DAY", s.ByDay)
	renderPnLTotals(out, "By venue", "VENUE", s.ByVenue)
	renderPnLTotals(out, "By strategy", "STRATEGY", s.ByStrategy)
	if len(s.Incomplete) > 0 {
		fmt.Fprintf(out, "Incomplete, counted above but each misses something (gembo pnl show ID says what): %s\n", cleanList(s.Incomplete))
	}
	if len(s.NotComputed) > 0 {
		fmt.Fprintf(out, "Not computed, closed with no stored P&L so counted nowhere (gembo pnl recompute works them out from the stored fills): %s\n", cleanList(s.NotComputed))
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
