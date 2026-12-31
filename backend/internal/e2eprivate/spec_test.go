package e2eprivate

import (
	"slices"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/ciaccounts"
)

func TestParseSuites(t *testing.T) {
	for _, in := range []string{"", "all", " all "} {
		got, err := ParseSuites(in)
		if err != nil || !slices.Equal(got, DefaultSuites()) {
			t.Errorf("ParseSuites(%q) = %v, %v, want all", in, got, err)
		}
	}
	got, err := ParseSuites("funding, open_close,funding")
	if err != nil || !slices.Equal(got, []string{SuiteOpenClose, SuiteFunding}) {
		t.Errorf("got %v, %v, want the default order without a repeat", got, err)
	}
	if _, err := ParseSuites("open_close,nope"); err == nil {
		t.Error("an unknown suite was accepted")
	}
}

func TestParsePairs(t *testing.T) {
	for in, want := range map[string]Pairs{"": PairsAll, "all": PairsAll, "cover": PairsCover, "one": PairsOne} {
		if got, err := ParsePairs(in); err != nil || got != want {
			t.Errorf("ParsePairs(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParsePairs("some"); err == nil {
		t.Error("an unknown mode was accepted")
	}
}

func TestChoosePairs(t *testing.T) {
	bb, bo, bno := Pair{"bybit", "binance"}, Pair{"bybit", "okx"}, Pair{"binance", "okx"}
	cost := map[Pair]decimal.Decimal{bb: dec("3"), bo: dec("1"), bno: dec("2")}
	spec := DefaultSpec()
	spec.Venues = []string{"bybit", "binance", "okx"}

	spec.Pairs = PairsAll
	if got, ok := spec.ChoosePairs(cost); !ok || !slices.Equal(got, []Pair{bo, bno, bb}) {
		t.Errorf("all: %v %v, want every pair, cheapest first", got, ok)
	}
	spec.Pairs = PairsOne
	if got, ok := spec.ChoosePairs(cost); !ok || !slices.Equal(got, []Pair{bo}) {
		t.Errorf("one: %v %v", got, ok)
	}
	spec.Pairs = PairsCover
	if got, ok := spec.ChoosePairs(cost); !ok || !slices.Equal(got, []Pair{bo, bno}) {
		t.Errorf("cover: %v %v, want the two cheapest, which trade every venue", got, ok)
	}
	// Two pairs that share both venues do not cover a third.
	if got, ok := spec.ChoosePairs(map[Pair]decimal.Decimal{bo: dec("1")}); ok {
		t.Errorf("cover with one pair: %v %v", got, ok)
	}
	// The cheapest two are bybit/okx and bybit/binance: together every venue.
	if got, ok := spec.ChoosePairs(map[Pair]decimal.Decimal{bo: dec("1"), bb: dec("2"), bno: dec("9")}); !ok || !slices.Equal(got, []Pair{bo, bb}) {
		t.Errorf("cover: %v %v", got, ok)
	}
	if _, ok := spec.ChoosePairs(nil); ok {
		t.Error("a mode with no market was met")
	}

	// With four venues the two pairs that cover them share none.
	spec = DefaultSpec()
	spec.Pairs = PairsCover
	ab, ao := Pair{"binance", "aster"}, Pair{"okx", "aster"}
	got, ok := spec.ChoosePairs(map[Pair]decimal.Decimal{ab: dec("5"), ao: dec("6"), bo: dec("1"), bb: dec("2"), bno: dec("3")})
	if !ok || !slices.Equal(got, []Pair{bo, ab}) {
		t.Errorf("cover of four: %v %v", got, ok)
	}
}

func TestValidate(t *testing.T) {
	if err := DefaultSpec().Validate(); err != nil {
		t.Fatalf("the default spec is invalid: %v", err)
	}
	for name, mut := range map[string]func(*Spec){
		"no suite":        func(s *Spec) { s.Suites = nil },
		"unknown suite":   func(s *Spec) { s.Suites = []string{"x"} },
		"one venue":       func(s *Spec) { s.Venues = []string{"bybit"} },
		"unknown venue":   func(s *Spec) { s.Venues = []string{"bybit", "gate"} },
		"negative limit":  func(s *Spec) { s.Deadline = -1 },
		"negative floor":  func(s *Spec) { s.MinFreeUSD = -1 },
		"unknown pairing": func(s *Spec) { s.Pairs = "x" },
	} {
		s := DefaultSpec()
		mut(&s)
		if s.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestEffectiveDeadline(t *testing.T) {
	s := DefaultSpec()
	s.Suites = []string{SuiteOpenClose}
	base := s.EffectiveDeadline()
	if base < 15*time.Minute {
		t.Errorf("%s leaves too little for the ledgers to be read", base)
	}
	s.Suites = []string{SuiteOpenClose, SuiteFunding}
	withFunding := s.EffectiveDeadline()
	s.SuitesNamed = true
	named := s.EffectiveDeadline()
	if base >= withFunding || withFunding >= named {
		t.Errorf("deadlines %s, %s, %s: funding adds its wait, a named one the longer wait", base, withFunding, named)
	}
	// Four venues are six pairs, three more than the twenty minutes hold.
	s = DefaultSpec()
	s.Suites = []string{SuiteOpenClose}
	if got := s.EffectiveDeadline(); got != 26*time.Minute {
		t.Errorf("six pairs are given %s", got)
	}
	s.Pairs = PairsCover
	if got := s.EffectiveDeadline(); got != 20*time.Minute {
		t.Errorf("cover is given %s", got)
	}
	// The longest run there is must end inside the job's hour (infra/ci-private).
	s = DefaultSpec()
	s.SuitesNamed = true
	if got := s.EffectiveDeadline(); got > 50*time.Minute {
		t.Errorf("every suite named is given %s", got)
	}
	// Hyperliquid named too: ten pairs, inside the job's ceiling of 70 minutes with
	// seven for its start and the cleanup.
	s.Venues = append(DefaultVenues(), "hyperliquid")
	if got := s.EffectiveDeadline(); got != 58*time.Minute {
		t.Errorf("ten pairs are given %s", got)
	}
	// Every venue: fifteen pairs, which the ceiling does not hold, so the job's
	// documentation says to name five at most.
	s.Venues = slices.Clone(ciaccounts.Venues)
	if got := s.EffectiveDeadline(); got != 68*time.Minute {
		t.Errorf("fifteen pairs are given %s", got)
	}
	s.Deadline = time.Hour
	if s.EffectiveDeadline() != time.Hour {
		t.Error("a deadline that was given is not used")
	}
}

func TestDefaultRulesAreTheOwners(t *testing.T) {
	r := DefaultRules()
	if r.MinListedDays != 30 || !r.MinVolumeUSD.Equal(dec("1000000")) || !r.MaxSpreadPct.Equal(dec("0.05")) ||
		!r.MaxPriceGapPct.Equal(dec("1")) || !r.MinDepthMultiple.Equal(dec("100")) || !r.DepthBandPct.Equal(dec("0.1")) ||
		!r.MinOrderUSD.Equal(dec("5.5")) || !r.MaxOrderUSD.Equal(dec("12")) || r.FundingClear != 10*time.Minute {
		t.Errorf("got %+v, want the thresholds of the 2026-12-05 decision", r)
	}
}
