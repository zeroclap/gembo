package orderguard_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// Automatic margin top-ups (issue #377).

type spend struct {
	leg, account decimal.Decimal
	err          error
	since        time.Time
}

func (s *spend) AutoMarginSince(_ context.Context, _, _, _ string, since time.Time) (decimal.Decimal, decimal.Decimal, error) {
	s.since = since
	return s.leg, s.account, s.err
}

// topUpFixture is a live guard with the switch on and the caps the ci profile
// proposes: 1 a transfer, 2 a leg a day, 4 an account a day, 2 kept free.
func topUpFixture() (*fixture, *spend) {
	f := newFixture()
	f.settings.Automatic.MarginTopUp = true
	f.settings.Caps.MarginTopUp = config.MarginTopUpCaps{
		MaxTransfer: d("1"), MaxLegDay: d("2"), MaxAccountDay: d("4"), Reserve: d("2"),
	}
	return f, &spend{}
}

func topUp(amount, free string) orderguard.TopUp {
	return orderguard.TopUp{
		PositionID: "p", Leg: "long", CredentialID: "c", Venue: "bybit", Symbol: symbol,
		Side: domain.PositionSideLong, Amount: d(amount), Free: d(free),
	}
}

func TestATopUpIsApprovedWithinItsCaps(t *testing.T) {
	f, s := topUpFixture()
	g := f.guard(orderguard.WithTopUpSpend(s))
	v := &venue{id: "bybit"}
	c := orderguard.Wrap(v, g)

	ctx, err := g.ApproveTopUp(context.Background(), topUp("1", "3"))
	if err != nil {
		t.Fatalf("ApproveTopUp: %v", err)
	}
	if err := c.TransferIsolatedMargin(ctx, symbol, domain.PositionSideLong, 1); err != nil {
		t.Fatalf("transfer: %v", err)
	}
	// The approval is of one call.
	wantRule(t, c.TransferIsolatedMargin(ctx, symbol, domain.PositionSideLong, 1), orderguard.RuleNotApproved)
	if len(v.calls) != 1 {
		t.Errorf("the venue received %v", v.calls)
	}
	// Today's spend is read from the start of the day, in UTC.
	if s.since.Hour() != 0 || s.since.Minute() != 0 || s.since.After(now) {
		t.Errorf("since = %v", s.since)
	}
}

func TestATopUpOfAnotherLegOrMoreIsNotTheApprovedOne(t *testing.T) {
	f, s := topUpFixture()
	g := f.guard(orderguard.WithTopUpSpend(s))
	v := &venue{id: "bybit"}
	c := orderguard.Wrap(v, g)
	ctx, err := g.ApproveTopUp(context.Background(), topUp("0.5", "10"))
	if err != nil {
		t.Fatal(err)
	}
	wantRule(t, c.TransferIsolatedMargin(ctx, symbol, domain.PositionSideShort, 0.5), orderguard.RuleNotApproved)
	wantRule(t, c.TransferIsolatedMargin(ctx, "OTHER/USDT:USDT", domain.PositionSideLong, 0.5), orderguard.RuleNotApproved)
	wantRule(t, c.TransferIsolatedMargin(ctx, symbol, domain.PositionSideLong, 0.6), orderguard.RuleNotApproved)
	wantRule(t, orderguard.Wrap(&venue{id: "okx"}, g).TransferIsolatedMargin(ctx, symbol, domain.PositionSideLong, 0.5),
		orderguard.RuleNotApproved)
	if len(v.calls) != 0 {
		t.Errorf("the venue received %v", v.calls)
	}
}

func TestEachTopUpCapRefusesAndNamesItself(t *testing.T) {
	tests := []struct {
		name             string
		ofLeg, ofAccount string
		amount, free     string
		rule             orderguard.Rule
	}{
		{"one transfer", "0", "0", "1.01", "100", orderguard.RuleTopUpTransfer},
		{"the leg's day", "1.5", "1.5", "0.75", "100", orderguard.RuleTopUpLegDay},
		{"the account's day", "0", "3.5", "0.75", "100", orderguard.RuleTopUpAccountDay},
		{"the reserve", "0", "0", "1", "2.5", orderguard.RuleTopUpReserve},
		{"nothing", "0", "0", "0", "100", orderguard.RuleMarginRemoval},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, s := topUpFixture()
			s.leg, s.account = d(tt.ofLeg), d(tt.ofAccount)
			_, err := f.guard(orderguard.WithTopUpSpend(s)).ApproveTopUp(context.Background(), topUp(tt.amount, tt.free))
			wantRule(t, err, tt.rule)
		})
	}
}

