package domain

import (
	"errors"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
)

// Rules of an entry or exit order (issue #362). A rule is conditions that must
// all hold; of several rules any one is enough. A condition compares one figure
// with a number. The figures share their formulas with the opportunities
// (FundingFigures, SpreadInOf, ExitSpreadOf), so that a rule and the list an
// operator reads cannot disagree.

// Figure is what a condition compares.
type Figure string

// The figures. A percentage each; the unit is in the name.
const (
	// FigureFundingAPR is the short leg's funding rate less the long leg's, as a
	// yearly percentage. It is of the direction held, and goes below zero when
	// the position pays.
	FigureFundingAPR Figure = "funding_apr"
	// FigureFunding8h is the same difference as a percentage per 8 hours.
	FigureFunding8h Figure = "funding_8h"
	// FigureSpread is how far the short venue's price is above the long venue's,
	// in percent, at the prices a chunk would trade at: entry prices going in,
	// exit prices coming out.
	FigureSpread Figure = "spread"
	// FigureNetAPR is FigureFundingAPR less the round-trip fees, as the
	// opportunities have it. Only an entry has it.
	FigureNetAPR Figure = "net_apr"
)

// Figures are what a rule can compare.
var allFigures = []Figure{FigureFundingAPR, FigureFunding8h, FigureSpread, FigureNetAPR}

// RuleOp is how a condition compares.
type RuleOp string

// The comparisons.
const (
	OpAbove   RuleOp = ">"
	OpAtLeast RuleOp = ">="
	OpBelow   RuleOp = "<"
	OpAtMost  RuleOp = "<="
)

// Above reports whether the figure is to be above the limit.
func (o RuleOp) Above() bool { return o == OpAbove || o == OpAtLeast }

// Holds reports whether value compares with limit as o says.
func (o RuleOp) Holds(value, limit decimal.Decimal) bool {
	switch o {
	case OpAbove:
		return value.GreaterThan(limit)
	case OpAtLeast:
		return value.GreaterThanOrEqual(limit)
	case OpBelow:
		return value.LessThan(limit)
	case OpAtMost:
		return value.LessThanOrEqual(limit)
	}
	return false
}

// Condition is one comparison of a rule.
type Condition struct {
	Figure Figure          `json:"figure"`
	Op     RuleOp          `json:"op"`
	Limit  decimal.Decimal `json:"limit"`
}

// String is the condition as an operator writes it.
func (c Condition) String() string {
	return fmt.Sprintf("%s %s %s", c.Figure, c.Op, c.Limit)
}

// Rule is conditions that must all hold.
type Rule struct {
	Conditions []Condition `json:"conditions"`
	// AllAtOnce, of an exit rule, closes all that is left in one order on each
	// leg when it holds, and not a chunk at a time.
	AllAtOnce bool `json:"all_at_once,omitempty"`
}

// String is the rule as an operator writes it.
func (r Rule) String() string {
	parts := make([]string, len(r.Conditions))
	for i, c := range r.Conditions {
		parts[i] = c.String()
	}
	return strings.Join(parts, " and ")
}

// FigureValue is one figure as it was read: the value, or why there is none.
type FigureValue struct {
	Value   decimal.NullDecimal
	Unknown string
}

// Known is a figure with a value.
func Known(v decimal.Decimal) FigureValue { return FigureValue{Value: decimal.NewNullDecimal(v)} }

// Unknown is a figure with none, and why.
func Unknown(why string) FigureValue { return FigureValue{Unknown: why} }

// Figures are what was read for one judgement of rules.
type Figures map[Figure]FigureValue

// Judge says what a condition reads in f and whether it holds. A figure that is
// not known never satisfies a condition.
func (c Condition) Judge(f Figures) (value decimal.NullDecimal, unknown string, met bool) {
	v, ok := f[c.Figure]
	switch {
	case !ok:
		return decimal.NullDecimal{}, "not_read", false
	case !v.Value.Valid:
		return decimal.NullDecimal{}, v.Unknown, false
	}
	return v.Value, "", c.Op.Holds(v.Value.Decimal, c.Limit)
}

