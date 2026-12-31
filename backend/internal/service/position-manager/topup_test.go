package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// Automatic margin top-up (issue #377): when a leg is topped up, by how much,
// and what is told when it is not.

// nearLiquidation is an open position whose long leg is 20% from liquidation:
// 0.1 bought at 50000, liquidated at 40000, with 997 free to add from. Its short
// leg states no liquidation price.
func nearLiquidation(v venues) *domain.Position {
	v.bybit.fetchedPosition = venueHolds("0.1")
	v.bybit.fetchedPosition.Collateral = dec("100")
	v.bybit.fetchedPosition.MarkPrice = dec("50000")
	v.bybit.fetchedPosition.LiquidationPrice = dec("40000")
	v.bybit.fetchedPosition.MaintenanceMargin = dec("25")
	v.bybit.fetchedPosition.Notional = dec("5000")
	v.bybit.balances = []base.Balance{{Currency: "USDT", Free: dec("1000")}}
	p := heldPosition(domain.PositionStatusOpen)
	p.LongMarkPrice, p.LongLiquidationPrice = dec("50000"), dec("40000")
	return p
}

// optIn switches top-up on for p, set an hour ago.
func optIn(tr *Trader, ps *mockPositionStore, p *domain.Position, trigger, target string) *storetest.MarginTopUps {
	tops := &storetest.MarginTopUps{Transfers: tr.margins.(*storetest.MarginTransfers), Events: ps.AppendDealEvents}
	_ = tops.SetMarginTopUp(context.Background(), &domain.MarginTopUp{
		PositionID: p.ID, UserID: p.UserID, TriggerPct: dec(trigger), TargetPct: dec(target),
		SetAt: time.Now().Add(-time.Hour),
	})
	tr.topUps = tops
	return tops
}

// lastBlocked is the detail of the last time margin was not added, or a
// position was not closed.
func lastBlocked(events []domain.DealEvent) string {
	for i := len(events) - 1; i >= 0; i-- {
		var e domain.MarginBlockedEvent
		if (events[i].Kind == domain.EventMarginBlocked || events[i].Kind == domain.EventMarginCloseBlocked) &&
			json.Unmarshal(events[i].Payload, &e) == nil {
			return e.Detail
		}
	}
	return ""
}

// topUpWorld is a trader with a leg near liquidation that opted in, and a topper
// whose clock the test moves.
type topUpWorld struct {
	tr   *Trader
	ps   *mockPositionStore
	v    venues
	p    *domain.Position
	tops *storetest.MarginTopUps
	u    *topper
	now  time.Time
}

func newTopUpWorld(settings orderguard.Settings) *topUpWorld {
	ps, v := newMockPositionStore(), newVenues()
	p := nearLiquidation(v)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, settings)
	w := &topUpWorld{tr: tr, ps: ps, v: v, p: p, tops: optIn(tr, ps, p, "25", "30"), now: time.Now()}
	w.u = newTopper(tr)
	w.u.now = func() time.Time { return w.now }
	return w
}

// round looks at the legs once, after a time, and waits for what it started.
func (w *topUpWorld) round(after time.Duration) {
	w.now = w.now.Add(after)
	w.u.check(context.Background())
	w.u.wg.Wait()
}

func (w *topUpWorld) transfers() []domain.MarginTransfer {
	return w.tr.margins.(*storetest.MarginTransfers).All()
}

func (w *topUpWorld) blockedReasons(t *testing.T) []domain.TopUpBlock {
	t.Helper()
	w.ps.mu.Lock()
	defer w.ps.mu.Unlock()
	var out []domain.TopUpBlock
	for _, e := range w.ps.events {
		if e.Kind != domain.EventMarginBlocked {
			continue
		}
		var b domain.MarginBlockedEvent
		if err := json.Unmarshal(e.Payload, &b); err != nil {
			t.Fatal(err)
		}
		out = append(out, b.Reason)
	}
	return out
}