func TestTopUpRoomIsWhatIsLeft(t *testing.T) {
	f, s := topUpFixture()
	s.leg, s.account = d("3"), d("1")
	room, err := f.guard(orderguard.WithTopUpSpend(s)).TopUpRoom(context.Background(), "p", "long", "c")
	if err != nil {
		t.Fatal(err)
	}
	if !room.Transfer.Equal(d("1")) || !room.Leg.IsZero() || !room.Account.Equal(d("3")) || !room.Reserve.Equal(d("2")) {
		t.Errorf("room = %+v", room)
	}
}

// A missing cap of top-ups refuses a top-up and nothing else.
func TestAMissingTopUpCapRefusesTopUpsAlone(t *testing.T) {
	for name, unset := range map[string]func(*config.MarginTopUpCaps){
		"a transfer": func(c *config.MarginTopUpCaps) { c.MaxTransfer = decimal.Zero },
		"the leg":    func(c *config.MarginTopUpCaps) { c.MaxLegDay = decimal.Zero },
		"account":    func(c *config.MarginTopUpCaps) { c.MaxAccountDay = decimal.Zero },
		"reserve":    func(c *config.MarginTopUpCaps) { c.Reserve = decimal.Zero },
	} {
		t.Run(name, func(t *testing.T) {
			f, s := topUpFixture()
			unset(&f.settings.Caps.MarginTopUp)
			g := f.guard(orderguard.WithTopUpSpend(s))
			_, err := g.ApproveTopUp(context.Background(), topUp("0.5", "10"))
			wantRule(t, err, orderguard.RuleCapNotSet)
			wantRule(t, g.TopUpAllowed(context.Background()), orderguard.RuleCapNotSet)
			if missing := orderguard.MissingCaps(f.settings.Caps); len(missing) != 0 {
				t.Errorf("caps of opens now missing: %v", missing)
			}
			if _, err := g.Approve(operator(), request("0.1")); err != nil {
				t.Errorf("an open is refused: %v", err)
			}
		})
	}
}

func TestATopUpNeedsItsSwitchAndALiveGuard(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*orderguard.Settings)
		rule   orderguard.Rule
	}{
		"switch off": {func(s *orderguard.Settings) { s.Automatic.MarginTopUp = false }, orderguard.RulePathOff},
		"mode off":   {func(s *orderguard.Settings) { s.Mode = orderguard.ModeOff }, orderguard.RuleModeOff},
		"dry run":    {func(s *orderguard.Settings) { s.Mode = orderguard.ModeDryRun }, orderguard.RuleDryRun},
	} {
		t.Run(name, func(t *testing.T) {
			f, s := topUpFixture()
			tc.change(&f.settings)
			g := f.guard(orderguard.WithTopUpSpend(s))
			ctx, err := g.ApproveTopUp(context.Background(), topUp("0.5", "10"))
			wantRule(t, err, tc.rule)
			v := &venue{id: "bybit"}
			err = orderguard.Wrap(v, g).TransferIsolatedMargin(ctx, symbol, domain.PositionSideLong, 0.5)
			if err == nil || len(v.calls) != 0 {
				t.Errorf("err %v, the venue received %v", err, v.calls)
			}
		})
	}
}

// Adding margin lowers risk, so neither the kill switch nor the caps of opens
// hold it back; a top-up that cannot be summed is not approved.
func TestTheKillSwitchDoesNotStopATopUp(t *testing.T) {
	f, s := topUpFixture()
	f.state.kill = domain.KillSwitch{Halted: true, Reason: "test", Since: now}
	f.settings.Caps.MaxOrderNotional = decimal.Zero
	g := f.guard(orderguard.WithTopUpSpend(s))
	if _, err := g.ApproveTopUp(context.Background(), topUp("1", "10")); err != nil {
		t.Errorf("ApproveTopUp: %v", err)
	}
	s.err = errors.New("down")
	_, err := g.ApproveTopUp(context.Background(), topUp("1", "10"))
	wantRule(t, err, orderguard.RuleStateUnavailable)
	_, err = f.guard().ApproveTopUp(context.Background(), topUp("1", "10"))
	wantRule(t, err, orderguard.RuleStateUnavailable)
}

// An operator's margin passes without a top-up's approval.
func TestAnOperatorsMarginNeedsNoApproval(t *testing.T) {
	f, _ := topUpFixture()
	f.settings.Automatic.MarginTopUp = false
	v := &venue{id: "bybit"}
	if err := orderguard.Wrap(v, f.guard()).TransferIsolatedMargin(operator(), symbol, domain.PositionSideLong, 100); err != nil {
		t.Errorf("transfer: %v", err)
	}
}
