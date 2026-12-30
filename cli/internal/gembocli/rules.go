package gembocli

// Entry and exit by rules (issue #362): the flags deals arm takes for them, and
// "gembo rules", which shows, adds, changes and cancels the running orders. The
// API checks and stores the terms, and position-manager acts on them.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const rulesUsage = `usage: gembo rules list [-all]
       gembo rules show ID [-watch]
       gembo rules add POSITION_ID -exit RULE ... -max-hold 7d -at-max-hold close|keep
       gembo rules change ID [flags]
       gembo rules cancel ID [-side entry|exit|all]

A work order enters and exits a position by rules on funding and spread. A deal
is armed with one by "deals arm -enter"; "rules add" gives an open position exit
rules.`

const ruleSyntax = `A rule is conditions joined by "and", all of which must hold; of several rules
any one is enough. A condition is a figure, a comparison (>, >=, <, <=) and a
number, in percent:

  funding_apr   the short leg's funding rate less the long leg's, a year
  funding_8h    the same, per 8 hours
  spread        how far the short venue's price is above the long venue's, at
                the prices a chunk would trade at: entry prices going in, exit
                prices coming out
  net_apr       funding_apr less round-trip fees; entry rules only

A figure that is unknown or old never satisfies a condition.`

// maxConfirmFor bounds -confirm-for, as the API does.
const maxConfirmFor = 10 * time.Minute

// cancelRetry is how often a cancel that found a chunk being sent is tried
// again, and how many times.
const (
	cancelRetryEvery = time.Second
	cancelRetries    = 30
	codeChunkInFligh = "chunk_in_flight"
)

var (
	conditionPattern = regexp.MustCompile(`^\s*([a-z0-9_]+)\s*(>=|<=|>|<)\s*(-?(?:\d+(?:\.\d+)?|\.\d+))\s*%?\s*$`)
	andPattern       = regexp.MustCompile(`(?i)\s+and\s+`)
)

// parseRule reads a rule as an operator writes it.
func parseRule(s string) (Rule, error) {
	var r Rule
	for _, part := range andPattern.Split(strings.TrimSpace(s), -1) {
		m := conditionPattern.FindStringSubmatch(part)
		if m == nil {
			return r, fmt.Errorf("%q is not a condition like \"spread > 1\" or \"funding_apr < 0\"", strings.TrimSpace(part))
		}
		limit, err := decimal.NewFromString(m[3])
		if err != nil {
			return r, fmt.Errorf("%q: %w", m[3], err)
		}
		r.Conditions = append(r.Conditions, Condition{Figure: m[1], Op: m[2], Limit: limit})
	}
	return r, nil
}

func ruleText(r Rule) string {
	parts := make([]string, len(r.Conditions))
	for i, c := range r.Conditions {
		parts[i] = fmt.Sprintf("%s %s %s", clean(c.Figure), clean(c.Op), c.Limit)
	}
	return strings.Join(parts, " and ")
}

// parseHold reads a length of time that may be in days: 7d, 1d12h, 90m.
func parseHold(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	var days time.Duration
	if before, after, found := strings.Cut(s, "d"); found {
		n, err := strconv.Atoi(before)
		if err != nil || n < 0 || n > 3650 {
			return 0, errors.New("not a length of time, like 7d or 4h")
		}
		days, s = time.Duration(n)*24*time.Hour, after
		if s == "" {
			return days, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, errors.New("not a length of time, like 7d or 4h")
	}
	return days + d, nil
}

func holdFlag(into *time.Duration) func(string) error {
	return func(value string) error {
		d, err := parseHold(value)
		if err != nil {
			return err
		}
		*into = d
		return nil
	}
}

// entryBlock and exitBlock are the rules as the API takes them.
type entryBlock struct {
	Rules        []Rule `json:"rules"`
	ChunkSize    string `json:"chunk_size,omitempty"`
	ConfirmForMs *int64 `json:"confirm_for_ms,omitempty"`
}

type exitBlock struct {
	Rules             []Rule `json:"rules"`
	ChunkSize         string `json:"chunk_size,omitempty"`
	SizeType          string `json:"size_type,omitempty"`
	ConfirmForMs      *int64 `json:"confirm_for_ms,omitempty"`
	StopLossSpreadPct string `json:"stop_loss_spread_pct,omitempty"`
	MaxHoldDuration   int64  `json:"max_hold_duration"`
	AtMaxHold         string `json:"at_max_hold"`
}

// ruleFlags are the flags that state rules and their terms.
type ruleFlags struct {
	enter, exit []Rule
	chunk       string
	exitChunk   string
	confirm     *time.Duration
	atMaxHold   string
}

func ruleFlag(into *[]Rule, allAtOnce bool) func(string) error {
	return func(value string) error {
		r, err := parseRule(value)
		if err != nil {
			return err
		}
		r.AllAtOnce = allAtOnce
		*into = append(*into, r)
		return nil
	}
}

// register adds the flags of rules; entry says whether entry rules are taken.
func (f *ruleFlags) register(fs *flag.FlagSet, entry bool) {
	if entry {
		fs.Func("enter", "enter while this rule holds, like \"funding_apr > 5 and spread > 1\"; repeat for more", ruleFlag(&f.enter, false))
		fs.StringVar(&f.chunk, "chunk", "", "with rules: the size of each chunk, in the unit of -size; empty is the whole at once")
	}
	fs.Func("exit", "exit while this rule holds, a chunk at a time; repeat for more", ruleFlag(&f.exit, false))
	fs.Func("exit-all", "exit all that is held in one order when this rule holds; repeatable", ruleFlag(&f.exit, true))
	fs.StringVar(&f.exitChunk, "exit-chunk", "", "the size of each exit chunk, when it is not -chunk; 0 is all at once")
	fs.Func("confirm-for", "how long a rule must hold before a chunk is sent (default 5s)", func(value string) error {
		d, err := time.ParseDuration(strings.TrimSpace(value))
		if err != nil || d < 0 || d > maxConfirmFor || d%time.Millisecond != 0 {
			return fmt.Errorf("not a length of time from 0 to %s", maxConfirmFor)
		}
		f.confirm = &d
		return nil
	})
	fs.StringVar(&f.atMaxHold, "at-max-hold", "", "with exit rules: close or keep the position once it has been held for -max-hold")
}

func (f *ruleFlags) confirmMs() *int64 {
	if f.confirm == nil {
		return nil
	}
	ms := f.confirm.Milliseconds()
	return &ms
}

// checkChunk refuses a chunk size that is none; "0" is all at once where zero
// says so.
func checkChunk(flagName, value string, zero bool) error {
	if value == "" {
		return nil
	}
	d, err := decimal.NewFromString(value)
	if err != nil || d.IsNegative() || (d.IsZero() && !zero) {
		return usagef("-%s %q is not a positive number", flagName, value)
	}
	return nil
}

// chunkText is the chunk as the API takes it: zero is left out.
func chunkText(value string) string {
	if d, err := decimal.NewFromString(value); err != nil || d.IsZero() {
		return ""
	}
	return value
}

// exitTermsOf are the exit rules of an arm or an add. chunk is what -chunk
// says, which -exit-chunk overrides.
func (f *ruleFlags) exitTermsOf(chunk, stopLoss string, maxHold time.Duration) (*exitBlock, error) {
	switch {
	case maxHold <= 0:
		return nil, usagef("exit rules need -max-hold: how long the position is held at most")
	case maxHold%time.Second != 0:
		return nil, usagef("-max-hold must be a whole number of seconds, like 90s or 4h")
	case f.atMaxHold != "close" && f.atMaxHold != "keep":
		return nil, usagef("exit rules need -at-max-hold close or -at-max-hold keep")
	}
	if f.exitChunk != "" {
		chunk = f.exitChunk
	}
	return &exitBlock{Rules: f.exit, ChunkSize: chunkText(chunk), ConfirmForMs: f.confirmMs(),
		StopLossSpreadPct: stopLoss, MaxHoldDuration: int64(maxHold / time.Second), AtMaxHold: f.atMaxHold}, nil
}

// armTerms are the rules of a deal that is being armed.
type armTerms struct {
	entry *entryBlock
	exit  *exitBlock
}

// armTerms are what the flags of deals arm say of rules, nil when the deal waits
// for an edge instead. It takes the stop-loss and the max hold off the open,
// where they would be a spread position's own.
func (f *ruleFlags) armTerms(o *openFlags, arm *armFlags) (*armTerms, error) {
	if len(f.enter) == 0 {
		for name, given := range map[string]bool{
			"exit": len(f.exit) > 0, "chunk": f.chunk != "", "exit-chunk": f.exitChunk != "",
			"confirm-for": f.confirm != nil, "at-max-hold": f.atMaxHold != "",
		} {
			if given {
				return nil, usagef("-%s is of a deal that is entered by rules, with -enter; to give an open position exit rules, use \"rules add\"", name)
			}
		}
		return nil, nil
	}
	for name, given := range map[string]bool{
		"min-net-apr": o.minNetAPR != nil, "min-net-spread": o.minNetSpread != nil,
		"min-top-usd": arm.minTop != "", "max-offer-age": o.maxOfferAge != nil, "portion": o.portion != "",
		"price-min": o.priceMin != "", "price-max": o.priceMax != "", "target-spread": o.target != "",
	} {
		if given {
			return nil, usagef("-%s is not taken with -enter: state it as a rule", name)
		}
	}
	if err := checkChunk("chunk", f.chunk, false); err != nil {
		return nil, err
	}
	if err := checkChunk("exit-chunk", f.exitChunk, true); err != nil {
		return nil, err
	}
	out := &armTerms{entry: &entryBlock{Rules: f.enter, ChunkSize: f.chunk, ConfirmForMs: f.confirmMs()}}
	if len(f.exit) > 0 {
		var err error
		if out.exit, err = f.exitTermsOf(f.chunk, o.stopLoss, o.maxHold); err != nil {
			return nil, err
		}
	} else {
		if o.stopLoss != "" || o.maxHold > 0 || f.atMaxHold != "" || f.exitChunk != "" {
			return nil, usagef("-stop-loss-spread, -max-hold, -at-max-hold and -exit-chunk are of exit rules: add -exit or -exit-all")
		}
	}
	o.stopLoss, o.maxHold = "", 0
	return out, nil
}

// ruleLines writes rules, one a line, under a name.
func ruleLines(out *bytes.Buffer, name string, rules []Rule) {
	for i, r := range rules {
		how := ""
		if r.AllAtOnce {
			how = "  (all at once)"
		}
		label := name
		if i > 0 {
			label = "  or"
		}
		fmt.Fprintf(out, "  %-9s %s%s\n", label, ruleText(r), how)
	}
}

func chunkWords(chunk string) string {
	if chunk == "" {
		return "all at once"
	}
	return "in chunks of " + chunk
}

func confirmWords(ms *int64) string {
	if ms == nil {
		return "5s"
	}
	return (time.Duration(*ms) * time.Millisecond).String()
}

func exitRuleLines(out *bytes.Buffer, x *exitBlock) {
	ruleLines(out, "exit", x.Rules)
	fmt.Fprintf(out, "            %s, once a rule has held for %s\n", chunkWords(x.ChunkSize), confirmWords(x.ConfirmForMs))
	stop := "none"
	if x.StopLossSpreadPct != "" {
		stop = "exit spread " + x.StopLossSpreadPct + "% closes all"
	}
	then := "closes all"
	if x.AtMaxHold == "keep" {
		then = "ends the exit rules and keeps the position"
	}
	fmt.Fprintf(out, "  stop-loss %s\n", stop)
	fmt.Fprintf(out, "  max hold  %s, then %s\n", time.Duration(x.MaxHoldDuration)*time.Second, then)
}

// render writes what a deal that is armed with rules waits for.
func (t *armTerms) render(out *bytes.Buffer, o openFlags, deadline time.Time) {
	ruleLines(out, "enter", t.entry.Rules)
	fmt.Fprintf(out, "            %s, once a rule has held for %s; max impact %s%%\n",
		chunkWords(t.entry.ChunkSize), confirmWords(t.entry.ConfirmForMs), o.limit())
	fmt.Fprintf(out, "  until     %s\n", ts(deadline))
	if t.exit == nil {
		fmt.Fprintln(out, "  exit      no rules: the position is held until you close it")
		return
	}
	exitRuleLines(out, t.exit)
}

const exitSwitchedOff = "order guard: exit orders are switched OFF (ORDER_GUARD_EXIT_ORDER): exit rules, the stop-loss and the max hold send nothing until it is switched on"

// armedByRules says what was armed, what its rules read now and what to watch it
// with.
func (a *app) armedByRules(raw json.RawMessage, dealID, until string) error {
	var armed ArmedRules
	if err := json.Unmarshal(raw, &armed); err != nil {
		return fmt.Errorf("read armed deal: %w", err)
	}
	var out bytes.Buffer
	w := armed.WorkOrder
	fmt.Fprintf(&out, "Armed deal %s with work order %s on %s; it enters until %s. No order was sent.\n",
		clean(dealID), clean(w.ID), a.target, until)
	nowLines(&out, w)
	for _, line := range armed.Warnings {
		fmt.Fprintf(&out, "warning: %s\n", clean(line))
	}
	fmt.Fprintf(&out, "Watch it with: %s\nCancel it with: %s\n",
		a.command("rules show "+clean(w.ID)), a.command("rules cancel "+clean(w.ID)))
	a.write(out.Bytes())
	return nil
}

func (a *app) rules(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usagef("rules needs a subcommand\n\n%s", rulesUsage)
	}
	switch args[0] {
	case "list":
		return a.rulesList(ctx, args[1:])
	case "show":
		return a.rulesShow(ctx, args[1:])
	case "add":
		return a.rulesAdd(ctx, args[1:])
	case "change":
		return a.rulesChange(ctx, args[1:])
	case "cancel":
		return a.rulesCancel(ctx, args[1:])
	}
	return usagef("unknown rules subcommand %q\n\n%s", args[0], rulesUsage)
}

func workPath(id string) string { return "/v1/work-orders/" + url.PathEscape(id) }

func oneOrder(command string, rest []string) (string, error) {
	if len(rest) != 1 || strings.TrimSpace(rest[0]) == "" {
		return "", usagef("%s takes one work order ID, as \"rules list\" shows it", command)
	}
	return strings.TrimSpace(rest[0]), nil
}

// filledText is how far an order is: what it has entered of its size, and what
// its exit has closed.
func filledText(w WorkOrderView) string {
	if w.Phase == workPhaseExit {
		if w.Progress.ExitBaseQty.IsZero() {
			return "-"
		}
		return "exited " + w.Progress.ExitBaseQty.String() + " base"
	}
	unit := ""
	if w.SizeType == string(SizeTypePrice) {
		unit = " USD"
	}
	return fmt.Sprintf("%s of %s%s", w.Progress.EntryDone, w.RequestedSize, unit)
}

// stateText is the state of an order in words.
func stateText(w WorkOrderView) string {
	if w.State == workEnded {
		return "ended: " + clean(w.EndReason)
	}
	if w.HoldReason != "" {
		return "held: " + clean(w.HoldReason)
	}
	return clean(w.State)
}

func (a *app) rulesList(ctx context.Context, args []string) error {
	var all bool
	fs := a.flags("rules list", "gembo rules list [-all]", "List the work orders that are running.\n")
	fs.BoolVar(&all, "all", false, "the ended ones too")
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usagef("rules list takes flags only, not %q", rest[0])
	}
	query := url.Values{}
	if all {
		query.Set("all", "true")
	}
	raw, err := a.call(ctx, http.MethodGet, "/v1/work-orders", query, nil)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var orders []WorkOrderView
	if err := json.Unmarshal(raw, &orders); err != nil {
		return fmt.Errorf("read work orders: %w", err)
	}
	if len(orders) == 0 {
		a.printf("no work orders\n")
		return nil
	}
	var out bytes.Buffer
	tw := newTable(&out)
	tw.row("ID\tSTATE\tPHASE\tSYMBOL\tLONG\tSHORT\tFILLED\tPOSITION\tCREATED")
	for _, w := range orders {
		position := "-"
		if w.PositionID != "" {
			position = clean(w.PositionID)
		}
		tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(w.ID), stateText(w), clean(w.Phase), clean(w.Symbol),
			clean(w.LongExchangeID), clean(w.ShortExchangeID), filledText(w), position, ts(w.CreatedAt))
	}
	tw.flush()
	a.write(out.Bytes())
	return nil
}

// conditionText is a condition against what its figure reads.
func conditionText(c WorkConditionNow) string {
	read := "unknown (" + clean(c.Unknown) + ")"
	if c.Value.Valid {
		read = c.Value.Decimal.Round(4).String()
	}
	met := "not met"
	if c.Met {
		met = "met"
	}
	return fmt.Sprintf("%s %s %s: now %s, %s", clean(c.Figure), clean(c.Op), c.Limit, read, met)
}

func leftText(ms int64) string {
	return (time.Duration(ms) * time.Millisecond).Round(time.Second).String()
}

// nowLines writes what the rules of an order read now.
func nowLines(out *bytes.Buffer, w WorkOrderView) {
	n := w.Now
	if n == nil {
		return
	}
	for _, r := range n.Rules {
		holds := "does not hold"
		if r.Met {
			holds = "HOLDS"
		}
		how := ""
		if r.AllAtOnce {
			how = " (all at once)"
		}
		fmt.Fprintf(out, "  %s rule %d%s %s\n", clean(w.Phase), r.Rule, how, holds)
		for _, c := range r.Conditions {
			fmt.Fprintf(out, "    %s\n", conditionText(c))
		}
	}
	if n.StopLoss != nil {
		fmt.Fprintf(out, "  stop-loss %s\n", conditionText(*n.StopLoss))
	}
	if n.EntryExpiresInMs != nil {
		fmt.Fprintf(out, "  entry expires in %s\n", leftText(*n.EntryExpiresInMs))
	}
	if n.MaxHoldInMs != nil {
		fmt.Fprintf(out, "  max hold in %s\n", leftText(*n.MaxHoldInMs))
	}
}

// renderWorkOrder writes one order: its terms, what it has done and what its
// rules read now.
func renderWorkOrder(out *bytes.Buffer, w WorkOrderView) {
	fmt.Fprintf(out, "work order %s\n", clean(w.ID))
	fmt.Fprintf(out, "  pair      %s long %s, short %s\n", clean(w.Symbol), clean(w.LongExchangeID), clean(w.ShortExchangeID))
	fmt.Fprintf(out, "  deal      %s\n", clean(w.DealID))
	if w.PositionID != "" {
		fmt.Fprintf(out, "  position  %s\n", clean(w.PositionID))
	}
	fmt.Fprintf(out, "  state     %s (%s)\n", stateText(w), clean(w.Phase))
	if w.HoldDetail != "" {
		fmt.Fprintf(out, "  held by   %s\n", clean(w.HoldDetail))
	}
	if e := w.Entry; e != nil {
		ruleLines(out, "enter", e.Rules)
		chunk := ""
		if !e.ChunkSize.IsZero() {
			chunk = e.ChunkSize.String()
		}
		fmt.Fprintf(out, "            %s, once a rule has held for %s; max impact %s%%; until %s\n",
			chunkWords(chunk), confirmWords(&e.ConfirmForMs), e.MaxImpactPct, ts(e.ExpiresAt))
		ended := ""
		if w.EntryEndReason != "" {
			ended = "; ended: " + clean(w.EntryEndReason)
		}
		fmt.Fprintf(out, "  entered   %s of %s in %d chunks%s\n",
			w.Progress.EntryDone, w.RequestedSize, w.Progress.EntryChunks, ended)
		if w.EntrySpread.Valid {
			fmt.Fprintf(out, "            at a spread of %s%%\n", w.EntrySpread.Decimal.Round(4))
		}
	}
	if w.Exit == nil {
		fmt.Fprintln(out, "  exit      no rules: what is entered is held until you close it")
	}
	if x := w.Exit; x != nil {
		exitRuleLines(out, x.block())
		if w.Progress.ExitChunks > 0 {
			fmt.Fprintf(out, "  exited    %s base in %d chunks", w.Progress.ExitBaseQty, w.Progress.ExitChunks)
			if w.ExitSpread.Valid {
				fmt.Fprintf(out, " at a spread of %s%%", w.ExitSpread.Decimal.Round(4))
			}
			fmt.Fprintln(out)
		}
	}
	nowLines(out, w)
}

// block are stored exit terms as the request states them.
func (x ExitTerms) block() *exitBlock {
	ms := x.ConfirmForMs
	b := &exitBlock{Rules: x.Rules, SizeType: x.SizeType, ConfirmForMs: &ms,
		MaxHoldDuration: x.MaxHoldMs / 1000, AtMaxHold: x.AtMaxHold}
	if !x.ChunkSize.IsZero() {
		b.ChunkSize = x.ChunkSize.String()
	}
	if !x.StopLossSpreadPct.IsZero() {
		b.StopLossSpreadPct = x.StopLossSpreadPct.String()
	}
	return b
}

// block are stored entry terms as the request states them.
func (e EntryTerms) block() *entryBlock {
	ms := e.ConfirmForMs
	b := &entryBlock{Rules: e.Rules, ConfirmForMs: &ms}
	if !e.ChunkSize.IsZero() {
		b.ChunkSize = e.ChunkSize.String()
	}
	return b
}

func (a *app) readWorkOrder(ctx context.Context, id string) (WorkOrderView, json.RawMessage, error) {
	var w WorkOrderView
	raw, err := a.call(ctx, http.MethodGet, workPath(id), nil, nil)
	if err != nil {
		return w, nil, err
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return w, nil, fmt.Errorf("read work order: %w", err)
	}
	return w, raw, nil
}

func (a *app) rulesShow(ctx context.Context, args []string) error {
	var w watchFlags
	fs := a.flags("rules show", "gembo rules show [-watch] [-interval 2s] ID",
		"Show one work order: its rules, what it has filled, what each condition reads\nnow against its limit, what holds it and how long it has left.\n"+watchDescription)
	w.register(fs)
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	if err := w.check(fs); err != nil {
		return err
	}
	id, err := oneOrder("rules show", rest)
	if err != nil {
		return err
	}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		order, raw, err := a.readWorkOrder(ctx, id)
		if err != nil {
			return reading{}, err
		}
		var out bytes.Buffer
		renderWorkOrder(&out, order)
		return reading{text: out.Bytes(), data: raw}, nil
	})
}

// printChange says what a change of an order made of it.
func (a *app) printChange(raw json.RawMessage, what string) error {
	if a.asJSON {
		return a.emit(raw)
	}
	var (
		w        WorkOrderView
		warnings WorkWarnings
	)
	if err := json.Unmarshal(raw, &w); err != nil {
		return fmt.Errorf("read work order: %w", err)
	}
	if err := json.Unmarshal(raw, &warnings); err != nil {
		return fmt.Errorf("read work order: %w", err)
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "%s on %s. No order was sent.\n", what, a.target)
	renderWorkOrder(&out, w)
	for _, line := range warnings.Warnings {
		fmt.Fprintf(&out, "warning: %s\n", clean(line))
	}
	a.write(out.Bytes())
	return nil
}

const rulesAddDescription = `Give an open position exit rules: position-manager closes it, with real orders,
while they hold. -max-hold and -at-max-hold are required. A position with a
spread target, stop-loss or max hold of its own takes none.

