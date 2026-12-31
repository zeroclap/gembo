package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/marginclose"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// Closing a pair before a venue takes a leg (issue #379): when both legs are
// closed, and what is told when they are not.

// legAt is a leg as a venue states it.
func legAt(contracts, mark, liquidation string) *base.ExchangePosition {
	pos := venueHolds(contracts)
	pos.MarkPrice, pos.LiquidationPrice = dec(mark), dec(liquidation)
	return pos
}

// nearTaken is an open position that both venues hold, whose long leg is 5%
// from liquidation and whose short leg is far from it.
func nearTaken(v venues) *domain.Position {
	v.bybit.fetchedPosition = legAt("0.1", "50000", "47500")
	v.okx.fetchedPosition = legAt("0.1", "50000", "75000")
	return heldPosition(domain.PositionStatusOpen)
}

// closeAt switches closing in time on for p, set an hour ago.
func closeAt(tr *Trader, ps *mockPositionStore, p *domain.Position, level string) *storetest.MarginCloses {
	closes := &storetest.MarginCloses{Events: ps.AppendDealEvents}
	_ = closes.SetMarginClose(context.Background(), &domain.MarginClose{
		PositionID: p.ID, UserID: p.UserID, ClosePct: dec(level), SetAt: time.Now().Add(-time.Hour),
	})
	tr.closes = closes
	return closes
}

// closeWorld is a trader with a leg due to be closed, and a closer whose clock
// the test moves.
type closeWorld struct {
	tr     *Trader
	ps     *mockPositionStore
	v      venues
	p      *domain.Position
	closes *storetest.MarginCloses
	c      *closer
	now    time.Time
}

func newCloseWorld(settings orderguard.Settings, exchanges ...func(v venues) []base.PrivateExchange) *closeWorld {
	ps, v := newMockPositionStore(), newVenues()
	p := nearTaken(v)
	ps.positions[p.ID] = p
	registered := []base.PrivateExchange{v.bybit, v.okx}
	if len(exchanges) > 0 {
		registered = exchanges[0](v)
	}
	tr := newTestTrader(ps, registered...)
	tr.cfg.MarginMode = "isolated"
	setGuard(tr, settings)
	w := &closeWorld{tr: tr, ps: ps, v: v, p: p, closes: closeAt(tr, ps, p, "8"), now: time.Now()}
	w.c = newCloser(tr)
	w.c.now = func() time.Time { return w.now }
	return w
}

// round looks at the legs once, after a time, waits for what it started and
// carries out what was asked for, as the executor would.
func (w *closeWorld) round(after time.Duration) {
	w.look(after)
	w.tr.closeUrgent()
}

func (w *closeWorld) look(after time.Duration) {
	w.now = w.now.Add(after)
	w.c.check(context.Background())
	w.c.wg.Wait()
}

func (w *closeWorld) told(t *testing.T) []domain.CloseBlock {
	t.Helper()
	w.ps.mu.Lock()
	defer w.ps.mu.Unlock()
	var out []domain.CloseBlock
	for _, e := range w.ps.events {
		if e.Kind != domain.EventMarginCloseBlocked {
			continue
		}
		var b domain.MarginCloseBlockedEvent
		if err := json.Unmarshal(e.Payload, &b); err != nil {
			t.Fatal(err)
		}
		out = append(out, b.Reason)
	}
	return out
}

func (w *closeWorld) position() domain.Position {
	w.ps.mu.Lock()
	defer w.ps.mu.Unlock()
	return *w.ps.positions[w.p.ID]
}

// unreadableVenue is a venue whose position cannot be read.
type unreadableVenue struct{ *mockTradingExchange }

func (unreadableVenue) FetchPosition(context.Context, string) (*base.ExchangePosition, error) {
	return nil, errors.New("GET https://api.example/positions?listenKey=secret: timeout")
}

func TestALegAtItsLevelClosesBothLegs(t *testing.T) {
	w := newCloseWorld(openSettings())
	w.round(0)

	if got := w.v.received(); !slices.Equal(got, []string{"bybit sell", "okx buy"}) {
		t.Fatalf("sent %v", got)
	}
	got := w.position()
	if got.Status != domain.PositionStatusClosed || got.CloseReason != domain.CloseReasonLiquidationRisk {
		t.Errorf("status %s, reason %s", got.Status, got.CloseReason)
	}
	var requested domain.CloseRequestedEvent
	for _, e := range w.ps.events {
		if e.Kind == domain.EventCloseRequested {
			if err := json.Unmarshal(e.Payload, &requested); err != nil {
				t.Fatal(err)
			}
		}
	}
	trigger := requested.Exit.Trigger
	if trigger.Rule != domain.TriggerLiquidationRisk || !trigger.Observed.Equal(dec("5")) ||
		!trigger.Threshold.Equal(dec("8")) {
		t.Errorf("trigger = %+v", trigger)
	}
}

