package orderguard_test

import (
	"errors"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// A user's pause of their own trading refuses what opens or increases theirs,
// and nothing else (issue #398).
func TestAUsersPauseRefusesTheirOpensAlone(t *testing.T) {
	f := newFixture()
	f.state.paused = map[string]time.Time{"user-1": now}
	g := f.guard()

	_, err := g.Approve(operator(), request("0.1"))
	wantRule(t, err, orderguard.RuleTradingPaused, "2026-03-05T12:00:00Z")
	wantRule(t, g.Precheck(operator(), request("0.1")), orderguard.RuleTradingPaused)

	other := request("0.1")
	other.UserID = "user-2"
	if _, err := g.Approve(operator(), other); err != nil {
		t.Errorf("another user's request: %v", err)
	}
	if err := g.Precheck(operator(), other); err != nil {
		t.Errorf("another user's precheck: %v", err)
	}
	if err := g.AllowReduce(operator()); err != nil {
		t.Errorf("a close: %v", err)
	}
}

// A pause that cannot be checked refuses, and so does a request that does not
// say whose it is. Neither holds back a close.
func TestAPauseThatCannotBeReadRefuses(t *testing.T) {
	f := newFixture()
	f.state.pauseErr = errors.New("the database is away")
	g := f.guard()
	_, err := g.Approve(operator(), request("0.1"))
	wantRule(t, err, orderguard.RuleStateUnavailable, "paused their trading", "the database is away")
	if err := g.AllowReduce(operator()); err != nil {
		t.Errorf("a close: %v", err)
	}

	f.state.pauseErr = nil
	nobody := request("0.1")
	nobody.UserID = ""
	_, err = f.guard().Approve(operator(), nobody)
	wantRule(t, err, orderguard.RuleStateUnavailable, "whose")
}
