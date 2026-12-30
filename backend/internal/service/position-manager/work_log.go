package positionmanager

// What the execution log (internal/pkg/execlog) records of a work order. A
// record is written on a change, plus a summary a minute while an order waits,
// never one for each quote.

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/rulefigures"
)

// flipSpacing is the least time between two records of one condition's changes;
// those that come closer are counted on the next one.
const flipSpacing = 10 * time.Second

// record is a record of o with everything that joins it to the rest.
func (t *Trader) record(o *domain.WorkOrder, kind execlog.Kind) execlog.Record {
	return execlog.Record{
		Kind: kind, Side: sideOf(o.Phase), DealID: o.DealID, PositionID: o.PositionID, OrderID: o.ID,
		Symbol: o.Symbol, LongExchange: o.LongExchangeID, ShortExchange: o.ShortExchangeID,
		Mode: string(t.guard.Mode()),
	}
}

func (t *Trader) logHold(o *domain.WorkOrder, held bool, reason, detail string, heldFor time.Duration) {
	r := t.record(o, execlog.KindHold)
	r.Hold = &execlog.Hold{Held: held, Reason: reason, Detail: detail, HeldForMs: heldFor.Milliseconds()}
	t.executions.Write(r)
}

// logEnd records an order that ended, once for this process.
func (t *Trader) logEnd(ctx context.Context, o *domain.WorkOrder) {
	w := t.work
	w.mu.Lock()
	logged := w.ended[o.ID]
	w.ended[o.ID] = true
	w.mu.Unlock()
	if logged {
		return
	}
	o = t.noteEndFunding(ctx, o)
	p := o.Progress
	side, rule, filled, spread := execlog.SideEntry, p.EntryRule, p.EntryBaseQty, p.EntrySpread()
	spreadAtArm := o.Baseline.EntrySpread
	if o.Phase == domain.WorkExit {
		side, rule, filled, spread = execlog.SideExit, p.ExitRule, p.ExitBaseQty, p.ExitSpread()
		spreadAtArm = o.Baseline.ExitSpread
	}
	// What was to be done: of an entry, the size where it is a quantity; of an
	// exit, what was entered.
	total := p.EntryBaseQty
	if o.Phase == domain.WorkEntry {
		if req, err := requestOf(o); err == nil && req.SizeType == domain.SizeTypeQuantity {
			total = req.RequestedSize
		}
	}
	end := execlog.End{
		Reason: o.EndReason, Total: total, Filled: filled, Chunks: o.Chunks, RuleIndex: rule,
		SpreadGot: spread, SpreadAtArm: spreadAtArm, FundingAtArm: o.Baseline.FundingAPR,
		FundingAtEnd: o.Baseline.FundingAPRAtEnd, FundingAtOpen: o.Baseline.FundingAPRAtFill,
	}
	if o.EndedAt != nil {
		end.LastedMs = o.EndedAt.Sub(o.CreatedAt).Milliseconds()
	}
	if p.FirstFillAt != nil {
		end.WaitedMs = p.FirstFillAt.Sub(o.CreatedAt).Milliseconds()
	}
	r := t.record(o, execlog.KindEnd)
	r.Side, r.End = side, &end
	t.executions.Write(r)
}

// logChunk records a decision to send a chunk.
func (t *Trader) logChunk(o *domain.WorkOrder, chunk int, decided execlog.Chunk) {
	w := t.work
	w.mu.Lock()
	delete(w.skipped, o.ID)
	w.mu.Unlock()
	t.writeChunk(o, chunk, decided)
}

// skipChunk records a decision not to send, once for each reason in a row.
func (t *Trader) skipChunk(o *domain.WorkOrder, reason string, decided execlog.Chunk) {
	w := t.work
	w.mu.Lock()
	said := w.skipped[o.ID] == reason
	w.skipped[o.ID] = reason
	w.mu.Unlock()
	if said {
		return
	}
	decided.Send, decided.Reason = false, reason
	t.writeChunk(o, o.Chunks+1, decided)
}

func (t *Trader) writeChunk(o *domain.WorkOrder, chunk int, decided execlog.Chunk) {
	r := t.record(o, execlog.KindChunk)
	r.Chunk, r.Decided = chunk, &decided
	t.executions.Write(r)
}

