// Package e2eprivate is the private end-to-end run (issue #74): the whole path
// an operator uses, on the CI test accounts, with real orders.
//
// It starts Redis, Postgres, both collectors, the API, the worker and the
// position-manager under the ci profile, picks the cheapest markets that pass
// the owner's rules, and then opens, watches and closes positions with the gembo
// CLI, reading what it prints as a script would (issue #119; see Gembo, and API
// for what the CLI cannot do). It checks that against what each venue says, and
// it ends with every account flat, also when a step failed or the run's own
// deadline came.
//
// What it spends is what the order guard's ci caps allow and what its
// orders cost in fees: the run adds no limit of its own and keeps no account of
// money (issue #73, owner decisions of 2026-12-05).
package e2eprivate

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/ciaccounts"
)

// Suites. A suite is a set of steps that a run can be narrowed to.
const (
	// SuiteOpenClose opens and closes one funding and one spread position per
	// pair, and checks what each venue and each ledger say.
	SuiteOpenClose = "open_close"
	// SuiteArmed tests armed entry: a deal that waits, and one that
	// position-manager opens by itself (issue #216).
	SuiteArmed = "armed"
	// SuiteRules tests entry and exit by funding and spread rules (issue #362).
	SuiteRules = "rules"
	// SuiteAutoPaths tests the paths that send orders on their own: the
	// reactor closing the other leg, and the spread monitor.
	SuiteAutoPaths = "auto_paths"
	// SuiteTopUp tests automatic margin top-up (issue #377).
	SuiteTopUp = "topup"
	// SuiteMarginClose tests closing a pair before a leg is liquidated (issue
	// #379).
	SuiteMarginClose = "margin_close"
	// SuiteNegative tests what must be refused: an order over a cap, an open
	// under the kill switch, and any order in dry_run.
	SuiteNegative = "negative"
	// SuiteFunding holds a funding position through a settlement.
	SuiteFunding = "funding"
)

// AllSuites is every suite, in the order a run takes them. Funding is last: it
// waits for a settlement, which the others do not.
var AllSuites = []string{
	SuiteOpenClose, SuiteArmed, SuiteRules, SuiteAutoPaths, SuiteTopUp, SuiteMarginClose, SuiteNegative,
	SuiteFunding,
}

// onRequestSuites are run only when they are named. topup adds margin, which a
// run must have free beside the reserve, and with it the other suites a run can
// take longer than the private CI job's default limit of an hour allows.
// margin_close closes positions by a path that has not run on a venue yet.
var onRequestSuites = []string{SuiteTopUp, SuiteMarginClose}

// DefaultSuites is what "all" runs: every suite but those on request.
func DefaultSuites() []string {
	return slices.DeleteFunc(slices.Clone(AllSuites), func(s string) bool { return slices.Contains(onRequestSuites, s) })
}

// Pairs says which pairs of venues the two-venue suites cover.
type Pairs string

const (
	// PairsAll is every pair of the run's venues.
	PairsAll Pairs = "all"
	// PairsCover is two pairs that together trade every venue.
	PairsCover Pairs = "cover"
	// PairsOne is the cheapest pair.
	PairsOne Pairs = "one"
)

// Spec is what to run. Parse the flags with ParseSpec or fill it and Validate.
type Spec struct {
	// Suites is what to run, in AllSuites order.
	Suites []string
	// SuitesNamed is that the suites were named by flag. A named suite must
	// run: one that could not is a failure, not a skip.
	SuitesNamed bool
	Pairs       Pairs
	// Symbol restricts the selection to one market, to repeat a run. It must
	// still pass the rules.
	Symbol string
	// CloseLeftovers closes any position found open at the start and goes on.
	// Without it a leftover fails the run and nothing is closed.
	CloseLeftovers bool

	// Venues are the venues of the run, in ciaccounts.Venues order.
	Venues []string

	// Deadline bounds the suites; zero takes EffectiveDeadline. The cleanup runs
	// after it, so it has to be well inside the time the job is given.
	Deadline time.Duration
	// MinFreeUSD is the free balance each venue's derivatives wallet needs.
	MinFreeUSD int
	Rules      Rules

	// Timeouts of the waits. Zero takes the defaults.
	Timing Timing
}

