package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const dealsUsage = `Usage:
  gembo deals enter [REF] [flags]                              open now, as a deal: the same command as positions open
  gembo deals arm [REF] [flags]                                open later, by itself, when conditions are met
  gembo deals cancel ID                                        cancel a deal that has not entered (proposed or armed)
  gembo deals list [-state S] [-strategy S] [-from D] [-to D]  deals, newest first, with what each came to
  gembo deals show ID [-orders]                                one deal by phase; ID is the deal's or its position's
  gembo deals report [-from D] [-to D] [-by B] [-strategy S]   expected against realized over many deals
`

const dealListDescription = `List deals, newest first: the offer's edge when it was accepted, the stored
net P&L, the net the offer promised for what was filled, and how much of that
was captured. A figure that what is stored does not give is "-" and WHY says
what is missing; nothing is estimated. -from and -to are the UTC days deals were
created in, both included. It reads what is stored and asks no venue.

An open the API refused is listed too: failed, ended refused, with no position;
so is one position-manager did not send. "deals show" says which check refused
it. What gembo holds back before it asks the API is not recorded.
`

const dealShowDescription = `Show one deal by phase: the offer that was accepted, as the API read it when it
created the position, how the position was opened, what happened while it was
held, what funding was expected and paid, how it was closed and what it came to,
then what is missing and why, the orders and the deal's events. ID is a deal ID
or a position ID; a deal outlives a deleted position. -orders also reads the
position's orders and venue fills. It reads what is stored and asks no venue.
-json prints everything, payloads and offers in full.
`

const dealCancelDescription = `Cancel a deal that has not entered, one that is proposed or armed ("deals
arm"). It sends no order and closes nothing. A deal that has a position is ended
through it: "gembo positions close", or "gembo positions delete" while it is
pending.
`

const dealReportDescription = `Add up the deals created in the UTC days -from to -to (both included, all days
without them), grouped by -by: venue, strategy (the default), close_reason,
actor, apr_band or top_usd_band. Each group has the realized net and what the
offers promised over the same deals, how much of that edge was captured, funding
expected and paid, entry slippage per venue, hold time and why the deals ended.
Every deal that is not in the edge figures is named with why; nothing is
estimated. A refused open is counted and named, and is in no other figure. A
deal is in both of its venues' groups, so those do not add up to the total. It
reads what is stored and asks no venue.
`

// maxDealDetail is how much of an event's payload the table shows; -json has all.
const maxDealDetail = 120

// dealDimensions are what deals report can group by, as the API names them.
var dealDimensions = []string{"venue", "strategy", "close_reason", "actor", "apr_band", "top_usd_band"}

func (a *app) deals(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("deals needs a subcommand\n\n%s", dealsUsage)
	}
	switch args[0] {
	case "enter":
		return a.open(ctx, "deals enter", args[1:])
	case "arm":
		return a.dealsArm(ctx, args[1:])
	case "cancel":
		return a.dealsCancel(ctx, args[1:])
	case "list":
		return a.dealsList(ctx, args[1:])
	case "show":
		return a.dealsShow(ctx, args[1:])
	case "report":
		return a.dealsReport(ctx, args[1:])
	}
	return usagef("unknown deals subcommand %q\n\n%s", args[0], dealsUsage)
}

// dayFlags are -from and -to of the commands that take days.
type dayFlags struct{ from, to string }

func (d *dayFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&d.from, "from", "", "the first UTC day, like 2026-12-01")
	fs.StringVar(&d.to, "to", "", "the last UTC day, like 2026-12-31")
}

// query checks the days and adds them to q.
func (d *dayFlags) query(q url.Values) error {
	d.from, d.to = strings.TrimSpace(d.from), strings.TrimSpace(d.to)
	for _, day := range []struct{ flag, value string }{{"from", d.from}, {"to", d.to}} {
		if day.value == "" {
			continue
		}
		if _, err := time.Parse(time.DateOnly, day.value); err != nil {
			return usagef("-%s %q is not a day like 2026-12-01", day.flag, day.value)
		}
		q.Set(day.flag, day.value)
	}
	if d.from != "" && d.to != "" && d.from > d.to {
		return usagef("-from %s is after -to %s", d.from, d.to)
	}
	return nil
}