// logLeg is a leg as a chunk's record has it: its quote and funding, and the
// prices of the chunk in the book that was read.
func logLeg(l rulefigures.Leg, bookIn, bookOut decimal.NullDecimal, bookAt *time.Time) execlog.Leg {
	out := execlog.Leg{BookIn: bookIn, BookOut: bookOut, BookAt: bookAt}
	if k := l.Ticker; k != nil {
		out.Bid, out.Ask = decimal.NewNullDecimal(k.Bid), decimal.NewNullDecimal(k.Ask)
		if !k.SourceTime.IsZero() {
			at := k.SourceTime.UTC()
			out.QuoteAt = &at
		}
	}
	if f := l.Funding; f != nil {
		out.FundingRate = decimal.NewNullDecimal(f.Rate)
		out.FundingIntervalHours = f.IntervalHours
		if !f.FetchedAt.IsZero() {
			at := f.FetchedAt.UTC()
			out.FundingAt = &at
		}
		if !f.NextFundingTime.IsZero() {
			at := f.NextFundingTime.UTC()
			out.NextFundingAt = &at
		}
	}
	return out
}

// conditionTrack is what was last recorded of a condition, or of a whole rule.
type conditionTrack struct {
	met    bool
	since  time.Time
	best   decimal.NullDecimal
	logged time.Time
	flips  int
}

// ruleTracker follows the conditions of one order's rules between records.
type ruleTracker struct {
	phase      domain.WorkPhase
	conditions map[[2]int]*conditionTrack // rule from 1, condition, -1 for the rule
	summaryAt  time.Time
	best       []decimal.NullDecimal // of each condition, since the last summary
	last       []execlog.Condition
}

// follow records what changed of the rules since the last look, and a summary
// once a period.
func (t *Trader) follow(o *domain.WorkOrder, k *ruleTracker, rules []domain.Rule, judged []execlog.Condition) {
	now := t.work.now()
	if k.phase != o.Phase || k.conditions == nil || len(k.best) != len(judged) {
		*k = ruleTracker{
			phase: o.Phase, conditions: make(map[[2]int]*conditionTrack), summaryAt: now,
			best: make([]decimal.NullDecimal, len(judged)),
		}
	}
	k.last = judged

	met := make(map[int]bool, len(rules))
	for i := range rules {
		met[i+1] = true
	}
	for n, c := range judged {
		met[c.Rule] = met[c.Rule] && c.Met
		k.best[n] = betterOf(domain.RuleOp(c.Op), k.best[n], c.Value)
		t.followOne(o, k, [2]int{c.Rule, c.Condition}, rules[c.Rule-1].Conditions[c.Condition].String(),
			c.Met, domain.RuleOp(c.Op), c.Value, now)
	}
	for i, r := range rules {
		if len(r.Conditions) > 1 {
			t.followOne(o, k, [2]int{i + 1, -1}, r.String(), met[i+1], "", decimal.NullDecimal{}, now)
		}
	}

	if now.Sub(k.summaryAt) < workSummaryEvery {
		return
	}
	filled, total := o.Progress.EntryBaseQty, decimal.Zero
	if o.Phase == domain.WorkExit {
		filled, total = o.Progress.ExitBaseQty, o.Progress.EntryBaseQty
	} else if req, err := requestOf(o); err == nil && req.SizeType == domain.SizeTypeQuantity {
		total = req.RequestedSize
	}
	r := t.record(o, execlog.KindSummary)
	r.Waiting = &execlog.Summary{
		ForMs: now.Sub(k.summaryAt).Milliseconds(), Filled: filled, Total: total, Held: t.work.heldBy(o.ID),
		Conditions: k.last, Best: append([]decimal.NullDecimal(nil), k.best...),
	}
	t.executions.Write(r)
	k.summaryAt = now
	k.best = make([]decimal.NullDecimal, len(judged))
}

// followOne records a change of one condition, or of a rule.
func (t *Trader) followOne(o *domain.WorkOrder, k *ruleTracker, key [2]int, text string, met bool,
	op domain.RuleOp, value decimal.NullDecimal, now time.Time) {
	c := k.conditions[key]
	if c == nil {
		c = &conditionTrack{}
		k.conditions[key] = c
	}
	if met && c.met {
		c.best = betterOf(op, c.best, value)
		return
	}
	if met == c.met {
		return
	}
	var metFor time.Duration
	if c.met {
		metFor = now.Sub(c.since)
	}
	best := c.best
	c.met = met
	if met {
		c.since, c.best = now, value
	}
	if now.Sub(c.logged) < flipSpacing {
		c.flips++
		return
	}
	rec := execlog.Rule{Rule: key[0], Condition: key[1], Text: text, Met: met, Value: value, Flips: c.flips}
	if !met {
		rec.Best, rec.MetForMs = best, metFor.Milliseconds()
	}
	r := t.record(o, execlog.KindRule)
	r.Rule = &rec
	t.executions.Write(r)
	c.logged, c.flips = now, 0
}

// betterOf is the better of two values of a figure for a condition that wants it
// above or below its limit.
func betterOf(op domain.RuleOp, a, b decimal.NullDecimal) decimal.NullDecimal {
	switch {
	case !b.Valid:
		return a
	case !a.Valid:
		return b
	case op.Above() == b.Decimal.GreaterThan(a.Decimal):
		return b
	}
	return a
}