// Timing is how long each wait may take.
type Timing struct {
	Open       time.Duration // a position to become open
	Close      time.Duration // a position to become closed
	Refusal    time.Duration // a refused open to show as failed
	Ledger     time.Duration // the venue's ledger to be read and compared
	Auto       time.Duration // an automatic path to act
	TargetWait time.Duration // a spread target to be met, before the max hold closes it
	Poll       time.Duration // between reads
	Listening  time.Duration // position-manager to take requests after a restart
	Snapshot   time.Duration // position-manager to record both balances after a close
	// FundingLead is how long before a settlement the funding suite opens.
	FundingLead time.Duration
	// FundingMax is how far ahead a settlement may be for a default run to wait
	// for it; a run named for funding waits FundingWait.
	FundingMax  time.Duration
	FundingWait time.Duration
}

// DefaultTiming are the waits of a run.
func DefaultTiming() Timing {
	return Timing{
		Open:        2 * time.Minute,
		Close:       2 * time.Minute,
		Refusal:     time.Minute,
		Ledger:      8 * time.Minute,
		Auto:        2 * time.Minute,
		TargetWait:  2 * time.Minute,
		Poll:        2 * time.Second,
		Listening:   time.Minute,
		Snapshot:    15 * time.Second,
		FundingLead: time.Minute,
		FundingMax:  5 * time.Minute,
		FundingWait: 10 * time.Minute,
	}
}

func (t Timing) withDefaults() Timing {
	d := DefaultTiming()
	pick := func(v *time.Duration, def time.Duration) {
		if *v <= 0 {
			*v = def
		}
	}
	pick(&t.Open, d.Open)
	pick(&t.Close, d.Close)
	pick(&t.Refusal, d.Refusal)
	pick(&t.Ledger, d.Ledger)
	pick(&t.Auto, d.Auto)
	pick(&t.TargetWait, d.TargetWait)
	pick(&t.Poll, d.Poll)
	pick(&t.Listening, d.Listening)
	pick(&t.Snapshot, d.Snapshot)
	pick(&t.FundingLead, d.FundingLead)
	pick(&t.FundingMax, d.FundingMax)
	pick(&t.FundingWait, d.FundingWait)
	return t
}

// onRequest are the venues a run takes only when they are named: Hyperliquid
// (issue #246) and WhiteBIT (issue #337). With either a run covers ten pairs or
// more, which can take longer than the private CI job's default limit of an hour
// allows.
var onRequest = []string{"hyperliquid", "whitebit"}

// DefaultVenues are the test accounts' venues but those on request.
func DefaultVenues() []string {
	return slices.DeleteFunc(slices.Clone(ciaccounts.Venues), func(v string) bool { return slices.Contains(onRequest, v) })
}

// DefaultSpec is a run with the defaults: every suite but those on request,
// every pair, no leftovers closed.
func DefaultSpec() Spec {
	return Spec{
		Suites:     DefaultSuites(),
		Pairs:      PairsAll,
		Venues:     DefaultVenues(),
		MinFreeUSD: 10,
		Rules:      DefaultRules(),
		Timing:     DefaultTiming(),
	}
}