// strategyQuery checks -strategy and adds it to q.
func strategyQuery(q url.Values, strategy string) error {
	switch s := ArbitrageType(strings.TrimSpace(strategy)); s {
	case "":
	case ArbitrageTypeFunding, ArbitrageTypeSpread:
		q.Set("strategy", string(s))
	default:
		return usagef("-strategy %q is not %s or %s", strategy, ArbitrageTypeFunding, ArbitrageTypeSpread)
	}
	return nil
}

// ---- list ----

func (a *app) dealsList(ctx context.Context, args []string) error {
	var days dayFlags
	var state, strategy string
	fs := a.flags("deals list", "gembo deals list [-state S] [-strategy S] [-from DAY] [-to DAY]", dealListDescription)
	fs.StringVar(&state, "state", "", "only these states, separated by commas: proposed, armed, entering, held, exiting, closed, cancelled, expired, failed")
	fs.StringVar(&strategy, "strategy", "", "only one strategy: funding or spread")
	days.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("deals list takes flags only, not %q", rest[0])
	}
	query := url.Values{}
	if s := strings.TrimSpace(state); s != "" {
		query.Set("state", s)
	}
	if err := strategyQuery(query, strategy); err != nil {
		return err
	}
	if err := days.query(query); err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/deals", query, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var deals []DealSummary
	if err := json.Unmarshal(raw, &deals); err != nil {
		return fmt.Errorf("read deals: %w", err)
	}
	var out bytes.Buffer
	renderDealList(&out, deals)
	a.write(out.Bytes())
	return nil
}

func renderDealList(out *bytes.Buffer, deals []DealSummary) {
	if len(deals) == 0 {
		fmt.Fprintln(out, "no deals")
		return
	}
	tw := newTable(out)
	tw.row("CREATED\tDEAL\tSTATE\tSYMBOL\tLONG/SHORT\tOFFERED\tNET\tEXPECTED\tCAPTURED\tWHY")
	for _, d := range deals {
		offered := "-"
		switch {
		case d.Strategy == ArbitrageTypeSpread && d.NetSpreadPct.Valid:
			offered = "spread " + pct(d.NetSpreadPct.Decimal)
		case d.NetAPRPct.Valid:
			offered = "APR " + pct(d.NetAPRPct.Decimal)
		}
		state := clean(string(d.State))
		if d.EndReason != "" && d.EndReason != string(d.State) {
			state += " (" + clean(d.EndReason) + ")"
		}
		if d.State == dealArmed && d.ExpiresAt != nil {
			state += " until " + ts(*d.ExpiresAt)
		}
		net := dealAmount(d.Net, d.Currency)
		if d.Net.Valid && !d.Complete {
			net += " (incomplete)"
		}
		why := ""
		if d.NoEdge != nil {
			why = clean(d.NoEdge.Reason)
		}
		tw.row("%s\t%s\t%s\t%s\t%s/%s\t%s\t%s\t%s\t%s\t%s", ts(d.CreatedAt), clean(d.ID), state, clean(d.Symbol),
			orDash(d.LongExchangeID), orDash(d.ShortExchangeID), offered, net,
			dealAmount(d.ExpectedNet, ""), share(d.EdgeCaptured), why)
	}
	tw.flush()
	if i := slices.IndexFunc(deals, func(d DealSummary) bool { return d.Net.Valid && oneForOne(d.Currency) != "" }); i >= 0 {
		fmt.Fprintln(out, oneForOne(deals[i].Currency))
	}
}

// dealAmount is a sum of money rounded for reading, "-" when it is not known.
func dealAmount(d decimal.NullDecimal, currency string) string {
	if !d.Valid {
		return "-"
	}
	s := d.Decimal.Round(4).String()
	if currency != "" {
		s += " " + clean(currency)
	}
	return s
}

// share is a ratio as a percent, "-" when it is not known.
func share(d decimal.NullDecimal) string {
	if !d.Valid {
		return "-"
	}
	return d.Decimal.Mul(decimal.NewFromInt(100)).Round(1).String() + "%"
}

// points is a figure in percent or percentage points, "-" when not known.
func points(d decimal.NullDecimal) string {
	if !d.Valid {
		return "-"
	}
	return pct(d.Decimal)
}

// bp is basis points, with a sign.
func bp(d decimal.Decimal) string {
	s := d.StringFixed(2)
	if d.IsPositive() {
		s = "+" + s
	}
	return s + " bp"
}

