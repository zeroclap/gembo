package orderguard

// Automatic margin top-ups (issue #377, phase 3 of #348). Margin that someone
// asks for passes on the mode alone; margin that position-manager adds by itself
// also needs the margin_topup switch, caps of its own and an approval.
//
// Neither the kill switch nor the caps of opens apply: adding margin lowers
// risk. A missing cap of top-ups refuses a top-up and nothing else, so that no
// open is refused because top-ups are not configured.

import (
	"context"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/guardusage"
)

// TopUpSpend is where the guard reads what automatic top-ups sent: of one leg of
// a position and of one account, since a time, whether it was seen at the venue
// or not. What failed sent nothing and is not counted.
type TopUpSpend interface {
	AutoMarginSince(ctx context.Context, positionID, leg, credentialID string, since time.Time) (
		ofLeg, ofAccount decimal.Decimal, err error)
}

// WithTopUpSpend sets where today's top-ups are read. Without it no automatic
// top-up is approved.
func WithTopUpSpend(s TopUpSpend) Option {
	return func(g *Guard) { g.topUps = s }
}

// TopUp is one automatic top-up to be approved.
type TopUp struct {
	PositionID   string
	Leg          string // "long" or "short"
	CredentialID string
	Venue        string
	Symbol       string
	Side         domain.PositionSide
	Amount       decimal.Decimal
	// Free is what the account held free of the leg's coin, as just read at the
	// venue.
	Free decimal.Decimal
}

// TopUpRoom is what the caps still let a leg be given.
type TopUpRoom struct {
	// Transfer is the most of one transfer, and Leg and Account what is left of
	// today's caps of the leg and of its account, never below 0.
	Transfer, Leg, Account decimal.Decimal
	// Reserve is what an account is to be left with free.
	Reserve decimal.Decimal
}

// MissingTopUpCaps names the caps of top-ups that are not set.
func (s Settings) MissingTopUpCaps() []Rule {
	c := s.Caps.MarginTopUp
	var out []Rule
	for _, limit := range []struct {
		rule Rule
		set  bool
	}{
		{RuleTopUpTransfer, c.MaxTransfer.IsPositive()},
		{RuleTopUpLegDay, c.MaxLegDay.IsPositive()},
		{RuleTopUpAccountDay, c.MaxAccountDay.IsPositive()},
		{RuleTopUpReserve, c.Reserve.IsPositive()},
	} {
		if !limit.set {
			out = append(out, limit.rule)
		}
	}
	return out
}

// TopUpAllowed says why no automatic top-up could be approved now, whatever its
// size: the mode, the switch of a path ctx comes from, or a missing cap. In
// dry_run it says nothing: ApproveTopUp says what would have been sent.
func (g *Guard) TopUpAllowed(ctx context.Context) error {
	if err := g.switches(WithPath(ctx, PathMarginTopUp)); err != nil {
		return err
	}
	if missing := g.settings.MissingTopUpCaps(); len(missing) > 0 {
		return refuse(RuleCapNotSet, "no value in the %q profile for %v", g.settings.Env, missing)
	}
	if g.topUps == nil {
		return refuse(RuleStateUnavailable, "this guard cannot read what top-ups were sent")
	}
	return nil
}

// TopUpRoom is what the caps still let the leg of a position be given today.
func (g *Guard) TopUpRoom(ctx context.Context, positionID, leg, credentialID string) (TopUpRoom, error) {
	if err := g.TopUpAllowed(ctx); err != nil {
		return TopUpRoom{}, err
	}
	ofLeg, ofAccount, err := g.topUps.AutoMarginSince(ctx, positionID, leg, credentialID, guardusage.StartOfDay(g.now()))
	if err != nil {
		return TopUpRoom{}, refuse(RuleStateUnavailable, "cannot read today's top-ups: %v", err)
	}
	c := g.settings.Caps.MarginTopUp
	return TopUpRoom{
		Transfer: c.MaxTransfer,
		Leg:      decimal.Max(c.MaxLegDay.Sub(ofLeg), decimal.Zero),
		Account:  decimal.Max(c.MaxAccountDay.Sub(ofAccount), decimal.Zero),
		Reserve:  c.Reserve,
	}, nil
}

// ApproveTopUp checks a top-up against its switch, its caps and the reserve. The
// returned context carries the approval of that one call: pass it to
// TransferIsolatedMargin. A refusal names the rule and the numbers.
//
// An approval reserves nothing against the caps: what is sent is counted once
// its transfer is stored, so the caller asks and stores one at a time for an
// account.
func (g *Guard) ApproveTopUp(ctx context.Context, t TopUp) (context.Context, error) {
	ctx = WithPath(ctx, PathMarginTopUp)
	room, err := g.TopUpRoom(ctx, t.PositionID, t.Leg, t.CredentialID)
	if err != nil {
		return ctx, err
	}
	switch {
	case !t.Amount.IsPositive():
		return ctx, refuse(RuleMarginRemoval, "%s would not add margin", t.Amount)
	case t.Amount.GreaterThan(room.Transfer):
		return ctx, refuse(RuleTopUpTransfer, "%s is over the cap of %s a transfer", t.Amount, room.Transfer)
	case t.Amount.GreaterThan(room.Leg):
		return ctx, refuse(RuleTopUpLegDay, "%s is over the %s left of today's cap of the %s leg", t.Amount, room.Leg, t.Leg)
	case t.Amount.GreaterThan(room.Account):
		return ctx, refuse(RuleTopUpAccountDay, "%s is over the %s left of today's cap of the account", t.Amount, room.Account)
	case t.Free.Sub(t.Amount).LessThan(room.Reserve):
		return ctx, refuse(RuleTopUpReserve, "adding %s would leave less than %s of %s free", t.Amount, room.Reserve, t.Free)
	}
	if g.settings.Mode == ModeDryRun {
		return ctx, refuse(RuleDryRun, "nothing was sent; would add %s of margin to the %s %s leg on %s",
			t.Amount, t.Symbol, t.Leg, t.Venue)
	}
	p := &permit{guard: g, topUps: []approvedTopUp{{
		venue: t.Venue, symbol: t.Symbol, side: t.Side, amount: t.Amount.InexactFloat64(),
	}}}
	return context.WithValue(ctx, permitKey{}, p), nil
}

type approvedTopUp struct {
	venue, symbol string
	side          domain.PositionSide
	amount        float64
}

func (g *Guard) takeTopUp(ctx context.Context, venue, symbol string, side domain.PositionSide, amount float64) error {
	p, _ := ctx.Value(permitKey{}).(*permit)
	if p != nil && p.guard == g {
		p.mu.Lock()
		defer p.mu.Unlock()
		for i, a := range p.topUps {
			if a.venue == venue && a.symbol == symbol && a.side == side && amount <= a.amount {
				p.topUps = append(p.topUps[:i], p.topUps[i+1:]...)
				return nil
			}
		}
	}
	return refuse(RuleNotApproved, "no approval to add %g of margin to the %s %s leg on %s", amount, symbol, side, venue)
}
