package rulewatch

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var d = decimal.RequireFromString

func rule(figure domain.Figure, op domain.RuleOp, limit string) domain.Rule {
	return domain.Rule{Conditions: []domain.Condition{{Figure: figure, Op: op, Limit: d(limit)}}}
}

func distances(funding, spread string) domain.RuleWarningDistances {
	of := func(s string) decimal.NullDecimal {
		if s == "" {
			return decimal.NullDecimal{}
		}
		return decimal.NewNullDecimal(d(s))
	}
	return domain.RuleWarningDistances{FundingAPRPct: of(funding), SpreadPct: of(spread)}
}

// order is one judgement after another of an order, with a clock that moves.
type order struct {
	t     *testing.T
	state domain.WorkWatchState
	o     Observation
	now   time.Time
}

// newOrder waits to enter while the spread is over 0.5, warned within 0.1.
func newOrder(t *testing.T) *order {
	return &order{t: t, now: time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC), o: Observation{
		Phase: domain.WorkEntry, Rules: []domain.Rule{rule(domain.FigureSpread, domain.OpAbove, "0.5")},
		Distances: distances("5", "0.1"),
	}}
}

// spread judges the order with the spread at s, after wait, and returns what is
// said.
func (o *order) spread(s string, wait time.Duration) []Said {
	o.o.Figures = domain.Figures{domain.FigureSpread: domain.Known(d(s))}
	return o.step(wait)
}

func (o *order) step(wait time.Duration) []Said {
	o.now = o.now.Add(wait)
	before := o.state
	var said []Said
	o.state, said = Step(before, o.o, o.now)
	if len(said) > 0 && !Changed(before, o.state) {
		o.t.Error("told without a change of state")
	}
	return said
}

func (o *order) want(said []Said, want ...Said) {
	o.t.Helper()
	if !slices.Equal(said, want) {
		o.t.Errorf("said %+v, want %+v", said, want)
	}
}

func TestARuleIsCloseOnceAnApproach(t *testing.T) {
	o := newOrder(t)
	o.want(o.spread("0.2", 0))                               // far
	o.want(o.spread("0.39", time.Second))                    // just over the distance
	o.want(o.spread("0.4", time.Second), Said{Close, 1, 1})  // within it
	o.want(o.spread("0.45", time.Second))                    // told
	o.want(o.spread("0.3", time.Second))                     // away, but not for long
	o.want(o.spread("0.45", time.Minute))                    // back: the same approach
	o.want(o.spread("0.34", time.Second))                    // just over one and a half distances
	o.want(o.spread("0.34", RearmAfter-time.Second))         //
	o.want(o.spread("0.34", time.Second))                    // armed again
	o.want(o.spread("0.45", time.Second), Said{Close, 1, 2}) // the next approach
}

// Between the distance and one and a half of it nothing is counted as away.
func TestARuleHoveringIsNotToldAgain(t *testing.T) {
	o := newOrder(t)
	o.want(o.spread("0.45", 0), Said{Close, 1, 1})
	for range 20 {
		o.want(o.spread("0.37", time.Minute))
		o.want(o.spread("0.42", time.Minute))
	}
}

// A rule that held has arrived: moving a little off it is not coming close.
func TestARuleThatHeldIsNotClose(t *testing.T) {
	o := newOrder(t)
	o.want(o.spread("0.6", 0))
	o.want(o.spread("0.45", time.Second))
	o.want(o.spread("0.2", time.Second))
	o.want(o.spread("0.2", RearmAfter))
	o.want(o.spread("0.45", time.Second), Said{Close, 1, 1})
}

func TestEveryConditionMustBeNearOrHold(t *testing.T) {
	both := domain.Rule{Conditions: []domain.Condition{
		{Figure: domain.FigureSpread, Op: domain.OpAbove, Limit: d("0.5")},
		{Figure: domain.FigureFundingAPR, Op: domain.OpAtLeast, Limit: d("20")},
	}}
	for _, tt := range []struct {
		name, spread, funding string
		close                 bool
	}{
		{"both near", "0.45", "17", true},
		{"one holds, one near", "0.6", "17", true},
		{"one far", "0.45", "10", false},
		{"both hold", "0.6", "25", false},
		{"one unknown", "0.45", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := newOrder(t)
			o.o.Rules = []domain.Rule{both}
			funding := domain.Unknown("funding_stale")
			if tt.funding != "" {
				funding = domain.Known(d(tt.funding))
			}
			o.o.Figures = domain.Figures{domain.FigureSpread: domain.Known(d(tt.spread)), domain.FigureFundingAPR: funding}
			if said := o.step(0); (len(said) > 0) != tt.close {
				t.Errorf("said %+v", said)
			}
		})
	}
}