func offerAge(ms *int64) string {
	if ms == nil {
		return "age unknown"
	}
	return fmt.Sprintf("%.1f s old", float64(*ms)/1000)
}

// ---- cancel ----

func (a *app) dealsCancel(ctx context.Context, args []string) error {
	var yes bool
	fs := a.flags("deals cancel", "gembo deals cancel [-yes] ID", dealCancelDescription)
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return usagef("deals cancel takes one deal ID")
	}
	id := strings.TrimSpace(rest[0])
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	path := "/v1/deals/" + url.PathEscape(id)
	if !yes {
		raw, err := a.call(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return err
		}
		var d DealTrace
		if err := json.Unmarshal(raw, &d); err != nil {
			return fmt.Errorf("read deal: %w", err)
		}
		question := fmt.Sprintf("It sends no order.\nCancel deal %s (%s, %s) on %s?",
			clean(d.Deal.ID), clean(d.Deal.OpportunityKey), clean(string(d.Deal.State)), a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodPost, path+"/cancel", nil, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var deal Deal
	if err := json.Unmarshal(raw, &deal); err != nil {
		return fmt.Errorf("read cancelled deal: %w", err)
	}
	a.printf("Cancelled deal %s on %s. No order was sent.\n", clean(deal.ID), a.target)
	return nil
}

// ---- show ----

func (a *app) dealsShow(ctx context.Context, args []string) error {
	var withOrders bool
	fs := a.flags("deals show", "gembo deals show [-orders] ID|POSITION_ID", dealShowDescription)
	fs.BoolVar(&withOrders, "orders", false, "also read the position's orders and venue fills")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID("deals show", rest)
	if err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/deals/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return err
	}
	var d DealTrace
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("read deal: %w", err)
	}

	// The venue facts of a deal are at the routes of its position.
	var (
		orders              []ExchangeOrder
		report              positionPnL
		ordersRaw, fillsRaw json.RawMessage
	)
	if withOrders && d.Deal.PositionID != "" {
		ordersRaw, err = a.call(ctx, http.MethodGet, positionPath(d.Deal.PositionID, "/orders"), nil, nil)
		if err != nil {
			return fmt.Errorf("list orders: %w", err)
		}
		if err := json.Unmarshal(ordersRaw, &orders); err != nil {
			return fmt.Errorf("read orders: %w", err)
		}
		pnlRaw, err := a.call(ctx, http.MethodGet, positionPath(d.Deal.PositionID, "/pnl"), nil, nil)
		if err != nil {
			return fmt.Errorf("read fills: %w", err)
		}
		if err := json.Unmarshal(pnlRaw, &report); err != nil {
			return fmt.Errorf("read fills: %w", err)
		}
		var fills struct {
			Fills json.RawMessage `json:"fills"`
		}
		if err := json.Unmarshal(pnlRaw, &fills); err != nil {
			return fmt.Errorf("read fills: %w", err)
		}
		fillsRaw = fills.Fills
	}

	if a.asJSON {
		if ordersRaw == nil {
			return a.emit(raw)
		}
		var trace map[string]json.RawMessage
		if err := json.Unmarshal(raw, &trace); err != nil {
			return fmt.Errorf("read deal: %w", err)
		}
		trace["order_details"], trace["fills"] = ordersRaw, fillsRaw
		return a.emit(trace)
	}
	var out bytes.Buffer
	renderDeal(&out, d)
	if withOrders {
		if d.Deal.PositionID == "" {
			fmt.Fprintln(&out, "Order details: none, the deal has no position, so nothing was sent")
		} else {
			renderDealOrders(&out, orders)
			report.renderFills(&out)
		}
	}
	a.write(out.Bytes())
	return nil
}