func capped(transfer, leg, account, reserve string) orderguard.Settings {
	s := openSettings()
	s.Caps.MarginTopUp.MaxTransfer, s.Caps.MarginTopUp.MaxLegDay = dec(transfer), dec(leg)
	s.Caps.MarginTopUp.MaxAccountDay, s.Caps.MarginTopUp.Reserve = dec(account), dec(reserve)
	return s
}

func TestALegUnderItsTriggerIsToppedUpToItsTarget(t *testing.T) {
	w := newTopUpWorld(openSettings())
	w.round(0)

	all := w.transfers()
	if len(all) != 1 {
		t.Fatalf("%d transfers, events %v", len(all), marginKinds(w.ps))
	}
	m := all[0]
	// 30% under 50000 is 35000: 5000 further, at 0.1 less the maintenance share.
	if !m.Amount.Equal(dec("497.5")) || m.Source != domain.MarginByAutoTopUp || m.Leg != "long" ||
		m.State != domain.MarginTransferDone || m.Coin != "USDT" {
		t.Errorf("transfer = %+v", m)
	}
	if got := w.v.received(); !slices.Equal(got, []string{"bybit transfer long 497.5"}) {
		t.Errorf("sent %v", got)
	}
	// Both the request and what came of it say it was automatic.
	for _, e := range w.ps.events {
		var m domain.MarginEvent
		if err := json.Unmarshal(e.Payload, &m); err != nil || !m.Auto {
			t.Errorf("%s: %s", e.Kind, e.Payload)
		}
	}
}

func TestATopUpIsHeldToItsCaps(t *testing.T) {
	for name, tc := range map[string]struct {
		settings orderguard.Settings
		want     string
	}{
		"a transfer":  {capped("100", "1000", "1000", "1"), "100"},
		"the leg":     {capped("1000", "40", "1000", "1"), "40"},
		"the account": {capped("1000", "1000", "25", "1"), "25"},
		"the reserve": {capped("1000", "1000", "1000", "700"), "300"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTopUpWorld(tc.settings)
			w.round(0)
			if all := w.transfers(); len(all) != 1 || !all[0].Amount.Equal(dec(tc.want)) {
				t.Errorf("transfers = %+v, want one of %s", all, tc.want)
			}
		})
	}
}

// The next waits for the venue to show the first, and what is spent today stays
// spent.
func TestASecondTopUpWaitsAndTheDaysCapHolds(t *testing.T) {
	w := newTopUpWorld(capped("10", "15", "1000", "1"))
	w.round(0)
	w.round(2 * time.Second)
	if all := w.transfers(); len(all) != 1 {
		t.Fatalf("%d transfers before the cooldown is over", len(all))
	}
	w.round(2 * time.Minute)
	all := w.transfers()
	if len(all) != 2 || !all[1].Amount.Equal(dec("5")) {
		t.Fatalf("transfers = %+v, want a second of what is left", all)
	}
	for range 5 {
		w.round(2 * time.Minute)
	}
	if all := w.transfers(); len(all) != 2 {
		t.Errorf("%d transfers over the day's cap", len(all))
	}
	// Told once.
	if got := w.blockedReasons(t); !slices.Equal(got, []domain.TopUpBlock{domain.TopUpLegCap}) {
		t.Errorf("told %v", got)
	}
}

