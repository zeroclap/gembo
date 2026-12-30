// Package rulewatch decides what is news about a work order whose rules have
// not sent (issue #371): that a rule is close, that something other than the
// market holds the order, that a stop-loss or max hold has not closed, and that
// the rules cannot be judged. It only decides what to tell: nothing here sends
// an order or changes one.
//
//   - Close: a rule that does not hold, each condition of which holds or is
//     within the user's distance of its limit. It is told once an approach: the
//     next is news after the rule has held or been told and then been well away
//     (one and a half times the distance) for RearmAfter.
//   - Held: the same hold has lasted StuckAfter and is still there, with a rule
//     that holds. It is told once for a reason and a chunk, and again only after
//     it was gone for RetellAfter.
//   - Overdue: a stop-loss or max hold has been reached for StuckAfter.
//   - Blind: a figure the rules compare has been unknown for BlindAfter.
package rulewatch

import (
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	// StuckAfter is how long a hold, or a reached stop-loss or max hold, lasts
	// before it is told: what clears by itself in a moment is not news.
	StuckAfter = time.Minute
	// HoldCurrent is how lately a hold must have been seen to be still there. An
	// order whose rule holds is asked again well within it.
	HoldCurrent = time.Minute
	// BlindAfter is how long a figure is unknown before it is told.
	BlindAfter = 2 * time.Minute
	// RearmAfter is how long what was told must have been over before the next
	// time is news.
	RearmAfter = 5 * time.Minute
	// RetellAfter is how long a hold must have been gone before the same one is
	// news again.
	RetellAfter = 30 * time.Minute
	// seenEvery spares writes: when a told hold was last seen is kept to this.
	seenEvery = time.Minute
)

// wellAway is how much farther than the distance a rule must be before its next
// approach is news.
var wellAway = decimal.RequireFromString("1.5")

// Hold is what keeps an order from sending: its reason, since when, and when it
// was last there.
type Hold struct {
	Reason, Detail string
	Since, Seen    time.Time
}

// Observation is an order as it was read for one judgement.
type Observation struct {
	Phase domain.WorkPhase
	// Rules are those of the phase the order is in, and Figures what they
	// compare, with the spread at the best prices.
	Rules   []domain.Rule
	Figures domain.Figures
	// Distances are the user's.
	Distances domain.RuleWarningDistances
	Chunks    int
	// Hold is what holds the order, nil when nothing does.
	Hold *Hold
	// Overdue is true while a stop-loss or max hold is reached and the position
	// is still open.
	Overdue bool
	// Blind is true while a figure that decides is unknown.
	Blind bool
}

// Kind is what a Said is about.
type Kind int

// The kinds.
const (
	Close Kind = iota + 1
	Held
	Overdue
	Blind
)

// Said is one thing to tell. Rule is the number, from 1, of a rule that is
// close; Times counts the tellings of the same thing, which makes a key of its
// own for each.
type Said struct {
	Kind  Kind
	Rule  int
	Times int
}

// Step is the state after o was seen at now, and what is to be told. before is
// not changed.
func Step(before domain.WorkWatchState, o Observation, now time.Time) (domain.WorkWatchState, []Said) {
	after := before
	if after.Phase != o.Phase {
		after = domain.WorkWatchState{Phase: o.Phase}
	}
	after.Rules = slices.Clone(after.Rules)
	var said []Said

	if o.Distances.Any() {
		said = closeRules(&after, o, now, said)
	} else {
		// Set again later, a distance warns of what is close then.
		for i := range after.Rules {
			forget(&after.Rules[i], "")
		}
	}

	if lasted(&after.Blind, o.Blind, BlindAfter, now) {
		said = append(said, Said{Kind: Blind, Times: after.Blind.Times})
	}
	if lasted(&after.Overdue, o.Overdue, StuckAfter, now) {
		said = append(said, Said{Kind: Overdue, Times: after.Overdue.Times})
	}
	// A reached stop-loss or max hold says what holds it, so it is not told
	// twice.
	// A hold is told of while a rule still holds: what it keeps back is then
	// still wanted.
	if h := o.Hold; h != nil && !o.Overdue && Stuck(h.Reason) && anyHolds(o) &&
		now.Sub(h.Seen) <= HoldCurrent && now.Sub(h.Since) >= StuckAfter {
		t := &after.Held
		switch {
		case t.Reason != h.Reason || t.Chunks != o.Chunks || t.Seen == nil || now.Sub(*t.Seen) > RetellAfter:
			*t = domain.HeldTold{Reason: h.Reason, Chunks: o.Chunks, Seen: at(now), Times: t.Times + 1}
			said = append(said, Said{Kind: Held, Times: t.Times})
		case now.Sub(*t.Seen) >= seenEvery:
			t.Seen = at(now)
		}
	}
	return after, said
}