// offerLine says what the offer of a deal was, and what was shown of it.
func offerLine(o TraceOffer) string {
	var parts []string
	switch {
	case !o.Typed && o.Absent != "":
		parts = append(parts, "none ("+clean(string(o.Absent))+")")
	case !o.Typed:
		parts = append(parts, "from before offers were typed")
	case o.Absent != "":
		parts = append(parts, "none ("+clean(string(o.Absent))+")")
	default:
		read := "version " + clean(o.Version)
		switch {
		case o.NetAPRPct.Valid:
			read += ", net APR after fees " + pct(o.NetAPRPct.Decimal)
		case o.NetSpreadPct.Valid:
			read += ", net spread " + pct(o.NetSpreadPct.Decimal)
		}
		parts = append(parts, read+", quotes "+offerAge(o.AgeMs))
	}
	if o.ShownVersion != "" {
		shown := "shown " + clean(o.ShownVersion)
		if d := o.Drift; d != nil {
			shown += ", " + offerAge(d.ShownAgeMs)
			switch {
			case d.NetAPRDelta.Valid:
				shown += ", read less shown " + pct(d.NetAPRDelta.Decimal) + " APR"
			case d.NetSpreadDelta.Valid:
				shown += ", read less shown " + pct(d.NetSpreadDelta.Decimal) + " spread"
			}
		}
		if o.ShownRecommended != nil && *o.ShownRecommended {
			shown += ", recommended"
		}
		parts = append(parts, shown)
	}
	if b := o.Bounds; b != nil {
		var required []string
		if b.MinNetAPR != nil {
			required = append(required, "min net APR "+pct(*b.MinNetAPR))
		}
		if b.MinNetSpread != nil {
			required = append(required, "min net spread "+pct(*b.MinNetSpread))
		}
		if b.MaxOfferAgeMs > 0 {
			required = append(required, fmt.Sprintf("max offer age %d ms", b.MaxOfferAgeMs))
		}
		if b.MinTopUSD != nil {
			required = append(required, "min "+b.MinTopUSD.String()+" USD at the quoted prices")
		}
		parts = append(parts, "required "+strings.Join(required, ", "))
	}
	return strings.Join(parts, " · ")
}

// actorName says who did something, and with what.
func actorName(actor Actor) string {
	name := string(actor.Kind)
	switch {
	case actor.Client != "":
		name += " (" + actor.Client + ")"
	case actor.Path != "":
		name += " (" + actor.Path + ")"
	}
	return clean(name)
}

// phase writes the lines of one phase under its name.
func phase(out *bytes.Buffer, name string, lines []string) {
	for i, line := range lines {
		if i > 0 {
			name = ""
		}
		fmt.Fprintf(out, "  %-11s %s\n", name, line)
	}
}

func entryLines(e TraceEntry) []string {
	var lines []string
	if e.OpenedAt == nil {
		lines = append(lines, "never opened")
	} else {
		first := "opened " + ts(*e.OpenedAt)
		if e.Status == PositionStatusPartiallyOpen {
			first += " (partially)"
		}
		if e.StepsTotal > 1 {
			first += fmt.Sprintf(", %d steps planned", e.StepsTotal)
		}
		lines = append(lines, first)
	}
	if len(e.Steps) > 0 {
		var steps []string
		for _, s := range e.Steps {
			step := fmt.Sprintf("step %d %s", s.N, clean(s.Outcome))
			if s.StopReason != StopReasonNone {
				step += " (" + clean(string(s.StopReason)) + ")"
			}
			steps = append(steps, step)
		}
		lines = append(lines, strings.Join(steps, " · "))
	}
	for _, n := range e.NotSent {
		lines = append(lines, fmt.Sprintf("not sent: %s (%s: %s)", clean(n.What), clean(n.Rule), clean(n.Detail)))
	}
	if e.ExpectedSpreadPct.Valid {
		lines = append(lines, fmt.Sprintf("entry spread offered %s, filled %s", points(e.ExpectedSpreadPct), points(e.FilledSpreadPct)))
	}
	if e.Long != nil && e.Short != nil {
		lines = append(lines, fmt.Sprintf("slippage long %s (%s) · short %s (%s), positive is worse than the quote",
			bp(e.Long.SlippageBp), clean(e.Long.Venue), bp(e.Short.SlippageBp), clean(e.Short.Venue)))
	}
	if p := e.Predicted; p != nil {
		for _, leg := range []struct {
			name string
			p    *LegPrediction
		}{{"long", p.Long}, {"short", p.Short}} {
			if leg.p != nil {
				lines = append(lines, fmt.Sprintf("%s book: predicted %s, filled %s", leg.name, leg.p.PredictedPrice.Round(8), leg.p.FilledPrice.Round(8)))
			}
		}
	}
	return lines
}