// The funding distance is in points of APR, also for a rule per 8 hours.
func TestTheFundingDistanceIsScaledPerEightHours(t *testing.T) {
	for value, close := range map[string]bool{"0.0096": true, "0.005": false} {
		o := newOrder(t)
		o.o.Distances = distances("5", "")
		// 5 points a year are 5/1095 = 0.00456 per 8 hours.
		o.o.Rules = []domain.Rule{rule(domain.FigureFunding8h, domain.OpAbove, "0.0136")}
		o.o.Figures = domain.Figures{domain.FigureFunding8h: domain.Known(d(value))}
		if said := o.step(0); (len(said) > 0) != close {
			t.Errorf("at %s: said %+v", value, said)
		}
	}
}

func TestNoDistanceNoCloseWarning(t *testing.T) {
	o := newOrder(t)
	o.o.Distances = distances("", "")
	o.want(o.spread("0.49", 0))
	if o.state.Rules != nil {
		t.Errorf("kept %+v", o.state.Rules)
	}
	// A funding distance says nothing of a spread rule.
	o.o.Distances = distances("5", "")
	o.want(o.spread("0.49", time.Second))
	// Set later, a rule that is close then is told.
	o.o.Distances = distances("5", "0.1")
	o.want(o.spread("0.49", time.Second), Said{Close, 1, 1})
}

// What is forgotten keeps its count, so that no key is used twice: the inbox
// would drop the second telling.
func TestNoKeyIsUsedTwice(t *testing.T) {
	two := []domain.Rule{rule(domain.FigureSpread, domain.OpAbove, "1"), rule(domain.FigureSpread, domain.OpAbove, "0.5")}
	o := newOrder(t)
	o.o.Rules = two
	o.want(o.spread("0.45", 0), Said{Close, 2, 1})
	// The second rule is taken away and put back.
	o.o.Rules = two[:1]
	o.want(o.spread("0.45", time.Second))
	o.o.Rules = two
	o.want(o.spread("0.45", time.Second), Said{Close, 2, 2})
	// The distances are taken away and set again.
	o.o.Distances = distances("", "")
	o.want(o.spread("0.45", time.Second))
	o.o.Distances = distances("5", "0.1")
	o.want(o.spread("0.45", time.Second), Said{Close, 2, 3})
}

// Changed rules start again, with keys of their own.
func TestAChangedRuleStartsAgain(t *testing.T) {
	o := newOrder(t)
	o.want(o.spread("0.45", 0), Said{Close, 1, 1})
	o.o.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAbove, "0.48"),
		rule(domain.FigureSpread, domain.OpAbove, "1")}
	o.want(o.spread("0.45", time.Second), Said{Close, 1, 2})
}

func TestTheExitStartsAgain(t *testing.T) {
	o := newOrder(t)
	o.want(o.spread("0.45", 0), Said{Close, 1, 1})
	o.o.Phase, o.o.Rules = domain.WorkExit, []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.4")}
	o.want(o.spread("0.45", time.Second), Said{Close, 1, 1})
}

func held(reason string, since, seen time.Time) *Hold {
	return &Hold{Reason: reason, Since: since, Seen: seen}
}

func TestAHoldIsToldWhenItLasts(t *testing.T) {
	o := newOrder(t)
	since := o.now
	o.o.Hold = held("order_guard/kill_switch", since, o.now)
	o.want(o.spread("0.6", 0))
	o.o.Hold.Seen = o.now.Add(30 * time.Second)
	o.want(o.spread("0.6", 30*time.Second))
	o.o.Hold.Seen = o.now.Add(30 * time.Second)
	o.want(o.spread("0.6", 30*time.Second), Said{Held, 0, 1})
	for range 90 {
		o.o.Hold.Seen = o.now.Add(time.Minute)
		o.want(o.spread("0.6", time.Minute))
	}
	// Another reason is news, and so is the same one after a chunk.
	o.o.Hold.Reason = "order_guard/max_leg_notional_usd"
	o.o.Hold.Seen = o.now.Add(time.Second)
	o.want(o.spread("0.6", time.Second), Said{Held, 0, 2})
	o.o.Chunks, o.o.Hold.Seen = 1, o.now.Add(time.Second)
	o.want(o.spread("0.6", time.Second), Said{Held, 0, 3})
}

