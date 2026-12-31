package transferguard_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func live() transferguard.Settings {
	return transferguard.Settings{
		Env: config.EnvCI, Mode: transferguard.ModeLive, InternalMoves: true,
		Ceilings: map[string]config.TransferCaps{"USDT": {
			PerTransfer: dec("100"), PerDay: dec("300"), PerDestinationPerDay: dec("200"), InTransit: dec("150"),
		}},
	}
}

func limits() *domain.TransferLimits {
	return &domain.TransferLimits{Coin: "USDT", PerTransfer: dec("50"), PerDay: dec("500"), PerDestinationPerDay: dec("500"), InTransit: dec("500")}
}

func TestCheck(t *testing.T) {
	move := func(edit func(*transferguard.Move)) transferguard.Move {
		m := transferguard.Move{Coin: "USDT", Amount: dec("10"), Limits: limits()}
		if edit != nil {
			edit(&m)
		}
		return m
	}
	for name, c := range map[string]struct {
		settings transferguard.Settings
		move     transferguard.Move
		want     transferguard.Rule // "" is allowed
	}{
		"within all": {live(), move(nil), ""},
		"off": {func() transferguard.Settings { s := live(); s.Mode = transferguard.ModeOff; return s }(), move(nil),
			transferguard.RuleOff},
		"no mode": {func() transferguard.Settings { s := live(); s.Mode = ""; return s }(), move(nil), transferguard.RuleOff},
		"dry run is checked like live": {func() transferguard.Settings { s := live(); s.Mode = transferguard.ModeDryRun; return s }(),
			move(nil), ""},
		"internal moves off": {func() transferguard.Settings { s := live(); s.InternalMoves = false; return s }(), move(nil),
			transferguard.RuleInternalMovesOff},
		"kill switch":            {live(), move(func(m *transferguard.Move) { m.KillSwitch = true }), transferguard.RuleKillSwitch},
		"paused":                 {live(), move(func(m *transferguard.Move) { m.Paused = true }), transferguard.RulePaused},
		"nothing":                {live(), move(func(m *transferguard.Move) { m.Amount = decimal.Zero }), transferguard.RulePerTransfer},
		"a coin with no ceiling": {live(), move(func(m *transferguard.Move) { m.Coin = "BTC" }), transferguard.RuleNoCeiling},
		"a ceiling with a figure missing": {func() transferguard.Settings {
			s := live()
			c := s.Ceilings["USDT"]
			c.InTransit = decimal.Zero
			s.Ceilings["USDT"] = c
			return s
		}(), move(nil), transferguard.RuleNoCeiling},
		"no limits of the user's": {live(), move(func(m *transferguard.Move) { m.Limits = nil }), transferguard.RuleNoLimit},
		"a limit with a figure missing": {live(), move(func(m *transferguard.Move) {
			l := *limits()
			l.PerDay = decimal.Zero
			m.Limits = &l
		}), transferguard.RuleNoLimit},
		"the user's limit of one move": {live(), move(func(m *transferguard.Move) { m.Amount = dec("50.01") }),
			transferguard.RulePerTransfer},
		"up to it": {live(), move(func(m *transferguard.Move) { m.Amount = dec("50") }), ""},
		"the platform's ceiling of the day": {live(), move(func(m *transferguard.Move) { m.Usage.Day = dec("295") }),
			transferguard.RulePerDay},
		"up to the day": {live(), move(func(m *transferguard.Move) { m.Usage.Day = dec("290") }), ""},
		"the destination": {live(), move(func(m *transferguard.Move) { m.Usage.DestinationDay = dec("195") }),
			transferguard.RulePerDestination},
		"under way": {live(), move(func(m *transferguard.Move) { m.Usage.InTransit = dec("145") }), transferguard.RuleInTransit},
	} {
		t.Run(name, func(t *testing.T) {
			no := c.settings.Check(c.move)
			switch {
			case c.want == "" && no != nil:
				t.Errorf("refused: %s", no)
			case c.want != "" && (no == nil || no.Rule != c.want):
				t.Errorf("Check = %v, want %s", no, c.want)
			}
		})
	}
}

type sent struct{ moves []domain.InternalMove }

func (s *sent) Move(_ context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	s.moves = append(s.moves, m)
	return domain.MoveReceipt{Status: domain.MoveDone}, nil
}

func (s *sent) SubAccount(context.Context, string, string) (string, error) { return "", nil }

func (s *sent) FindMove(context.Context, domain.InternalMove) (domain.MoveReceipt, error) {
	return domain.MoveReceipt{}, base.ErrMoveNotFound
}

func TestAMoveIsSentOnlyWithItsOwnApprovalAndOnce(t *testing.T) {
	move := domain.InternalMove{Kind: domain.TransferStepWallet, Coin: "USDT", Amount: dec("10"), FromWallet: "funding",
		ToWallet: "trading", ClientID: "c1"}
	other := move
	other.Amount = dec("11")

	venue := &sent{}
	g := transferguard.New(live())
	mover := transferguard.Wrap(venue, g)
	ctx := context.Background()

	refused := func(name string, ctx context.Context, m domain.InternalMove) {
		t.Helper()
		if _, err := mover.Move(ctx, m); !errors.Is(err, base.ErrNotSent) {
			t.Errorf("%s: Move = %v, want it refused as not sent", name, err)
		}
	}
	refused("no approval", ctx, move)

	approved, err := g.Approve(ctx, move)
	if err != nil {
		t.Fatal(err)
	}
	refused("another amount", approved, other)
	refused("the approval spent by the attempt", approved, move)
	if len(venue.moves) != 0 {
		t.Fatalf("sent %d moves", len(venue.moves))
	}

	approved, err = g.Approve(ctx, move)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mover.Move(approved, move); err != nil {
		t.Fatal(err)
	}
	refused("twice", approved, move)
	if len(venue.moves) != 1 {
		t.Fatalf("sent %d moves, want 1", len(venue.moves))
	}

	for name, edit := range map[string]func(*transferguard.Settings){
		"off":      func(s *transferguard.Settings) { s.Mode = transferguard.ModeOff },
		"dry run":  func(s *transferguard.Settings) { s.Mode = transferguard.ModeDryRun },
		"internal": func(s *transferguard.Settings) { s.InternalMoves = false },
	} {
		s := live()
		edit(&s)
		if _, err := transferguard.New(s).Approve(ctx, move); !errors.Is(err, base.ErrNotSent) {
			t.Errorf("%s: approved: %v", name, err)
		}
	}
	if _, err := transferguard.Wrap(venue, nil).Move(approved, move); !errors.Is(err, base.ErrNotSent) {
		t.Errorf("a nil guard sent: %v", err)
	}
}