func heldLines(state DealState, h TraceHeld) []string {
	held := "hold time not known"
	switch {
	case h.HoldSecs != nil:
		held = holdText(*h.HoldSecs)
	case state == "held" || state == "exiting":
		held = "still held"
	}
	lines := []string{held}
	for _, f := range h.FeedHolds {
		line := fmt.Sprintf("%s held %d× for the %s feed, %s in all", clean(f.Path), f.Holds, clean(f.Venue), holdText(f.HeldSecs))
		if f.StillHeld {
			line += ", and held now"
		}
		lines = append(lines, line)
	}
	failed := func(line, why string) string {
		if why != "" {
			line += " failed: " + clean(why)
		}
		return line
	}
	for _, m := range h.Margin {
		line := fmt.Sprintf("margin %s on the %s leg", signed(m.Amount), clean(m.Leg))
		if m.Auto {
			line += " by itself"
		}
		if m.Unknown {
			lines = append(lines, line+" unknown: "+clean(m.Error))
			continue
		}
		lines = append(lines, failed(line, m.Error))
	}
	for _, s := range h.SizeChanges {
		lines = append(lines, failed(fmt.Sprintf("size %s of %s", clean(s.Action), s.BaseQty), s.Error))
	}
	for _, r := range h.Rebalances {
		lines = append(lines, fmt.Sprintf("rebalanced: the %s leg reduced by %s", clean(r.Leg), r.BaseQty))
	}
	return lines
}

func fundingLines(f *TraceFunding) []string {
	return []string{fmt.Sprintf("expected %s (offer rate, %d settlement(s)) · paid %s (%d payment(s)) · paid-7d baseline %s",
		dealAmount(f.Expected, ""), f.Settlements, dealAmount(f.Paid, ""), f.Payments, dealAmount(f.Paid7dBaseline, ""))}
}

func exitLines(e TraceExit) []string {
	var lines []string
	switch {
	case e.RequestedBy != nil:
		line := "close asked by " + actorName(*e.RequestedBy)
		if e.RequestedAt != nil {
			line += " " + ts(*e.RequestedAt)
		}
		if t := e.Trigger; t != nil {
			line += ": " + clean(t.Rule)
			// A leg that is gone has no figures to show.
			if !t.Observed.IsZero() || !t.Threshold.IsZero() {
				line += fmt.Sprintf(" (%s against %s)", t.Observed.Round(6), t.Threshold.Round(6))
			}
		}
		lines = append(lines, line)
	case e.CloseReason != "":
		lines = append(lines, "closed: "+clean(string(e.CloseReason)))
	default:
		lines = append(lines, "no close asked for")
	}
	for _, failure := range e.Failures {
		lines = append(lines, "a close did not go through: "+clean(failure))
	}
	if e.SnapshotSource != "" || e.FilledSpreadPct.Valid {
		lines = append(lines, fmt.Sprintf("exit spread quoted %s (snapshot %s), filled %s, filled less quoted %s",
			points(e.SnapshotSpreadPct), orDash(e.SnapshotSource), points(e.FilledSpreadPct), points(e.QualityPct)))
	}
	return lines
}

func secsText(secs *int64) string {
	if secs == nil {
		return "-"
	}
	return holdText(*secs)
}

// ruleState is how an order by rules stands, in words.
func ruleState(r TraceRules) string {
	if r.State == workEnded {
		return "ended " + clean(r.EndReason)
	}
	return clean(r.State) + " in " + clean(r.Phase)
}

// sideLine is one side of a deal's rules: which fired and what was got.
func sideLine(name string, s *TraceRuleSide) string {
	fired := "no rule has fired"
	switch {
	case s.Trigger == "stop_loss" || s.Trigger == "max_hold":
		fired = "ended by the " + strings.ReplaceAll(s.Trigger, "_", "-")
	case s.Rule > 0 && s.Rule <= len(s.Rules):
		fired = fmt.Sprintf("rule %d fired (%s)", s.Rule, clean(s.Rules[s.Rule-1]))
	case s.Rule > 0:
		fired = fmt.Sprintf("rule %d fired", s.Rule)
	}
	return fmt.Sprintf("%s: %s · %d chunk(s), %s base · spread got %s, when armed %s",
		name, fired, s.Chunks, s.BaseQty, nullPct(s.SpreadPct), nullPct(s.SpreadAtArmPct))
}