// A second look before the executor has taken the close asks for nothing more.
func TestACloseIsAskedForOnce(t *testing.T) {
	w := newCloseWorld(openSettings())
	w.look(0)
	w.look(time.Minute)
	w.look(time.Minute)
	if got := len(w.tr.urgent); got != 1 {
		t.Fatalf("%d closes waiting", got)
	}
	w.tr.closeUrgent()
	w.round(time.Minute)
	if got := w.v.received(); len(got) != 2 {
		t.Errorf("sent %v", got)
	}
}

func TestNothingIsClosedWithoutTheOptInOrFromFar(t *testing.T) {
	for name, change := range map[string]func(w *closeWorld){
		"no opt-in": func(w *closeWorld) {
			_, _ = w.closes.DeleteMarginClose(context.Background(), w.p.UserID, w.p.ID)
		},
		"over the level": func(w *closeWorld) { w.v.bybit.fetchedPosition = legAt("0.1", "50000", "45000") },
		"no liquidation price": func(w *closeWorld) {
			w.v.bybit.fetchedPosition = legAt("0.1", "50000", "0")
		},
		"no price": func(w *closeWorld) { w.v.bybit.fetchedPosition = legAt("0.1", "0", "47500") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newCloseWorld(openSettings())
			change(w)
			for range 3 {
				w.round(time.Minute)
			}
			if got := w.v.received(); len(got) != 0 {
				t.Errorf("sent %v", got)
			}
			if told := w.told(t); len(told) != 0 {
				t.Errorf("told %v", told)
			}
		})
	}
}

// The guard's switches hold the close, which is told once. The kill switch does
// not: a close only reduces.
func TestASwitchedOffCloseIsToldOnce(t *testing.T) {
	switchedOff := openSettings()
	switchedOff.Automatic.MarginClose = false
	off := openSettings()
	off.Mode = orderguard.ModeOff
	dryRun := openSettings()
	dryRun.Mode = orderguard.ModeDryRun
	for name, tc := range map[string]struct {
		settings orderguard.Settings
		why      domain.CloseBlock
		dryRuns  int
	}{
		"the switch": {switchedOff, domain.CloseBlockOff, 0},
		"mode off":   {off, domain.CloseBlockOff, 0},
		"dry run":    {dryRun, domain.CloseBlockDryRun, 2},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCloseWorld(tc.settings)
			for range 5 {
				w.round(time.Minute)
			}
			if got := w.v.received(); len(got) != 0 {
				t.Errorf("sent %v", got)
			}
			if got := w.told(t); !slices.Equal(got, []domain.CloseBlock{tc.why}) {
				t.Errorf("told %v, want %v", got, tc.why)
			}
			var recorded int
			for _, o := range w.ps.orders {
				if o.Status == dryRunStatus {
					recorded++
				}
			}
			if recorded != tc.dryRuns {
				t.Errorf("%d dry-run records, want %d", recorded, tc.dryRuns)
			}
			if got := w.position(); got.Status != domain.PositionStatusOpen {
				t.Errorf("status %s", got.Status)
			}
		})
	}
}

// One leg is never closed by itself, and a venue that cannot be read is told of
// only after a while.
func TestNeitherLegIsClosedWithoutTheOther(t *testing.T) {
	t.Run("the other cannot be read", func(t *testing.T) {
		w := newCloseWorld(openSettings(), func(v venues) []base.PrivateExchange {
			return []base.PrivateExchange{v.bybit, unreadableVenue{v.okx}}
		})
		w.round(0)
		if told := w.told(t); len(told) != 0 {
			t.Fatalf("told %v at once", told)
		}
		w.round(marginclose.UnreadableGrace)
		w.round(time.Minute)
		if got := w.v.received(); len(got) != 0 {
			t.Errorf("sent %v", got)
		}
		if got := w.told(t); !slices.Equal(got, []domain.CloseBlock{domain.CloseBlockUnreadable}) {
			t.Errorf("told %v", got)
		}
		// What a venue's error names may hold a secret.
		for _, e := range w.ps.events {
			if strings.Contains(string(e.Payload), "listenKey=secret") {
				t.Errorf("payload %s", e.Payload)
			}
		}
	})
	t.Run("the leg itself cannot be read", func(t *testing.T) {
		w := newCloseWorld(openSettings(), func(v venues) []base.PrivateExchange {
			return []base.PrivateExchange{unreadableVenue{v.bybit}, v.okx}
		})
		// The figures stored put it at its level.
		w.p.LongMarkPrice, w.p.LongLiquidationPrice = dec("50000"), dec("47500")
		w.round(0)
		w.round(marginclose.UnreadableGrace)
		if got := w.v.received(); len(got) != 0 {
			t.Errorf("sent %v", got)
		}
		if got := w.told(t); !slices.Equal(got, []domain.CloseBlock{domain.CloseBlockUnreadable}) {
			t.Errorf("told %v", got)
		}
	})
	for name, change := range map[string]func(w *closeWorld){
		"the venue holds nothing on the other": func(w *closeWorld) { w.v.okx.fetchedPosition = nil },
		"gembo records one leg":                func(w *closeWorld) { w.p.ShortFilledBaseQty, w.p.ShortFilledQty = dec("0"), dec("0") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newCloseWorld(openSettings())
			change(w)
			w.round(0)
			w.round(time.Minute)
			if got := w.v.received(); len(got) != 0 {
				t.Errorf("sent %v", got)
			}
			if got := w.told(t); !slices.Equal(got, []domain.CloseBlock{domain.CloseBlockOneLeg}) {
				t.Errorf("told %v", got)
			}
		})
	}
}