` + ruleSyntax

func (a *app) rulesAdd(ctx context.Context, args []string) error {
	var (
		f        ruleFlags
		stopLoss string
		sizeType string
		maxHold  time.Duration
		yes      bool
	)
	fs := a.flags("rules add", "gembo rules add POSITION_ID -exit RULE ... -max-hold 7d -at-max-hold close|keep", rulesAddDescription)
	f.register(fs, false)
	fs.StringVar(&f.chunk, "chunk", "", "the size of each chunk; empty closes all at once")
	fs.StringVar(&stopLoss, "stop-loss-spread", "", "close all when the exit spread reaches this percent")
	fs.Func("max-hold", "how long the position is held at most, like 4h or 7d", holdFlag(&maxHold))
	fs.StringVar(&sizeType, "size-type", "", "what a chunk is: quantity or price; empty is the position's")
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID("rules add", rest)
	if err != nil {
		return err
	}
	if len(f.exit) == 0 {
		return usagef("rules add needs -exit or -exit-all")
	}
	if err := checkChunk("chunk", f.chunk, true); err != nil {
		return err
	}
	if err := checkChunk("exit-chunk", f.exitChunk, true); err != nil {
		return err
	}
	exit, err := f.exitTermsOf(f.chunk, stopLoss, maxHold)
	if err != nil {
		return err
	}
	exit.SizeType = sizeType
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	if !yes {
		raw, err := a.call(ctx, http.MethodGet, positionPath(id, ""), nil, nil)
		if err != nil {
			return err
		}
		var p PositionView
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("read position: %w", err)
		}
		var out bytes.Buffer
		fmt.Fprintf(&out, "  position  %s: %s long %s, short %s (%s)\n", clean(p.ID), clean(p.Symbol),
			clean(p.LongExchangeID), clean(p.ShortExchangeID), clean(string(p.Status)))
		exitRuleLines(&out, exit)
		for _, line := range a.exitGuardSummary(ctx) {
			fmt.Fprintf(&out, "  %s\n", line)
		}
		a.eprint(out.String())
		if err := a.confirm(fmt.Sprintf("Put these exit rules on the position on %s? position-manager closes it by itself, with real orders.", a.target)); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodPost, "/v1/work-orders", nil,
		map[string]any{"position_id": id, "exit": exit})
	if err != nil {
		return err
	}
	return a.printChange(raw, "Added exit rules")
}

// exitGuardSummary says what would keep exit rules from closing now.
func (a *app) exitGuardSummary(ctx context.Context) []string {
	g, _, err := a.readGuard(ctx)
	switch {
	case err != nil:
		return []string{"order guard: could not be read (" + clean(err.Error()) + ")"}
	case g.Settings == nil:
		return []string{"order guard: position-manager has not published its settings, so it is not known whether exit orders are on"}
	}
	var out []string
	if g.Listening != nil && !*g.Listening {
		out = append(out, "position-manager: not listening (stopped or still starting); nothing acts on the rules until it runs")
	}
	if !g.Settings.Automatic[guardPathExitOrder] {
		out = append(out, exitSwitchedOff)
	}
	if g.Settings.Mode != modeLive {
		out = append(out, fmt.Sprintf("order guard: mode is %s: nothing is sent", clean(g.Settings.Mode)))
	}
	return out
}

const rulesChangeDescription = `Change the rules of a running work order, or their terms. What is not stated is
kept. -enter replaces every entry rule; -exit and -exit-all together replace
every exit rule. -chunk is the entry's chunk and -exit-chunk the exit's. The
entry cannot be changed once it has ended. No order is sent by the change.