func ruleDealLines(r TraceRules) []string {
	lines := []string{fmt.Sprintf("work order %s: %s · %d chunk(s) in all · first fill after %s · lasted %s",
		clean(r.WorkOrderID), ruleState(r), r.Chunks, secsText(r.WaitedSecs), secsText(r.LastedSecs))}
	if r.Entry != nil {
		line := sideLine("entry", r.Entry)
		if r.EntryEndReason != "" {
			line += " · ended " + clean(r.EntryEndReason)
		}
		lines = append(lines, line)
	}
	if r.Exit != nil {
		lines = append(lines, sideLine("exit", r.Exit))
	}
	return append(lines, fmt.Sprintf("funding APR: when armed %s, at the first fill %s, at the end %s · funding received %s",
		nullPct(r.FundingAPRAtArm), nullPct(r.FundingAPRAtFirstFill), nullPct(r.FundingAPRAtEnd),
		dealAmount(r.FundingReceived, "")))
}

func resultLines(r TraceResult) []string {
	complete := "complete"
	switch {
	case !r.Net.Valid:
		complete = "no P&L stored"
	case !r.Complete:
		complete = "incomplete"
	}
	lines := []string{fmt.Sprintf("net %s · expected %s · edge captured %s · %s",
		dealAmount(r.Net, r.Currency), dealAmount(r.ExpectedNet, ""), share(r.EdgeCaptured), complete)}
	if how := oneForOne(r.Currency); how != "" && r.Net.Valid {
		lines = append(lines, how)
	}
	for _, issue := range r.Issues {
		lines = append(lines, "issue: "+clean(issue))
	}
	return lines
}

func renderDeal(out *bytes.Buffer, d DealTrace) {
	deal := d.Deal
	fmt.Fprintf(out, "Deal %s (%s, %s)\n", clean(deal.ID), clean(string(deal.State)), clean(deal.Origin))
	// None when the pending one was deleted, or the deal never had one.
	position := clean(deal.PositionID)
	if position == "" {
		position = "none"
	}
	fmt.Fprintf(out, "  position    %s\n", position)
	fmt.Fprintf(out, "  opportunity %s\n", clean(deal.OpportunityKey))
	fmt.Fprintf(out, "  created     %s by %s\n", ts(deal.CreatedAt), actorName(deal.CreatedBy))
	if deal.ExpiresAt != nil {
		waits := "was armed, to expire "
		if deal.State == dealArmed {
			waits = "armed: waits for its conditions until "
		}
		fmt.Fprintf(out, "  entry by    %s%s\n", waits, ts(*deal.ExpiresAt))
	}
	if deal.EndedAt != nil {
		reason := ""
		if deal.EndReason != "" {
			reason = " (" + clean(deal.EndReason) + ")"
		}
		fmt.Fprintf(out, "  ended       %s%s\n", ts(*deal.EndedAt), reason)
	}
	phase(out, "offer", []string{offerLine(d.Offer)})
	phase(out, "entry", entryLines(d.Entry))
	phase(out, "held", heldLines(deal.State, d.Held))
	if d.Funding != nil {
		phase(out, "funding", fundingLines(d.Funding))
	}
	phase(out, "exit", exitLines(d.Exit))
	if d.Rules != nil {
		phase(out, "rules", ruleDealLines(*d.Rules))
	}
	phase(out, "result", resultLines(d.Result))
	if len(d.Gaps) > 0 {
		fmt.Fprintln(out, "Missing:")
		for _, g := range d.Gaps {
			fmt.Fprintf(out, "  %-8s %s\n", clean(g.Phase), clean(g.Reason))
		}
	}
	if len(d.Orders) > 0 {
		fmt.Fprintln(out, "Orders (-orders adds what each filled, and the fills):")
		tw := newTable(out)
		tw.row("  LEG\tACTION\tEXCHANGE\tCLIENT ORDER ID\tSTATUS")
		for _, o := range d.Orders {
			tw.row("  %s\t%s\t%s\t%s\t%s", clean(o.Leg), clean(o.Action), clean(o.ExchangeID), orDash(o.ClientOrderID), clean(o.Status))
		}
		tw.flush()
	}
	renderDealEvents(out, d.Events)
}