// A quote alone has to stay past the level; the venue's own mark does not.
func TestAQuoteAloneIsLookedAtAgain(t *testing.T) {
	w := newCloseWorld(openSettings())
	// The mark is 10% from liquidation, the bid 6.25%.
	w.v.bybit.fetchedPosition = legAt("0.1", "50000", "45000")
	w.p.LongLiquidationPrice = dec("45000")
	quote := func() {
		w.tr.marketStore.(*mockMarketStore).setQuote("bybit", w.p.Symbol, dec("48000"), dec("48010"),
			time.Since(w.now))
	}
	for _, after := range []time.Duration{0, time.Second, time.Second} {
		w.now = w.now.Add(after)
		quote()
		w.round(0)
	}
	if got := w.v.received(); len(got) != 0 {
		t.Fatalf("sent %v on a quote seen for %s", got, 2*time.Second)
	}
	w.now = w.now.Add(marginclose.ConfirmFor)
	quote()
	w.round(0)
	if got := w.v.received(); !slices.Equal(got, []string{"bybit sell", "okx buy"}) {
		t.Errorf("sent %v", got)
	}
}

// Margin on its way may be what puts the leg out of reach, so it is waited for,
// and not for ever.
func TestATransferUnderWayIsWaitedFor(t *testing.T) {
	w := newCloseWorld(openSettings())
	transfers := w.tr.margins.(*storetest.MarginTransfers)
	transfers.Add(domain.MarginTransfer{
		ID: "t", UserID: w.p.UserID, PositionID: w.p.ID, Leg: "long", Coin: "USDT", Amount: dec("5"),
		State: domain.MarginTransferSending, RequestedAt: w.now,
	})
	w.round(0)
	w.round(marginclose.TransferGrace / 2)
	if got := w.v.received(); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}
	w.round(marginclose.TransferGrace)
	if got := w.v.received(); len(got) != 2 {
		t.Errorf("sent %v", got)
	}
}

func TestACloseThatFailedIsNotSentAgain(t *testing.T) {
	w := newCloseWorld(openSettings())
	w.p.CloseReason = domain.CloseReasonFailed
	w.round(0)
	w.round(time.Minute)
	if got := w.v.received(); len(got) != 0 {
		t.Errorf("sent %v", got)
	}
	if got := w.told(t); !slices.Equal(got, []domain.CloseBlock{domain.CloseBlockCloseFailed}) {
		t.Errorf("told %v", got)
	}
}

// The close does not wait for the portions of an open that is running.
func TestACloseForLiquidationRiskGoesBetweenTheStepsOfAnOpen(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	opening := pendingPosition("opening", domain.SizeTypeQuantity, "0.02", "0.01", 2)
	taken := heldPosition(domain.PositionStatusClosing)
	taken.CloseReason = domain.CloseReasonLiquidationRisk
	ps.positions[opening.ID], ps.positions[taken.ID] = opening, taken
	var tr *Trader
	var once sync.Once
	long := beforeOrderExchange{v.bybit, func() error {
		once.Do(func() {
			tr.urgent <- urgentClose{userID: taken.UserID, positionID: taken.ID, decidedAt: time.Now()}
		})
		return nil
	}}
	tr = newTestTrader(ps, long, v.okx)
	setGuard(tr, openSettings())

	if err := tr.executeOpen(context.Background(), opening.UserID, opening.ID); err != nil {
		t.Fatalf("executeOpen: %v", err)
	}

	var sides []string
	for _, o := range v.bybit.createdOrders {
		sides = append(sides, string(o.side))
	}
	// The first portion, the close of the other position, the second portion.
	if !slices.Equal(sides, []string{"buy", "sell", "buy"}) {
		t.Errorf("bybit received %v", sides)
	}
	if got := ps.positions[taken.ID].Status; got != domain.PositionStatusClosed {
		t.Errorf("status %s", got)
	}
}

// What a restart takes up is closed under the same path as before it.
func TestAClosingPositionKeepsItsPath(t *testing.T) {
	if got := closePath(domain.CloseReasonLiquidationRisk); got != orderguard.PathMarginClose {
		t.Errorf("path %s", got)
	}
}