` + ruleSyntax

func (a *app) rulesChange(ctx context.Context, args []string) error {
	var (
		f        ruleFlags
		stopLoss string
		maxHold  time.Duration
		yes      bool
	)
	fs := a.flags("rules change", "gembo rules change ID [flags]", rulesChangeDescription)
	f.register(fs, true)
	fs.StringVar(&stopLoss, "stop-loss-spread", "", "close all when the exit spread reaches this percent; 0 removes it")
	fs.Func("max-hold", "how long the position is held at most, like 4h or 7d", holdFlag(&maxHold))
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneOrder("rules change", rest)
	if err != nil {
		return err
	}
	if err := checkChunk("chunk", f.chunk, true); err != nil {
		return err
	}
	if err := checkChunk("exit-chunk", f.exitChunk, true); err != nil {
		return err
	}
	if err := checkChunk("stop-loss-spread", stopLoss, true); err != nil {
		return err
	}
	if maxHold%time.Second != 0 {
		return usagef("-max-hold must be a whole number of seconds, like 90s or 4h")
	}
	if f.atMaxHold != "" && f.atMaxHold != "close" && f.atMaxHold != "keep" {
		return usagef("-at-max-hold is close or keep, not %q", f.atMaxHold)
	}
	ofEntry := len(f.enter) > 0 || flagSet(fs, "chunk")
	ofExit := len(f.exit) > 0 || flagSet(fs, "exit-chunk") || flagSet(fs, "stop-loss-spread") ||
		flagSet(fs, "max-hold") || flagSet(fs, "at-max-hold")
	if !ofEntry && !ofExit && f.confirm == nil {
		return usagef("rules change needs what to change")
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	current, _, err := a.readWorkOrder(ctx, id)
	if err != nil {
		return err
	}
	// -confirm-for alone is of the phase the order is in.
	if !ofEntry && !ofExit {
		ofEntry, ofExit = current.Phase == workPhaseEntry, current.Phase == workPhaseExit
	}

	body := map[string]any{}
	var out bytes.Buffer
	if ofEntry {
		if current.Entry == nil || current.Phase != workPhaseEntry {
			return errors.New("the entry of this work order has ended, so it cannot be changed")
		}
		entry := current.Entry.block()
		if len(f.enter) > 0 {
			entry.Rules = f.enter
		}
		if flagSet(fs, "chunk") {
			entry.ChunkSize = chunkText(f.chunk)
		}
		if f.confirm != nil {
			entry.ConfirmForMs = f.confirmMs()
		}
		body["entry"] = entry
		ruleLines(&out, "enter", entry.Rules)
		fmt.Fprintf(&out, "            %s, once a rule has held for %s\n", chunkWords(entry.ChunkSize), confirmWords(entry.ConfirmForMs))
	}
	if ofExit {
		exit := &exitBlock{}
		if current.Exit != nil {
			exit = current.Exit.block()
		}
		if len(f.exit) > 0 {
			exit.Rules = f.exit
		}
		if flagSet(fs, "exit-chunk") {
			exit.ChunkSize = chunkText(f.exitChunk)
		}
		if f.confirm != nil {
			exit.ConfirmForMs = f.confirmMs()
		}
		if flagSet(fs, "stop-loss-spread") {
			exit.StopLossSpreadPct = chunkText(stopLoss)
		}
		if flagSet(fs, "max-hold") {
			exit.MaxHoldDuration = int64(maxHold / time.Second)
		}
		if f.atMaxHold != "" {
			exit.AtMaxHold = f.atMaxHold
		}
		if len(exit.Rules) == 0 || exit.MaxHoldDuration <= 0 || exit.AtMaxHold == "" {
			return usagef("this work order has no exit rules yet: state -exit, -max-hold and -at-max-hold")
		}
		body["exit"] = exit
		exitRuleLines(&out, exit)
	}
	if !yes {
		a.eprint(out.String())
		if err := a.confirm(fmt.Sprintf("Change work order %s on %s to this?", clean(current.ID), a.target)); err != nil {
			return err
		}
	}
	raw, err := a.call(ctx, http.MethodPut, workPath(id), nil, body)
	if err != nil {
		return err
	}
	return a.printChange(raw, "Changed the work order")
}

const rulesCancelDescription = `Cancel a work order. No order is sent: what is held stays held. -side entry
stops the entry, and a position that was entered goes on to its exit rules; -side
exit removes the exit rules, the stop-loss and the max hold. A deal that has not
entered is cancelled with its order.
`

func (a *app) rulesCancel(ctx context.Context, args []string) error {
	var (
		side string
		yes  bool
	)
	fs := a.flags("rules cancel", "gembo rules cancel [-yes] [-side entry|exit|all] ID", rulesCancelDescription)
	fs.StringVar(&side, "side", "all", "entry, exit or all")
	fs.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	rest, err := a.parseAnywhere(fs, args)
	if err != nil {
		return err
	}
	id, err := oneOrder("rules cancel", rest)
	if err != nil {
		return err
	}
	if side != "entry" && side != "exit" && side != "all" {
		return usagef("-side is entry, exit or all, not %q", side)
	}
	if err := a.needYesForJSON(yes); err != nil {
		return err
	}
	if !yes {
		w, _, err := a.readWorkOrder(ctx, id)
		if err != nil {
			return err
		}
		what := "all of work order"
		if side != "all" {
			what = "the " + side + " of work order"
		}
		question := fmt.Sprintf("It sends no order.\nCancel %s %s (%s long %s, short %s) on %s?", what,
			clean(w.ID), clean(w.Symbol), clean(w.LongExchangeID), clean(w.ShortExchangeID), a.target)
		if err := a.confirm(question); err != nil {
			return err
		}
	}
	query := url.Values{"side": {side}}
	var raw json.RawMessage
	for attempt := 0; ; attempt++ {
		raw, err = a.call(ctx, http.MethodDelete, workPath(id), query, nil)
		var refused *APIError
		if err == nil || !errors.As(err, &refused) || refused.Code != codeChunkInFligh || attempt >= cancelRetries {
			break
		}
		if attempt == 0 {
			a.eprintf("a chunk is being sent; waiting for it to finish\n")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cancelRetryEvery):
		}
	}
	if err != nil {
		return err
	}
	return a.printChange(raw, "Cancelled")
}