func TestAHoldThatIsGoneIsNewsOnlyAfterAWhile(t *testing.T) {
	o := newOrder(t)
	hold := func(since time.Duration) {
		o.o.Hold = held("feed_stale", o.now.Add(-since), o.now)
	}
	hold(2 * time.Minute)
	o.want(o.spread("0.6", 0), Said{Held, 0, 1})
	// The rule stops holding, so the hold is no longer seen.
	o.want(o.spread("0.2", 10*time.Minute))
	o.now = o.now.Add(10 * time.Minute)
	hold(2 * time.Minute)
	o.want(o.spread("0.6", 0))
	o.now = o.now.Add(RetellAfter + 2*time.Minute)
	hold(2 * time.Minute)
	o.want(o.spread("0.6", 0), Said{Held, 0, 2})
}

func TestWhatIsNotStuck(t *testing.T) {
	for _, reason := range []string{"depth", "price", "exit_rule_met", "not_met_at_size", "spread/target_reached", ""} {
		o := newOrder(t)
		o.o.Hold = held(reason, o.now.Add(-time.Hour), o.now)
		o.want(o.spread("0.6", 0))
	}
	for _, reason := range []string{"order_guard", "order_guard/path_off", "credential", "credential/long",
		"order_limits", "close_failed", "feed_stale"} {
		if !Stuck(reason) {
			t.Errorf("%s is not stuck", reason)
		}
	}
	// A hold that was not seen lately is not there.
	o := newOrder(t)
	o.o.Hold = held("feed_stale", o.now.Add(-time.Hour), o.now.Add(-HoldCurrent-time.Second))
	o.want(o.spread("0.6", 0))
	// Nor is one told of once its rule no longer holds.
	o.o.Hold = held("feed_stale", o.now.Add(-time.Hour), o.now)
	o.want(o.spread("0.4", time.Second))
}

func TestAReachedStopLossIsToldOnceAndSaysWhatHoldsIt(t *testing.T) {
	o := newOrder(t)
	o.o.Overdue = true
	o.o.Hold = held("order_guard/path_off", o.now.Add(-time.Hour), o.now)
	o.want(o.spread("0.6", 0))
	o.o.Hold.Seen = o.now.Add(StuckAfter)
	o.want(o.spread("0.6", StuckAfter), Said{Overdue, 0, 1})
	o.o.Hold.Seen = o.now.Add(time.Minute)
	o.want(o.spread("0.6", time.Minute))
	// Gone and back within RearmAfter is the same.
	o.o.Overdue, o.o.Hold = false, nil
	o.want(o.spread("0.6", time.Minute))
	o.o.Overdue = true
	o.want(o.spread("0.6", time.Minute))
	o.o.Overdue = false
	o.want(o.spread("0.6", time.Second))
	o.want(o.spread("0.6", RearmAfter))
	o.o.Overdue = true
	o.want(o.spread("0.6", time.Second))
	o.want(o.spread("0.6", StuckAfter), Said{Overdue, 0, 2})
}

func TestAnUnknownFigureIsToldWhenItLasts(t *testing.T) {
	o := newOrder(t)
	o.o.Blind = true
	o.want(o.spread("0.2", 0))
	o.want(o.spread("0.2", BlindAfter-time.Second))
	o.want(o.spread("0.2", time.Second), Said{Blind, 0, 1})
	o.want(o.spread("0.2", time.Hour))
	o.o.Blind = false
	o.want(o.spread("0.2", time.Second))
	o.want(o.spread("0.2", RearmAfter))
	o.o.Blind = true
	o.want(o.spread("0.2", time.Second))
	o.want(o.spread("0.2", BlindAfter), Said{Blind, 0, 2})

	// Unknown now and then, never for long, is not told.
	o = newOrder(t)
	for range 10 {
		o.o.Blind = true
		o.want(o.spread("0.2", time.Minute))
		o.o.Blind = false
		o.want(o.spread("0.2", time.Minute))
	}
}

// A state that nothing changes is not written again.
func TestAQuietOrderWritesNothing(t *testing.T) {
	o := newOrder(t)
	o.spread("0.2", 0)
	before := o.state
	o.spread("0.2", time.Hour)
	if Changed(before, o.state) {
		t.Errorf("changed: %+v", o.state)
	}
}