func renderDealEvents(out *bytes.Buffer, events []DealEvent) {
	if len(events) == 0 {
		fmt.Fprintln(out, "Events: none")
		return
	}
	fmt.Fprintln(out, "Events:")
	tw := newTable(out)
	tw.row("  AT\tEVENT\tBY\tDETAIL")
	for _, e := range events {
		kind := clean(string(e.Kind))
		if e.Derived {
			kind += " (derived)"
		}
		detail := clean(string(e.Payload))
		if detail == "{}" {
			detail = ""
		}
		if r := []rune(detail); len(r) > maxDealDetail {
			detail = string(r[:maxDealDetail-3]) + "..."
		}
		tw.row("  %s\t%s\t%s\t%s", ts(e.At), kind, actorName(e.Actor), detail)
	}
	tw.flush()
}

func renderDealOrders(out *bytes.Buffer, orders []ExchangeOrder) {
	if len(orders) == 0 {
		fmt.Fprintln(out, "Order details: none")
		return
	}
	fmt.Fprintln(out, "Order details:")
	tw := newTable(out)
	tw.row("  CREATED\tCLIENT ORDER ID\tLEG\tACTION\tSIDE\tEXCHANGE\tFILLED/REQUESTED (BASE)\tAVG PRICE\tFEE\tSTATUS")
	for _, o := range orders {
		tw.row("  %s\t%s\t%s\t%s\t%s\t%s\t%s/%s\t%s\t%s\t%s", ts(o.CreatedAt), orDash(o.ClientOrderID), clean(o.Leg), clean(o.Action),
			clean(o.Side), clean(o.ExchangeID), o.FilledBaseQty, o.RequestedBaseQty, dec(o.AveragePrice), dec(o.FeeCost), clean(o.Status))
	}
	tw.flush()
}

// ---- report ----

func (a *app) dealsReport(ctx context.Context, args []string) error {
	var days dayFlags
	var by, strategy string
	fs := a.flags("deals report", "gembo deals report [-from DAY] [-to DAY] [-by "+strings.Join(dealDimensions, "|")+"] [-strategy funding|spread]", dealReportDescription)
	fs.StringVar(&by, "by", "strategy", "what to group by: "+strings.Join(dealDimensions, ", "))
	fs.StringVar(&strategy, "strategy", "", "only one strategy: funding or spread")
	days.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("deals report takes flags only, not %q", rest[0])
	}
	if by = strings.TrimSpace(by); !slices.Contains(dealDimensions, by) {
		return usagef("-by %q is not one of %s", by, strings.Join(dealDimensions, ", "))
	}
	query := url.Values{"by": {by}}
	if err := strategyQuery(query, strategy); err != nil {
		return err
	}
	if err := days.query(query); err != nil {
		return err
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/deals/report", query, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var r DealReport
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("read deals report: %w", err)
	}
	var out bytes.Buffer
	renderDealReport(&out, r)
	a.write(out.Bytes())
	return nil
}

// dealRows are the rows of a report's tables: the groups, and then the total.
func dealRows(r DealReport) []DealReportGroup {
	return append(slices.Clone(r.Groups), r.Total)
}