func TestNothingIsAddedAndItIsToldOnceWhy(t *testing.T) {
	noCaps := openSettings()
	noCaps.Caps.MarginTopUp.Reserve = decimal.Zero
	switchedOff := openSettings()
	switchedOff.Automatic.MarginTopUp = false
	dryRun := openSettings()
	dryRun.Mode = orderguard.ModeDryRun
	for name, tc := range map[string]struct {
		settings orderguard.Settings
		change   func(w *topUpWorld)
		want     domain.TopUpBlock
	}{
		"the switch is off": {settings: switchedOff, want: domain.TopUpOff},
		"a cap is missing":  {settings: noCaps, want: domain.TopUpCapsNotSet},
		"dry run":           {settings: dryRun, want: domain.TopUpDryRun},
		"nothing free": {settings: openSettings(), want: domain.TopUpNoBalance,
			change: func(w *topUpWorld) { w.v.bybit.balances = []base.Balance{{Currency: "USDT", Free: dec("1")}} }},
		"the balance of another coin": {settings: openSettings(), want: domain.TopUpNoBalance,
			change: func(w *topUpWorld) { w.v.bybit.balances = []base.Balance{{Currency: "USDC", Free: dec("500")}} }},
		"no estimate": {settings: openSettings(), want: domain.TopUpNoEstimate,
			change: func(w *topUpWorld) {
				pos := *w.v.bybit.fetchedPosition
				pos.MaintenanceMargin, pos.Collateral = decimal.Zero, decimal.Zero
				w.v.bybit.fetchedPosition = &pos
			}},
		"cross margin at the venue": {settings: openSettings(), want: domain.TopUpCrossMargin,
			change: func(w *topUpWorld) {
				pos := *w.v.bybit.fetchedPosition
				pos.MarginMode = "cross"
				w.v.bybit.fetchedPosition = &pos
			}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTopUpWorld(tc.settings)
			if tc.change != nil {
				tc.change(w)
			}
			for range 4 {
				w.round(2 * time.Minute)
			}
			if got := w.v.received(); len(got) != 0 {
				t.Errorf("sent %v", got)
			}
			if got := w.transfers(); len(got) != 0 {
				t.Errorf("stored %+v", got)
			}
			if got := w.blockedReasons(t); !slices.Equal(got, []domain.TopUpBlock{tc.want}) {
				t.Errorf("told %v, want %s once", got, tc.want)
			}
		})
	}
}

// A venue that cannot be read is told of once it has lasted.
func TestAVenueThatCannotBeReadIsToldOfAfterAWhile(t *testing.T) {
	w := newTopUpWorld(openSettings())
	w.v.bybit.balanceErr = errors.New("timeout")
	w.round(0)
	if got := w.blockedReasons(t); len(got) != 0 {
		t.Fatalf("told %v at once", got)
	}
	w.round(3 * time.Minute)
	if got := w.blockedReasons(t); !slices.Equal(got, []domain.TopUpBlock{domain.TopUpUnreadable}) {
		t.Errorf("told %v", got)
	}
	// Once it answers, the margin is added.
	w.v.bybit.balanceErr = nil
	w.round(2 * time.Minute)
	if got := w.v.received(); len(got) != 1 {
		t.Errorf("sent %v", got)
	}
}

// The venue's figures decide, not the stored ones that raised the leg.
func TestAFreshReadThatIsFarEnoughSendsNothing(t *testing.T) {
	w := newTopUpWorld(openSettings())
	pos := *w.v.bybit.fetchedPosition
	pos.LiquidationPrice = dec("30000")
	w.v.bybit.fetchedPosition = &pos
	w.round(0)
	w.round(time.Minute)
	if got := w.v.received(); len(got) != 0 {
		t.Errorf("sent %v", got)
	}
	if got := w.blockedReasons(t); len(got) != 0 {
		t.Errorf("told %v", got)
	}
}

// An unknown transfer stops further ones on its leg until the operator has
// looked: switching top-up on again is one way to say so.
func TestAnUnknownTransferStopsTheLeg(t *testing.T) {
	w := newTopUpWorld(openSettings())
	w.v.bybit.onTransfer = func(float64) error { return errors.New("context deadline exceeded") }
	w.round(0)
	for range 3 {
		w.round(2 * time.Hour)
	}
	all := w.transfers()
	if len(all) != 1 || all[0].State != domain.MarginTransferUnknown {
		t.Fatalf("transfers = %+v", all)
	}
	if got := w.blockedReasons(t); !slices.Equal(got, []domain.TopUpBlock{domain.TopUpUnknownTransfer}) {
		t.Errorf("told %v", got)
	}
	if got := w.v.received(); len(got) != 1 {
		t.Errorf("sent %v", got)
	}

	w.v.bybit.onTransfer = nil
	_ = w.tops.SetMarginTopUp(context.Background(), &domain.MarginTopUp{
		PositionID: w.p.ID, UserID: w.p.UserID, TriggerPct: dec("25"), TargetPct: dec("30"),
		SetAt: time.Now().Add(time.Hour),
	})
	w.round(2 * time.Hour)
	if got := w.transfers(); len(got) != 2 || got[1].State != domain.MarginTransferDone {
		t.Errorf("transfers = %+v", got)
	}
}

