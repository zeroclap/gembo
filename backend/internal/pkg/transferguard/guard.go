// Package transferguard is the check before every move of money that Gembo sends
// (issue #384, phase 3 of #344). It is apart from the order guard: its own mode
// and switch, both off by default, and its own caps.
//
// A move is sent only when all of this holds:
//
//   - the mode is live and internal moves are switched on. In dry_run everything
//     is checked and nothing is sent;
//   - the order guard's kill switch is off, and the user has not paused their own
//     moves;
//   - the coin has a ceiling of the platform's (config) and limits of the user's
//     own, and the move is within the lower of the two, figure by figure: of one
//     move, of the UTC day, of the destination in that day and of what is under
//     way. A missing figure refuses; it never means "no limit". A move whose
//     result is not known counts as sent.
//
// What a day and what is under way hold already is counted, and the amount
// reserved, in the store's claim of the step, under the user's lock, so that two
// moves cannot both pass one cap.
//
// The call to the venue itself is then allowed by an approval that names that one
// move and is spent once (Guard.Approve, Wrap), so that no path sends a move that
// was not claimed.
package transferguard

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// Mode says whether anything is sent.
type Mode string

// The modes.
const (
	ModeOff    Mode = "off"
	ModeDryRun Mode = "dry_run" // checked, and nothing is sent
	ModeLive   Mode = "live"
)

// ParseMode reads a configured mode. Empty is off.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case "":
		return ModeOff, nil
	case ModeOff, ModeDryRun, ModeLive:
		return m, nil
	}
	return "", fmt.Errorf("transfer guard mode must be %s, %s or %s, not %q", ModeOff, ModeDryRun, ModeLive, s)
}

// Settings is what a Guard enforces. wallet-manager publishes its own, so that
// the api shows what is enforced.
type Settings struct {
	Env           config.Env                     `json:"env"`
	Mode          Mode                           `json:"mode"`
	InternalMoves bool                           `json:"internal_moves"`
	Ceilings      map[string]config.TransferCaps `json:"ceilings"`
}

// SettingsFrom reads the settings of the configuration's environment.
func SettingsFrom(c *config.Config) (Settings, error) {
	mode, err := ParseMode(c.TransferGuard.Mode)
	if err != nil {
		return Settings{}, err
	}
	ceilings := c.TransferGuard.Ceilings[c.Env]
	for coin, caps := range ceilings {
		if caps.PerTransfer.IsNegative() || caps.PerDay.IsNegative() || caps.PerDestinationPerDay.IsNegative() ||
			caps.InTransit.IsNegative() {
			return Settings{}, fmt.Errorf("transfer guard ceilings of %s for %s must not be negative", coin, c.Env)
		}
	}
	return Settings{Env: c.Env, Mode: mode, InternalMoves: c.TransferGuard.InternalMoves, Ceilings: ceilings}, nil
}

// Rule names why a move is not sent.
type Rule string

// The rules.
const (
	RuleOff              Rule = "guard_off"
	RuleDryRun           Rule = "dry_run"
	RuleInternalMovesOff Rule = "internal_moves_off"
	RuleKillSwitch       Rule = "kill_switch"
	RulePaused           Rule = "paused"
	RuleNoCeiling        Rule = "no_platform_ceiling"
	RuleNoLimit          Rule = "no_user_limit"
	RulePerTransfer      Rule = "per_transfer"
	RulePerDay           Rule = "per_day"
	RulePerDestination   Rule = "per_destination_day"
	RuleInTransit        Rule = "in_transit"
)

// Refusal is a rule that a move broke, and why in words.
type Refusal struct {
	Rule    Rule   `json:"rule"`
	Message string `json:"message"`
}

func (r *Refusal) Error() string { return r.Message }

func refuse(rule Rule, format string, args ...any) *Refusal {
	return &Refusal{rule, fmt.Sprintf(format, args...)}
}

// Usage is what already counts against a user's caps of a coin, the move that is
// asked about left out.
type Usage struct {
	Day            decimal.Decimal `json:"day"`
	DestinationDay decimal.Decimal `json:"destination_day"`
	InTransit      decimal.Decimal `json:"in_transit"`
}

// Move is what is asked about.
type Move struct {
	Coin   string
	Amount decimal.Decimal
	// Limits are the user's own of the coin, nil without any.
	Limits     *domain.TransferLimits
	Usage      Usage
	Paused     bool
	KillSwitch bool
}

// Effective is the lower of the platform's ceiling and the user's limit of each
// figure, or the rule that leaves the coin without caps.
func (s Settings) Effective(coin string, user *domain.TransferLimits) (config.TransferCaps, *Refusal) {
	ceiling := s.Ceilings[coin]
	if !complete(ceiling.PerTransfer, ceiling.PerDay, ceiling.PerDestinationPerDay, ceiling.InTransit) {
		return config.TransferCaps{}, refuse(RuleNoCeiling, "the platform has no ceiling for %s, so none of it is moved", coin)
	}
	if user == nil || !complete(user.PerTransfer, user.PerDay, user.PerDestinationPerDay, user.InTransit) {
		return config.TransferCaps{}, refuse(RuleNoLimit, "you have set no limits for %s (gembo wallets limits set)", coin)
	}
	return config.TransferCaps{
		PerTransfer:          decimal.Min(ceiling.PerTransfer, user.PerTransfer),
		PerDay:               decimal.Min(ceiling.PerDay, user.PerDay),
		PerDestinationPerDay: decimal.Min(ceiling.PerDestinationPerDay, user.PerDestinationPerDay),
		InTransit:            decimal.Min(ceiling.InTransit, user.InTransit),
	}, nil
}