// Met reports whether every condition of the rule holds. A rule with none never
// does.
func (r Rule) Met(f Figures) bool {
	for _, c := range r.Conditions {
		if _, _, met := c.Judge(f); !met {
			return false
		}
	}
	return len(r.Conditions) > 0
}

// FirstMet is the index of the first rule that holds, or -1.
func FirstMet(rules []Rule, f Figures) int {
	for i, r := range rules {
		if r.Met(f) {
			return i
		}
	}
	return -1
}

var (
	hoursPer8      = decimal.NewFromInt(8)
	eightHourYear  = decimal.NewFromInt(3 * 365)
	percentOfRatio = decimal.NewFromInt(100)
)

// Funding8hPct is what a position pays its holder each 8 hours, in percent: the
// short leg's rate less the long leg's, each scaled from its interval. It is
// false when an interval is not known, which cannot be scaled.
func Funding8hPct(long, short FundingRate) (decimal.Decimal, bool) {
	if long.IntervalHours <= 0 || short.IntervalHours <= 0 {
		return decimal.Zero, false
	}
	per8h := func(f FundingRate) decimal.Decimal {
		return f.Rate.Mul(hoursPer8).Div(decimal.NewFromInt(int64(f.IntervalHours)))
	}
	return per8h(short).Sub(per8h(long)).Mul(percentOfRatio), true
}

// FundingAPRPct is Funding8hPct as a yearly percentage.
func FundingAPRPct(per8h decimal.Decimal) decimal.Decimal { return per8h.Mul(eightHourYear) }

// RoundTripFeesPct is what opening and closing a pair costs in taker fees, in
// percent, from each market's ratio. A market that states no fee has an unknown
// one, not a free one.
func RoundTripFeesPct(long, short Market) (decimal.Decimal, bool) {
	for _, m := range []Market{long, short} {
		if m.TakerFee.IsZero() && m.MakerFee.IsZero() {
			return decimal.Zero, false
		}
	}
	return long.TakerFee.Add(short.TakerFee).Mul(percentOfRatio).Mul(decimal.NewFromInt(2)), true
}