// Changed reports whether a state is to be stored.
func Changed(before, after domain.WorkWatchState) bool { return !reflect.DeepEqual(before, after) }

// Stuck reports whether a hold reason is of something that will not pass with
// the market: a switch, a cap, a credential, a venue's limits, a failed close or
// a feed that is not current. A thin book, a price range and an exit rule that
// holds are the market's.
func Stuck(reason string) bool {
	kind, _, _ := strings.Cut(reason, "/")
	switch kind {
	case "order_guard", "credential", "order_limits", "close_failed", "feed_stale":
		return true
	}
	return false
}

// closeRules tells the rules that have come close.
func closeRules(s *domain.WorkWatchState, o Observation, now time.Time, said []Said) []Said {
	// A place that a rule had is kept for its count: a rule that comes there
	// later must not be told under a key that was used.
	for len(s.Rules) < len(o.Rules) {
		s.Rules = append(s.Rules, domain.RuleTold{})
	}
	for i := len(o.Rules); i < len(s.Rules); i++ {
		forget(&s.Rules[i], "")
	}
	for i, r := range o.Rules {
		t := &s.Rules[i]
		if text := r.String(); t.Text != text {
			forget(t, text)
		}
		switch judge(r, o.Figures, o.Distances) {
		case holds:
			t.Told, t.FarSince = true, nil
		case near:
			t.FarSince = nil
			if !t.Told {
				t.Told = true
				t.Times++
				said = append(said, Said{Kind: Close, Rule: i + 1, Times: t.Times})
			}
		case away:
			switch {
			case !t.Told:
				t.FarSince = nil
			case t.FarSince == nil:
				t.FarSince = at(now)
			case now.Sub(*t.FarSince) >= RearmAfter:
				t.Told, t.FarSince = false, nil
			}
		default:
			t.FarSince = nil
		}
	}
	return said
}

// anyHolds reports whether a rule holds at the figures of o.
func anyHolds(o Observation) bool {
	return slices.ContainsFunc(o.Rules, func(r domain.Rule) bool { return judge(r, o.Figures, o.Distances) == holds })
}

// forget drops what was told of the rule in a place, and keeps how often.
func forget(t *domain.RuleTold, text string) { *t = domain.RuleTold{Text: text, Times: t.Times} }

// closeness is where a rule is.
type closeness int

const (
	between closeness = iota // neither near nor well away, or not known
	holds
	near
	away
)

// judge says where a rule is at these figures.
func judge(r domain.Rule, f domain.Figures, d domain.RuleWarningDistances) closeness {
	allMet, allClose, far := true, true, false
	for _, c := range r.Conditions {
		value, _, met := c.Judge(f)
		if met {
			continue
		}
		allMet = false
		if !value.Valid {
			return between
		}
		distance := distanceOf(c.Figure, d)
		short := value.Decimal.Sub(c.Limit).Abs()
		if !distance.Valid || short.GreaterThan(distance.Decimal) {
			allClose = false
		}
		if !distance.Valid || short.GreaterThan(distance.Decimal.Mul(wellAway)) {
			far = true
		}
	}
	switch {
	case len(r.Conditions) == 0:
		return between
	case allMet:
		return holds
	case allClose:
		return near
	case far:
		return away
	}
	return between
}

// distanceOf is the user's distance in the units of a figure, null when none is
// set.
func distanceOf(figure domain.Figure, d domain.RuleWarningDistances) decimal.NullDecimal {
	switch figure {
	case domain.FigureSpread:
		return d.SpreadPct
	case domain.FigureFundingAPR, domain.FigureNetAPR:
		return d.FundingAPRPct
	case domain.FigureFunding8h:
		if !d.FundingAPRPct.Valid {
			return decimal.NullDecimal{}
		}
		return decimal.NewNullDecimal(d.FundingAPRPct.Decimal.Div(domain.FundingAPRPct(decimal.NewFromInt(1))))
	}
	return decimal.NullDecimal{}
}

// lasted notes whether something is so, and reports whether it has now been so
// for after and is to be told.
func lasted(t *domain.TroubleTold, so bool, after time.Duration, now time.Time) bool {
	if so {
		t.OverSince = nil
		switch {
		case t.Since == nil:
			t.Since = at(now)
		case !t.Told && now.Sub(*t.Since) >= after:
			t.Told = true
			t.Times++
			return true
		}
		return false
	}
	switch {
	case !t.Told:
		t.Since = nil
	case t.OverSince == nil:
		t.OverSince = at(now)
	case now.Sub(*t.OverSince) >= RearmAfter:
		t.Since, t.OverSince, t.Told = nil, nil, false
	}
	return false
}

// at is now as a state keeps it.
func at(now time.Time) *time.Time {
	t := now.UTC().Truncate(time.Microsecond)
	return &t
}