func renderDealReport(out *bytes.Buffer, r DealReport) {
	period := "all days"
	switch {
	case r.From != "" && r.To != "":
		period = "from " + clean(r.From) + " to " + clean(r.To)
	case r.From != "":
		period = "from " + clean(r.From)
	case r.To != "":
		period = "up to " + clean(r.To)
	}
	only := ""
	if r.Strategy != "" {
		only = ", " + clean(string(r.Strategy)) + " only"
	}
	fmt.Fprintf(out, "Deals by %s, %s%s (deals by the UTC day they were created)\n", clean(r.By), period, only)
	if r.Total.Deals == 0 {
		fmt.Fprintln(out, "no deals")
		return
	}
	if r.By == "venue" {
		fmt.Fprintln(out, "A deal is in the group of each of its two venues, with its whole result: the groups do not add up to the total.")
	}

	key := func(g DealReportGroup) string {
		if g.Key == "total" {
			return "TOTAL"
		}
		return clean(g.Key)
	}
	tw := newTable(out)
	tw.row("GROUP\tDEALS\tCLOSED\tCOMPLETE\tEDGE MEDIAN\tHOLD P50\tENDED BY")
	for _, g := range dealRows(r) {
		hold := "-"
		if g.HoldP50 != nil {
			hold = holdText(*g.HoldP50)
		}
		var reasons []string
		for _, c := range g.CloseReasons {
			reasons = append(reasons, fmt.Sprintf("%s %d", clean(c.Reason), c.Deals))
		}
		tw.row("%s\t%d\t%d\t%d\t%s (%d)\t%s\t%s", key(g), g.Deals, g.Closed, g.Complete,
			share(g.EdgeMedian), g.EdgeDeals, hold, strings.Join(reasons, ", "))
	}
	tw.flush()

	fmt.Fprintln(out, "Net: realized over the deals that ended with a complete P&L; expected and compared over the same closed deals")
	tw = newTable(out)
	tw.row("  GROUP\tCURRENCY\tREALIZED\tEXPECTED\tCOMPARED\tCAPTURED (WEIGHTED)")
	for _, g := range dealRows(r) {
		for _, m := range g.Money {
			tw.row("  %s\t%s\t%s (%d)\t%s\t%s (%d)\t%s", key(g), orDash(m.Currency), m.RealizedNet.Round(4), m.RealizedDeals,
				m.ExpectedNet.Round(4), m.ComparedNet.Round(4), m.ComparedDeals, share(m.EdgeWeighted))
		}
	}
	tw.flush()
	for _, m := range r.Total.Money {
		if how := oneForOne(m.Currency); how != "" {
			fmt.Fprintln(out, how)
		}
	}

	fmt.Fprintln(out, "Funding of closed funding deals: expected at the offered rate and as the pair had paid over 7 days, against paid")
	tw = newTable(out)
	tw.row("  GROUP\tCURRENCY\tEXPECTED\tPAID\tPAID-7D BASELINE\tPAID OF THOSE")
	var funded bool
	for _, g := range dealRows(r) {
		for _, m := range g.Money {
			if m.FundingDeals == 0 {
				continue
			}
			funded = true
			tw.row("  %s\t%s\t%s (%d)\t%s\t%s (%d)\t%s", key(g), orDash(m.Currency), m.FundingExpected.Round(4), m.FundingDeals,
				m.FundingPaid.Round(4), m.BaselineExpected.Round(4), m.BaselineDeals, m.BaselinePaid.Round(4))
		}
	}
	if funded {
		tw.flush()
	} else {
		fmt.Fprintln(out, "  none")
	}

	fmt.Fprintln(out, "Entry slippage of each leg against the offer's quote, per venue (positive is worse than the quote)")
	tw = newTable(out)
	tw.row("  GROUP\tVENUE\tLEGS\tP50\tP90")
	for _, g := range dealRows(r) {
		for _, s := range g.Slippage {
			tw.row("  %s\t%s\t%d\t%s\t%s", key(g), orDash(s.Venue), s.Legs, bp(s.P50Bp), bp(s.P90Bp))
		}
	}
	tw.flush()

	fmt.Fprintln(out, "Medians, in percentage points: exit spread filled less quoted, and the offer read less what was shown")
	tw = newTable(out)
	tw.row("  GROUP\tEXIT QUALITY\tNET APR DRIFT\tNET SPREAD DRIFT")
	for _, g := range dealRows(r) {
		tw.row("  %s\t%s (%d)\t%s (%d)\t%s (%d)", key(g), points(g.ExitQualityMedianPct), g.ExitQualityDeals,
			points(g.NetAPRDriftMedian), g.NetAPRDriftDeals, points(g.NetSpreadDriftMedian), g.NetSpreadDriftDeals)
	}
	tw.flush()
	fmt.Fprintln(out, "A number in brackets is how many deals the figure is over.")

	if len(r.Rules) > 0 {
		fmt.Fprintln(out, "Deals that ran by rules:")
		for _, d := range r.Rules {
			fmt.Fprintf(out, "  %s\n", clean(d.DealID))
			for _, line := range ruleDealLines(d.TraceRules) {
				fmt.Fprintf(out, "    %s\n", line)
			}
			for _, gap := range d.Gaps {
				fmt.Fprintf(out, "    missing: %s\n", clean(gap))
			}
		}
	}

	if len(r.LeftOut) == 0 {
		return
	}
	fmt.Fprintln(out, "Not in the edge figures, each with why (nothing is estimated in its place):")
	for _, l := range r.LeftOut {
		fmt.Fprintf(out, "  %s  %s: %s\n", clean(l.DealID), clean(l.Reason), clean(l.Detail))
	}
}