// A failure is retried later, and longer apart each time. The transfers are dated
// by the real clock, and only the topper's moves.
func TestAFailedTopUpBacksOff(t *testing.T) {
	w := newTopUpWorld(openSettings())
	w.v.bybit.onTransfer = func(float64) error { return base.ErrOrderRejected }
	sent := func(want int, when string) {
		t.Helper()
		if got := w.v.received(); len(got) != want {
			t.Fatalf("%s: sent %v, want %d", when, got, want)
		}
	}
	w.round(0)
	sent(1, "at first")
	w.round(2 * time.Minute)
	sent(1, "2 minutes on")
	w.round(5 * time.Minute)
	sent(2, "past the first back-off")
	// One minute later, 8 after the failure: over 5 and under 10.
	w.round(time.Minute)
	sent(2, "within the second back-off")
	w.round(3 * time.Minute)
	sent(3, "past the second back-off")
}

// A restart reads what was told and what was spent, and repeats neither.
func TestARestartRepeatsNothing(t *testing.T) {
	w := newTopUpWorld(capped("10", "10", "1000", "1"))
	w.round(0)
	w.round(2 * time.Minute)
	w.u = newTopper(w.tr)
	w.u.now = func() time.Time { return w.now }
	w.round(2 * time.Minute)
	if got := w.v.received(); len(got) != 1 {
		t.Errorf("sent %v", got)
	}
	if got := w.blockedReasons(t); len(got) != 1 {
		t.Errorf("told %v", got)
	}
}

func TestOnlyALegThatOptedInAndNeedsItIsTouched(t *testing.T) {
	for name, change := range map[string]func(w *topUpWorld){
		"switched off": func(w *topUpWorld) {
			_, _ = w.tops.DeleteMarginTopUp(context.Background(), w.p.UserID, w.p.ID)
		},
		"over its trigger": func(w *topUpWorld) { w.p.LongLiquidationPrice = dec("30000") },
		"closing":          func(w *topUpWorld) { w.p.Status = domain.PositionStatusClosing },
		"changing size":    func(w *topUpWorld) { w.tr.held.Store(w.p.ID, true) },
		"on cross margin":  func(w *topUpWorld) { w.p.LongMarginMode = "cross" },
		"no liquidation price": func(w *topUpWorld) {
			w.p.LongLiquidationPrice = decimal.Zero
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTopUpWorld(openSettings())
			change(w)
			w.round(0)
			w.round(time.Hour)
			if got := w.v.received(); len(got) != 0 {
				t.Errorf("sent %v", got)
			}
		})
	}
}

// Without the guard's approval of that call, a top-up's path moves nothing.
func TestTheGuardRefusesATopUpNobodyApproved(t *testing.T) {
	w := newTopUpWorld(openSettings())
	ex, err := w.tr.marginExchange(context.Background(), w.p, "long")
	if err != nil {
		t.Fatal(err)
	}
	ctx := orderguard.WithPath(context.Background(), orderguard.PathMarginTopUp)
	err = ex.TransferIsolatedMargin(ctx, w.p.Symbol, domain.PositionSideLong, 5)
	if r, ok := orderguard.AsRefusal(err); !ok || r.Rule != orderguard.RuleNotApproved {
		t.Errorf("err = %v", err)
	}
	if got := w.v.received(); len(got) != 0 || strings.Contains(strings.Join(got, " "), "transfer") {
		t.Errorf("sent %v", got)
	}
}