func complete(figures ...decimal.Decimal) bool {
	for _, f := range figures {
		if !f.IsPositive() {
			return false
		}
	}
	return true
}

// Halted returns the rule that keeps every step of every move from being sent,
// whatever its caps, or nil: the only rules asked again of a move that is partly
// made.
func (s Settings) Halted(paused, killSwitch bool) *Refusal {
	switch {
	case s.Mode != ModeLive && s.Mode != ModeDryRun:
		return refuse(RuleOff, "sending money is switched off")
	case !s.InternalMoves:
		return refuse(RuleInternalMovesOff, "moves inside a venue are switched off")
	case killSwitch:
		return refuse(RuleKillSwitch, "the kill switch is on: nothing new is sent")
	case paused:
		return refuse(RulePaused, "your moves are paused (gembo wallets resume)")
	}
	return nil
}

// Check returns why the move may not be sent, or nil. dry_run is not a refusal
// here: whoever sends stops there, with RuleDryRun, once everything is checked.
func (s Settings) Check(m Move) *Refusal {
	if no := s.Halted(m.Paused, m.KillSwitch); no != nil {
		return no
	}
	switch {
	case !m.Amount.IsPositive():
		return refuse(RulePerTransfer, "the amount must be above zero")
	}
	caps, no := s.Effective(m.Coin, m.Limits)
	if no != nil {
		return no
	}
	switch {
	case m.Amount.GreaterThan(caps.PerTransfer):
		return refuse(RulePerTransfer, "%s %s is over the limit of one move, %s %s", m.Amount, m.Coin, caps.PerTransfer, m.Coin)
	case m.Usage.Day.Add(m.Amount).GreaterThan(caps.PerDay):
		return refuse(RulePerDay, "%s %s more is over the day's limit of %s %s: %s %s counts already today",
			m.Amount, m.Coin, caps.PerDay, m.Coin, m.Usage.Day, m.Coin)
	case m.Usage.DestinationDay.Add(m.Amount).GreaterThan(caps.PerDestinationPerDay):
		return refuse(RulePerDestination, "%s %s more is over the day's limit for this destination, %s %s: %s %s counts already today",
			m.Amount, m.Coin, caps.PerDestinationPerDay, m.Coin, m.Usage.DestinationDay, m.Coin)
	case m.Usage.InTransit.Add(m.Amount).GreaterThan(caps.InTransit):
		return refuse(RuleInTransit, "%s %s more is over the limit of what is under way, %s %s: %s %s is under way",
			m.Amount, m.Coin, caps.InTransit, m.Coin, m.Usage.InTransit, m.Coin)
	}
	return nil
}

// Guard allows the call of a claimed move, once.
type Guard struct{ settings Settings }

// New returns a guard that enforces s.
func New(s Settings) *Guard { return &Guard{s} }

// Settings is what the guard enforces.
func (g *Guard) Settings() Settings { return g.settings }

type approvalKey struct{}

type approval struct {
	mu    sync.Mutex
	move  string
	spent bool
}

// identity is what of a move an approval names: all that decides what is sent.
func identity(m domain.InternalMove) string {
	return fmt.Sprintf("%q", []any{m.Kind, m.Coin, m.Amount.String(), m.FromWallet, m.ToWallet, m.FromUID, m.ToUID,
		m.FromName, m.ToName, m.ByMaster, m.ClientID})
}

// Approve gives ctx the right to send m once. Only a guard that is live and lets
// internal moves through approves anything.
func (g *Guard) Approve(ctx context.Context, m domain.InternalMove) (context.Context, error) {
	switch {
	case g == nil || g.settings.Mode == ModeOff:
		return ctx, fmt.Errorf("%w: %w", base.ErrNotSent, refuse(RuleOff, "sending money is switched off"))
	case g.settings.Mode != ModeLive:
		return ctx, fmt.Errorf("%w: %w", base.ErrNotSent, refuse(RuleDryRun, "dry run: nothing is sent"))
	case !g.settings.InternalMoves:
		return ctx, fmt.Errorf("%w: %w", base.ErrNotSent, refuse(RuleInternalMovesOff, "moves inside a venue are switched off"))
	}
	return context.WithValue(ctx, approvalKey{}, &approval{move: identity(m)}), nil
}

var errNotApproved = errors.New("the transfer guard approved no such move")

type guarded struct {
	base.InternalMover
	guard *Guard
}

// Wrap puts the guard around a mover: Move is sent only with an approval of that
// very move, from this guard, spent by the call. With a nil guard nothing is
// sent. A lookup is not held: it changes nothing.
func Wrap(m base.InternalMover, g *Guard) base.InternalMover { return guarded{m, g} }

func (w guarded) Move(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	a, _ := ctx.Value(approvalKey{}).(*approval)
	if w.guard == nil || w.guard.settings.Mode != ModeLive || !w.guard.settings.InternalMoves || a == nil {
		return domain.MoveReceipt{}, fmt.Errorf("%w: %w", base.ErrNotSent, errNotApproved)
	}
	a.mu.Lock()
	ok := !a.spent && a.move == identity(m)
	a.spent = true
	a.mu.Unlock()
	if !ok {
		return domain.MoveReceipt{}, fmt.Errorf("%w: %w", base.ErrNotSent, errNotApproved)
	}
	return w.InternalMover.Move(ctx, m)
}