// ParseSuites reads the -suites flag: names separated by commas, or "all", which
// leaves out the suites on request.
func ParseSuites(list string) ([]string, error) {
	list = strings.TrimSpace(list)
	if list == "" || list == "all" {
		return DefaultSuites(), nil
	}
	var out []string
	for _, name := range strings.Split(list, ",") {
		name = strings.TrimSpace(name)
		if !slices.Contains(AllSuites, name) {
			return nil, fmt.Errorf("unknown suite %q: want one of %s, or all", name, strings.Join(AllSuites, ", "))
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	// A default order, so that a run does not depend on how the flag was typed.
	slices.SortFunc(out, func(a, b string) int { return slices.Index(AllSuites, a) - slices.Index(AllSuites, b) })
	return out, nil
}

// ParsePairs reads the -pairs flag.
func ParsePairs(s string) (Pairs, error) {
	switch p := Pairs(strings.TrimSpace(s)); p {
	case "":
		return PairsAll, nil
	case PairsAll, PairsCover, PairsOne:
		return p, nil
	}
	return "", fmt.Errorf("-pairs must be all, cover or one, not %q", s)
}

// Validate refuses a spec that cannot be carried out.
func (s Spec) Validate() error {
	if len(s.Suites) == 0 {
		return errors.New("no suite to run")
	}
	for _, name := range s.Suites {
		if !slices.Contains(AllSuites, name) {
			return fmt.Errorf("unknown suite %q", name)
		}
	}
	if len(s.Venues) < 2 {
		return errors.New("a pair needs two venues")
	}
	for _, v := range s.Venues {
		if !ciaccounts.Known(v) {
			return fmt.Errorf("venue %q has no test account", v)
		}
	}
	if s.Deadline < 0 {
		return errors.New("the deadline must not be negative")
	}
	if s.MinFreeUSD < 0 {
		return errors.New("the minimum balance must not be negative")
	}
	switch s.Pairs {
	case PairsAll, PairsCover, PairsOne:
	default:
		return fmt.Errorf("-pairs must be all, cover or one, not %q", s.Pairs)
	}
	return nil
}

// rulesBudget, topUpBudget and marginCloseBudget are what the rules, topup and
// margin_close suites add to a run's deadline.
const (
	rulesBudget       = 6 * time.Minute
	topUpBudget       = 8 * time.Minute
	marginCloseBudget = 4 * time.Minute
)

// EffectiveDeadline is how long the suites may take. The default allows for the
// stores to fill, every cycle, and the ledgers to be read, and, when funding is
// in the run, for the wait for a settlement. Twenty minutes hold the cycles of
// three pairs; each pair over that which open_close trades adds two.
func (s Spec) EffectiveDeadline() time.Duration {
	if s.Deadline > 0 {
		return s.Deadline
	}
	t := s.Timing.withDefaults()
	d := 20 * time.Minute
	if extra := len(s.AllPairs()) - 3; extra > 0 && s.Pairs == PairsAll && s.has(SuiteOpenClose) {
		d += time.Duration(extra) * 2 * time.Minute
	}
	if s.has(SuiteRules) {
		// Its scenarios wait out an expiry and a max hold, one after another.
		d += rulesBudget
	}
	if s.has(SuiteTopUp) && len(s.Suites) > 1 {
		d += topUpBudget
	}
	if s.has(SuiteMarginClose) && len(s.Suites) > 1 {
		d += marginCloseBudget
	}
	if s.has(SuiteFunding) {
		wait := t.FundingMax
		if s.SuitesNamed {
			wait = t.FundingWait
		}
		d += wait + t.Ledger
	}
	return d
}

func (s Spec) has(suite string) bool { return slices.Contains(s.Suites, suite) }

// AllPairs lists every pair of the run's venues.
func (s Spec) AllPairs() []Pair {
	var out []Pair
	for i := range s.Venues {
		for j := i + 1; j < len(s.Venues); j++ {
			out = append(out, Pair{s.Venues[i], s.Venues[j]})
		}
	}
	return out
}

// ChoosePairs picks the pairs a mode covers, from the estimated cost of each
// pair's cheapest market. A pair with no market is absent from cost and is never
// chosen.
//
//   - all: every pair that has one, cheapest first.
//   - cover: the two cheapest pairs that together trade every venue.
//   - one: the cheapest pair.
//
// ok is false when the mode cannot be met, for example when no two pairs with a
// market cover the venues.
func (s Spec) ChoosePairs(cost map[Pair]decimal.Decimal) (chosen []Pair, ok bool) {
	var have []Pair
	for _, p := range s.AllPairs() {
		if _, found := cost[p]; found {
			have = append(have, p)
		}
	}
	slices.SortStableFunc(have, func(a, b Pair) int { return cost[a].Cmp(cost[b]) })
	switch s.Pairs {
	case PairsOne:
		if len(have) == 0 {
			return nil, false
		}
		return have[:1], true
	case PairsCover:
		for i := range have {
			for j := i + 1; j < len(have); j++ {
				if covers(s.Venues, have[i], have[j]) {
					return []Pair{have[i], have[j]}, true
				}
			}
		}
		return nil, false
	default:
		return have, len(have) > 0
	}
}

// covers reports whether two pairs together trade every venue.
func covers(venues []string, a, b Pair) bool {
	seen := map[string]bool{a[0]: true, a[1]: true, b[0]: true, b[1]: true}
	for _, v := range venues {
		if !seen[v] {
			return false
		}
	}
	return true
}