// SpreadInOf is the spread that a pair is opened at: what the short leg sells at
// less what the long leg buys at, over their midpoint, in percent. It is the
// formula of an opportunity's entry spread; the exit's is ExitSpreadOf. It is
// null when the midpoint is not positive.
func SpreadInOf(longBuy, shortSell decimal.Decimal) decimal.NullDecimal {
	mid := shortSell.Add(longBuy).Div(exitTwo)
	if !mid.IsPositive() {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(shortSell.Sub(longBuy).Div(mid).Mul(exitHundred))
}

// MaxRules and MaxConditions bound what one order states.
const (
	MaxRules      = 5
	MaxConditions = 4
)

// ValidateRules refuses rules that no order can be run by: none, too many, a
// figure or comparison that is not one, or a rule that can never hold. exit
// says they are exit rules, which have no net_apr, and only they can close all
// at once.
func ValidateRules(rules []Rule, exit bool) error {
	if len(rules) == 0 {
		return errors.New("no rule is stated")
	}
	if len(rules) > MaxRules {
		return fmt.Errorf("more than %d rules", MaxRules)
	}
	for i, r := range rules {
		if len(r.Conditions) == 0 {
			return fmt.Errorf("rule %d has no condition", i+1)
		}
		if len(r.Conditions) > MaxConditions {
			return fmt.Errorf("rule %d has more than %d conditions", i+1, MaxConditions)
		}
		if r.AllAtOnce && !exit {
			return fmt.Errorf("rule %d: only an exit rule can close all at once", i+1)
		}
		for _, c := range r.Conditions {
			if !validFigure(c.Figure) {
				return fmt.Errorf("rule %d: %q is not a figure (%s)", i+1, c.Figure, figureNames(exit))
			}
			if exit && c.Figure == FigureNetAPR {
				return fmt.Errorf("rule %d: net_apr is what an entry earns after fees; an exit rule uses %s", i+1, figureNames(true))
			}
			switch c.Op {
			case OpAbove, OpAtLeast, OpBelow, OpAtMost:
			default:
				return fmt.Errorf("rule %d: %q is not a comparison (>, >=, <, <=)", i+1, c.Op)
			}
		}
		if bounds := boundsOf(r); bounds.funding.empty() || bounds.spread.empty() {
			return fmt.Errorf("rule %d (%s) can never hold", i+1, r)
		}
	}
	return nil
}

func validFigure(f Figure) bool {
	for _, known := range allFigures {
		if f == known {
			return true
		}
	}
	return false
}

func figureNames(exit bool) string {
	names := []string{string(FigureFundingAPR), string(FigureFunding8h), string(FigureSpread)}
	if !exit {
		names = append(names, string(FigureNetAPR))
	}
	return strings.Join(names, ", ")
}

// CheckRulesAgainstEachOther refuses an entry and exit that would do both at the
// same figures, and a stop-loss that an entry rule requires the market to have
// reached already. stopLoss is zero when there is none.
//
// An exit rule that looks at a figure the entry rule leaves free is not
// refused: at the time, no chunk is sent while an exit rule holds.
func CheckRulesAgainstEachOther(entry, exit []Rule, stopLoss decimal.Decimal) error {
	for i, in := range entry {
		e := boundsOf(in)
		if !stopLoss.IsZero() && e.spread.low != nil && e.spread.low.value.GreaterThanOrEqual(stopLoss) {
			return fmt.Errorf("entry rule %d (%s) asks for a spread at or past the stop-loss of %s%%", i+1, in, stopLoss)
		}
		for j, out := range exit {
			x := boundsOf(out)
			if (x.hasFunding && !e.hasFunding) || (x.hasSpread && !e.hasSpread) {
				continue
			}
			// The funding is the same figure going in and coming out. The spread
			// coming out is never below the one going in at the same quotes, so
			// both can hold when some exit spread is at or above some entry one.
			if !e.funding.and(x.funding).empty() && !(x.spread.highBelow(e.spread.low)) {
				return fmt.Errorf("entry rule %d (%s) and exit rule %d (%s) can both hold at the same figures", i+1, in, j+1, out)
			}
		}
	}
	return nil
}

// bound is one end of an interval.
type bound struct {
	value  decimal.Decimal
	strict bool
}

// interval is where a figure may be; a nil end is unbounded.
type interval struct{ low, high *bound }

func (i interval) empty() bool {
	if i.low == nil || i.high == nil {
		return false
	}
	if c := i.low.value.Cmp(i.high.value); c != 0 {
		return c > 0
	}
	return i.low.strict || i.high.strict
}

// highBelow reports whether everything in i is below everything from low up.
func (i interval) highBelow(low *bound) bool {
	if i.high == nil || low == nil {
		return false
	}
	if c := i.high.value.Cmp(low.value); c != 0 {
		return c < 0
	}
	return i.high.strict || low.strict
}

func (i interval) and(o interval) interval {
	if o.low != nil {
		i = i.above(*o.low)
	}
	if o.high != nil {
		i = i.below(*o.high)
	}
	return i
}

func (i interval) above(b bound) interval {
	if i.low == nil || b.value.GreaterThan(i.low.value) || (b.value.Equal(i.low.value) && b.strict) {
		i.low = &b
	}
	return i
}

func (i interval) below(b bound) interval {
	if i.high == nil || b.value.LessThan(i.high.value) || (b.value.Equal(i.high.value) && b.strict) {
		i.high = &b
	}
	return i
}

// ruleBounds are where a rule's figures may be, the funding ones as a yearly
// percentage. net_apr above a limit puts the funding above it too, fees being
// never negative; below one it says nothing of the funding.
type ruleBounds struct {
	funding, spread       interval
	hasFunding, hasSpread bool
}

func boundsOf(r Rule) ruleBounds {
	var out ruleBounds
	for _, c := range r.Conditions {
		limit, target := c.Limit, &out.funding
		switch c.Figure {
		case FigureSpread:
			target, out.hasSpread = &out.spread, true
		case FigureFunding8h:
			limit, out.hasFunding = FundingAPRPct(limit), true
		case FigureNetAPR:
			out.hasFunding = true
			if !c.Op.Above() {
				continue
			}
		default:
			out.hasFunding = true
		}
		b := bound{value: limit, strict: c.Op == OpAbove || c.Op == OpBelow}
		if c.Op.Above() {
			*target = target.above(b)
		} else {
			*target = target.below(b)
		}
	}
	return out
}
