package margintopup

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestDefaultsShrinkAboveTwoX(t *testing.T) {
	for _, tc := range []struct {
		leverage        int
		trigger, target string
	}{
		{1, "20", "35"}, {2, "20", "35"}, {4, "10", "17.5"}, {5, "8", "14"}, {20, "2", "3.5"},
	} {
		trigger, target := Defaults(tc.leverage)
		if !trigger.Equal(d(tc.trigger)) || !target.Equal(d(tc.target)) {
			t.Errorf("at %dx: %s/%s, want %s/%s", tc.leverage, trigger, target, tc.trigger, tc.target)
		}
		if err := Validate(trigger, target); err != nil {
			t.Errorf("at %dx: %v", tc.leverage, err)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		trigger, target string
		ok              bool
	}{
		{"20", "35", true}, {"0.5", "90", true},
		{"0", "35", false}, {"-1", "35", false}, {"35", "35", false}, {"40", "35", false}, {"20", "91", false},
	} {
		if err := Validate(d(tc.trigger), d(tc.target)); (err == nil) != tc.ok {
			t.Errorf("Validate(%s, %s) = %v", tc.trigger, tc.target, err)
		}
	}
}

func TestAmountIsHeldToEveryLimit(t *testing.T) {
	room := Room{Transfer: d("1"), Leg: d("2"), Account: d("4"), Reserve: d("2")}
	for _, tc := range []struct {
		name, need, free string
		room             Room
		amount           string
		block            domain.TopUpBlock
	}{
		{"what is needed", "0.51234", "100", room, "0.5123", ""},
		{"one transfer", "3", "100", room, "1", ""},
		{"the leg's day", "1", "100", Room{d("1"), d("0.3"), d("4"), d("2")}, "0.3", ""},
		{"the account's day", "1", "100", Room{d("1"), d("2"), d("0.25"), d("2")}, "0.25", ""},
		{"the reserve", "1", "2.4", room, "0.4", ""},
		{"less than the least", "0.001", "100", room, "0.01", ""},
		{"nothing over the reserve", "1", "2.005", room, "0", domain.TopUpNoBalance},
		{"nothing free", "1", "0", room, "0", domain.TopUpNoBalance},
		{"the leg's cap spent", "1", "100", Room{d("1"), d("0"), d("4"), d("2")}, "0", domain.TopUpLegCap},
		{"the account's cap spent", "1", "100", Room{d("1"), d("2"), d("0"), d("2")}, "0", domain.TopUpAccountCap},
		{"no cap of a transfer worth sending", "1", "100", Room{d("0.001"), d("2"), d("4"), d("2")}, "0", domain.TopUpRefused},
	} {
		amount, block := Amount(d(tc.need), tc.room, d(tc.free))
		if !amount.Equal(d(tc.amount)) || block != tc.block {
			t.Errorf("%s: %s, %q, want %s, %q", tc.name, amount, block, tc.amount, tc.block)
		}
	}
	if got := (Room{Transfer: d("1"), Leg: d("0"), Account: d("1")}).Capped(); got != domain.TopUpLegCap {
		t.Errorf("capped: %q", got)
	}
	if got := room.Capped(); got != "" {
		t.Errorf("capped: %q", got)
	}
}

func TestWaitAfterTransfers(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ended := now.Add(-10 * time.Second)
	for _, tc := range []struct {
		ended    *time.Time
		failures int
		want     time.Duration
	}{
		{nil, 0, 0},
		{&ended, 0, Cooldown - 10*time.Second},
		{&ended, 1, 5*time.Minute - 10*time.Second},
		{&ended, 2, 10*time.Minute - 10*time.Second},
		{&ended, 4, 40*time.Minute - 10*time.Second},
		{&ended, 5, time.Hour - 10*time.Second},
		{&ended, 500, time.Hour - 10*time.Second},
	} {
		if got := Wait(tc.ended, tc.failures, now); got != tc.want {
			t.Errorf("Wait(%v, %d) = %s, want %s", tc.ended, tc.failures, got, tc.want)
		}
	}
	long := now.Add(-time.Minute)
	if got := Wait(&long, 0, now); got != 0 {
		t.Errorf("an old one: %s", got)
	}
}

func TestEachReasonIsToldOnceAnEpisode(t *testing.T) {
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := domain.MarginTopUpState{PositionID: "p1", Leg: "long"}
	step := func(after time.Duration, needs bool, block domain.TopUpBlock) bool {
		t.Helper()
		next, tell := Step(s, Observation{Needs: needs, Block: block}, at.Add(after))
		if Changed(s, next) {
			s = next
		}
		return tell
	}
	if !step(0, true, domain.TopUpLegCap) {
		t.Fatal("the first block was not told")
	}
	if step(time.Second, true, domain.TopUpLegCap) {
		t.Fatal("told twice")
	}
	if !step(2*time.Second, true, domain.TopUpNoBalance) {
		t.Fatal("a new reason was not told")
	}
	// Back and forth between them says nothing more.
	if step(3*time.Second, true, domain.TopUpLegCap) || step(4*time.Second, true, domain.TopUpNoBalance) {
		t.Fatal("a reason told before was told again")
	}
	// Over its trigger for less than ClearFor keeps the episode.
	step(5*time.Second, false, "")
	if s.Reason != "" || step(time.Minute, true, domain.TopUpLegCap) {
		t.Fatalf("a short clear started over: %+v", s)
	}
	step(2*time.Minute, false, "")
	step(2*time.Minute+ClearFor, false, "")
	if len(s.Told) != 0 || s.ClearSince != nil {
		t.Fatalf("the episode did not end: %+v", s)
	}
	if !step(10*time.Minute, true, domain.TopUpLegCap) {
		t.Fatal("a new episode was not told")
	}
}

func TestAVenueThatCannotBeReadIsToldAfterAGrace(t *testing.T) {
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := domain.MarginTopUpState{}
	for after := time.Duration(0); after < UnreadableGrace; after += 30 * time.Second {
		next, tell := Step(s, Observation{Needs: true, Block: domain.TopUpUnreadable}, at.Add(after))
		if tell {
			t.Fatalf("told after %s", after)
		}
		s = next
	}
	if _, tell := Step(s, Observation{Needs: true, Block: domain.TopUpUnreadable}, at.Add(UnreadableGrace)); !tell {
		t.Fatal("not told after the grace")
	}
	// A transfer that goes ahead ends the grace.
	s, _ = Step(s, Observation{Needs: true}, at.Add(time.Minute))
	if s.Reason != "" || s.Since != nil {
		t.Fatalf("still blocked: %+v", s)
	}
}

func TestALegNeverToldAboutNeedsNoEpisode(t *testing.T) {
	s, tell := Step(domain.MarginTopUpState{}, Observation{}, time.Now())
	if tell || Changed(domain.MarginTopUpState{}, s) {
		t.Fatalf("something was remembered of a leg that was never short: %+v", s)
	}
}
