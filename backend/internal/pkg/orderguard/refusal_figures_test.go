package orderguard_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// Issue #398: the caps are counted over all users, and a refusal is read by one
// of them, so it says which cap refused and nothing of what was counted. The
// figures go to the log, which the operator reads.
func TestARefusalQuotesNoFigureOverAllUsers(t *testing.T) {
	others := func(id, qty string) domain.Position {
		p := position(id, domain.PositionStatusOpen, qty, qty)
		p.UserID = "someone-else"
		return p
	}
	for name, tt := range map[string]struct {
		rule orderguard.Rule
		set  func(f *fixture)
		// told is what the user reads, logged what only the log holds.
		told   string
		hidden []string
		logged []string
	}{
		"the day's loss": {
			rule: orderguard.RuleDailyLoss,
			set: func(f *fixture) {
				f.state.realized = []domain.RealizedPnL{{PnL: d("-13.7"), At: now.Add(-time.Hour)}}
			},
			told:   "the platform's daily loss cap of 10 is reached",
			hidden: []string{"13.7"},
			logged: []string{"realized_loss=13.7"},
		},
		"the venue's notional": {
			rule: orderguard.RuleVenueGross,
			// 97.3 USD held on each venue, and 10 more asked for.
			set:    func(f *fixture) { f.positions = append(f.positions, others("theirs", "0.973")) },
			told:   "this order would take what the platform holds on bybit over its cap of 100",
			hidden: []string{"107.3", "97.3"},
			logged: []string{"would_hold=107.3", "venue=bybit"},
		},
		"the open positions": {
			rule: orderguard.RuleOpenPositions,
			set: func(f *fixture) {
				for _, id := range []string{"a", "b", "c", "d", "e"} {
					f.positions = append(f.positions, others(id, "0.001"))
				}
			},
			told:   "the platform holds as many positions as its cap of 2 allows",
			hidden: []string{"5"},
			logged: []string{"open_positions=5"},
		},
		"another's exposure with no price": {
			rule: orderguard.RuleNoPrice,
			set: func(f *fixture) {
				p := others("theirs", "0.1")
				p.Symbol, p.LongEntryPrice, p.ShortEntryPrice = "SECRET/USDT:USDT", d("0"), d("0")
				f.positions = append(f.positions, p)
				f.prices = prices{
					"bybit": {Price: d("100"), SourceTime: now},
					"okx":   {Price: d("100"), SourceTime: now},
				}
				f.unquoted = "SECRET/USDT:USDT"
			},
			told:   "exposure already open on bybit cannot be valued",
			hidden: []string{"SECRET"},
			logged: []string{"SECRET/USDT:USDT"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			tt.set(f)
			// Precheck counts the fixture's own position as another's, so the
			// cap on their number is out of the way of the other cases.
			if tt.rule != orderguard.RuleOpenPositions {
				f.settings.Caps.MaxOpenPositions = 10
			}
			var log bytes.Buffer
			g := f.guard(orderguard.WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
			_, approve := g.Approve(operator(), request("0.1"))
			precheck := g.Precheck(operator(), request("0.1"))
			for call, err := range map[string]error{"Approve": approve, "Precheck": precheck} {
				wantRule(t, err, tt.rule, tt.told)
				refusal, _ := orderguard.AsRefusal(err)
				for _, figure := range tt.hidden {
					if strings.Contains(refusal.Detail, figure) {
						t.Errorf("%s tells the user %q: %q", call, figure, refusal.Detail)
					}
				}
			}
			for _, want := range tt.logged {
				if !strings.Contains(log.String(), want) {
					t.Errorf("the log does not hold %q:\n%s", want, log.String())
				}
			}
		})
	}
}

// Issue #398: which of the two stopped an order is said, and a pause that holds
// beside the halt is named, since it still will once the halt ends.
func TestARefusalSaysWhetherThePlatformIsHaltedOrTheUserPaused(t *testing.T) {
	paused := map[string]time.Time{"user-1": now}
	halted := domain.KillSwitch{Halted: true, Reason: "Back soon.", Since: now}
	for name, tt := range map[string]struct {
		kill    domain.KillSwitch
		paused  map[string]time.Time
		rule    orderguard.Rule
		says    string
		saysNot string
	}{
		"halted": {kill: halted, rule: orderguard.RuleKillSwitch,
			says: "the platform is halted since 2026-03-05T12:00:00Z: Back soon.", saysNot: "paused"},
		"paused": {paused: paused, rule: orderguard.RuleTradingPaused,
			says: "you paused your own trading at 2026-03-05T12:00:00Z", saysNot: "halted"},
		"both": {kill: halted, paused: paused, rule: orderguard.RuleKillSwitch,
			says: "Back soon. (your own trading is paused too)"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture()
			f.state.kill, f.state.paused = tt.kill, tt.paused
			err := f.guard().Precheck(context.WithoutCancel(operator()), request("0.1"))
			wantRule(t, err, tt.rule, tt.says)
			refusal, _ := orderguard.AsRefusal(err)
			if tt.saysNot != "" && strings.Contains(refusal.Detail, tt.saysNot) {
				t.Errorf("%q mentions %q", refusal.Detail, tt.saysNot)
			}
		})
	}
}
