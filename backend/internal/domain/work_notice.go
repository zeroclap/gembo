package domain

import (
	"errors"
	"time"

	"github.com/shopspring/decimal"
)

// What a user is told of an entry or exit by rules (issue #371): that it
// happened, that it is close, and that something holds it. Nothing here decides
// an order; internal/pkg/notify writes the messages and internal/pkg/rulewatch
// what is news.

// What sent a chunk of an exit, as WorkProgress.ExitTrigger has it.
const (
	ChunkByRule     = "rule"
	ChunkByStopLoss = "stop_loss"
	ChunkByMaxHold  = "max_hold"
)

// WorkSummary is what a work order's chunks had filled, on one side, when that
// side ended.
type WorkSummary struct {
	BaseQty decimal.Decimal `json:"base_qty"`
	Chunks  int             `json:"chunks"`
	// SpreadPct is the spread the chunks filled at, and FundingAPRPct what the
	// pair paid a year: of an entry at its first fill, of an exit at its end.
	// Null when there is nothing to work one out of.
	SpreadPct     decimal.NullDecimal `json:"spread_pct"`
	FundingAPRPct decimal.NullDecimal `json:"funding_apr_pct"`
	// Rule is the number, from 1, of the rule that sent the last chunk, and
	// RuleText that rule as the operator wrote it. 0 and empty when no rule did.
	Rule     int    `json:"rule,omitempty"`
	RuleText string `json:"rule_text,omitempty"`
	// Trigger is what sent the last chunk of an exit (ChunkByRule and the
	// others).
	Trigger string `json:"trigger,omitempty"`
}

// SummarizeWork is what o's chunks of phase have filled. The funding of an exit
// is not on the order when the message is written; the caller adds it.
func SummarizeWork(o *WorkOrder, phase WorkPhase) *WorkSummary {
	p := o.Progress
	var (
		s     WorkSummary
		rule  int
		rules []Rule
	)
	if phase == WorkExit {
		s = WorkSummary{BaseQty: p.ExitBaseQty, Chunks: p.ExitChunks, SpreadPct: p.ExitSpread(), Trigger: p.ExitTrigger}
		// The last rule stays on the order when a stop-loss closed the rest.
		if p.ExitTrigger == ChunkByRule {
			rule = p.ExitRule
		}
		if o.Exit != nil {
			rules = o.Exit.Rules
		}
	} else {
		s = WorkSummary{BaseQty: p.EntryBaseQty, Chunks: p.EntryChunks, SpreadPct: p.EntrySpread(),
			FundingAPRPct: o.Baseline.FundingAPRAtFill}
		rule = p.EntryRule
		if o.Entry != nil {
			rules = o.Entry.Rules
		}
	}
	if rule > 0 && rule <= len(rules) {
		s.Rule, s.RuleText = rule, rules[rule-1].String()
	}
	return &s
}

// RuleWarningDistances are how near its limit a figure of a rule must be for
// the user to be told that the rule is close. A null distance warns of nothing;
// none is set until the user sets one.
type RuleWarningDistances struct {
	// FundingAPRPct is in points of a yearly percentage, for the funding
	// figures: funding_apr and net_apr as they are, funding_8h scaled to a year.
	FundingAPRPct decimal.NullDecimal `json:"funding_apr_pct"`
	// SpreadPct is in points of the spread's percentage.
	SpreadPct decimal.NullDecimal `json:"spread_pct"`
}

// The most a distance can be.
var (
	maxFundingDistance = decimal.NewFromInt(1000)
	maxSpreadDistance  = decimal.NewFromInt(100)
)

// Validate refuses a distance that is not over zero, or is over its most.
func (d RuleWarningDistances) Validate() error {
	if v := d.FundingAPRPct; v.Valid && (!v.Decimal.IsPositive() || v.Decimal.GreaterThan(maxFundingDistance)) {
		return errors.New("the funding distance is over 0 and at most 1000 points of APR")
	}
	if v := d.SpreadPct; v.Valid && (!v.Decimal.IsPositive() || v.Decimal.GreaterThan(maxSpreadDistance)) {
		return errors.New("the spread distance is over 0 and at most 100 points")
	}
	return nil
}

// Any reports whether either distance is set.
func (d RuleWarningDistances) Any() bool { return d.FundingAPRPct.Valid || d.SpreadPct.Valid }

// WorkWatch is what was told of one work order that has not ended, kept so
// that a restart tells nothing again.
type WorkWatch struct {
	WorkOrderID string
	UserID      string
	State       WorkWatchState
}

// WorkWatchState is what is told of one side of an order. An order that goes on
// from its entry to its exit starts again.
type WorkWatchState struct {
	Phase WorkPhase `json:"phase,omitempty"`
	// Rules is by the number of a rule, less one.
	Rules []RuleTold `json:"rules,omitempty"`
	// Blind is a figure that the rules compare and that cannot be read.
	Blind TroubleTold `json:"blind"`
	// Overdue is a stop-loss or max hold that was reached and has not closed.
	Overdue TroubleTold `json:"overdue"`
	Held    HeldTold    `json:"held"`
}

// RuleTold is what was told of one rule being close.
type RuleTold struct {
	// Text is the rule as it was: a changed rule starts again.
	Text string `json:"text"`
	// Told is that this approach was told, or that the rule held, so that
	// nothing is told until it has been away. Times counts the tellings.
	Told     bool       `json:"told,omitempty"`
	Times    int        `json:"times,omitempty"`
	FarSince *time.Time `json:"far_since,omitempty"`
}

// TroubleTold is what was told of something that lasts.
type TroubleTold struct {
	Since *time.Time `json:"since,omitempty"`
	Told  bool       `json:"told,omitempty"`
	Times int        `json:"times,omitempty"`
	// OverSince is since when it has not been so, while it was told.
	OverSince *time.Time `json:"over_since,omitempty"`
}

// HeldTold is what was told of what holds an order.
type HeldTold struct {
	// Reason and Chunks are those of the last telling; Seen is when that hold
	// was last there.
	Reason string     `json:"reason,omitempty"`
	Chunks int        `json:"chunks,omitempty"`
	Seen   *time.Time `json:"seen,omitempty"`
	Times  int        `json:"times,omitempty"`
}
