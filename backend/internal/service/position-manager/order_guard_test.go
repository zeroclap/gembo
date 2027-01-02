package positionmanager

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// These tests are for issue #66: every path that sends an order or a margin call
// goes through the order guard.

// venues is the two fake venues of a test.
type venues struct{ bybit, okx *mockTradingExchange }

func newVenues() venues {
	return venues{bybit: &mockTradingExchange{id: "bybit"}, okx: &mockTradingExchange{id: "okx"}}
}

// received is what reached either venue.
func (v venues) received() []string {
	var out []string
	for _, m := range []*mockTradingExchange{v.bybit, v.okx} {
		m.mu.Lock()
		for _, o := range m.createdOrders {
			out = append(out, m.id+" "+string(o.side))
		}
		for _, c := range m.marginCalls {
			out = append(out, m.id+" "+c)
		}
		m.mu.Unlock()
	}
	return out
}

// guardedTrader sets the margin mode, so that opening sends margin settings too.
func guardedTrader(ps *mockPositionStore, v venues, settings orderguard.Settings) (*Trader, *guardState) {
	tr := newTestTrader(ps, v.bybit, v.okx)
	tr.cfg.MarginMode = "isolated"
	return tr, setGuard(tr, settings)
}

// heldPosition is open, with 0.1 on each leg.
func heldPosition(status domain.PositionStatus) *domain.Position {
	p := newOpenPosition()
	p.Status = status
	p.LongContractSize, p.ShortContractSize = dec("1"), dec("1")
	p.LongFilledBaseQty, p.ShortFilledBaseQty = dec("0.1"), dec("0.1")
	p.RequestedBaseQty = dec("0.1")
	return p
}

// stuckOpening has been "opening" for long enough for reconciliation to act.
func stuckOpening() *domain.Position {
	return &domain.Position{
		ID: "stuck", UserID: "test-user-id", Symbol: limitsSymbol, Status: domain.PositionStatusOpening,
		LongExchangeID: "bybit", ShortExchangeID: "okx",
		CreatedAt: time.Now().Add(-10 * time.Minute),
	}
}

func venueHolds(contracts string) *base.ExchangePosition {
	return &base.ExchangePosition{Symbol: limitsSymbol, Contracts: dec(contracts), EntryPrice: dec("50000")}
}

func eventOn(exchangeID, contracts string) *domain.ExchangePositionEvent {
	return &domain.ExchangePositionEvent{
		ExchangeID: exchangeID, Symbol: limitsSymbol, Contracts: dec(contracts), UserID: "test-user-id",
	}
}

// traced is the events a path leaves: when what it does goes through, and when
// the guard refuses it (mode off, dry_run, the kill switch, its switch). A stale
// feed holds a streamFed path with one feed_held for each leg. noticed are
// written first whatever is then done: what the path saw.
type traced struct{ sent, refused, noticed []domain.DealEventKind }

func kinds(k ...domain.DealEventKind) []domain.DealEventKind { return k }

// orderPath is one way an order or a margin call comes to be sent.
type orderPath struct {
	name string
	// increases is that it opens or increases exposure, so the kill switch and
	// the caps hold it back.
	increases bool
	// switches are the automatic paths it needs.
	switches []orderguard.Path
	// streamFed is that it is decided from the position feed, so that a feed that
	// is not current holds it back (issue #68). The paths an operator asks for,
	// and what reconciliation does from its own reads, are not.
	streamFed bool
	// depthChecked is that it opens a position, so that the position's max
	// impact is checked against both books before its orders (issue #177). No
	// other path reads a book.
	depthChecked bool
	// records is that dry_run writes down the orders it would have sent.
	records bool
	// waits is that it enters a deal that waits (issue #216): what setup returns
	// is the open the deal asks for, and there is no position until it is sent.
	// A refusal leaves the deal armed and says why on its timeline.
	waits bool
	// arm gives the trader what the path starts from beside its position: the
	// work order of an entry or exit by rules (issue #362). A refusal of one is
	// told on the order.
	arm func(tr *Trader, ps *mockPositionStore, p *domain.Position)
	// readsBooks is that an exit rule reads both books for the size it would
	// send (issue #362): at a thin book it does not hold, and nothing is sent.
	readsBooks bool
	// silent is that a refusal leaves nothing on the position.
	silent bool
	// traced is the events the path leaves on the deal, in order (issue #210).
	traced traced
	setup  func(v venues) *domain.Position
	run    func(t *testing.T, tr *Trader, p *domain.Position)
}

func resize(action string) func(*testing.T, *Trader, *domain.Position) {
	return func(_ *testing.T, tr *Trader, p *domain.Position) {
		_ = tr.executeResize(context.Background(), p.UserID, domain.PositionSizeSignal{
			PositionID: p.ID, Action: action, DeltaBaseQty: dec("0.05"),
		})
	}
}

var orderPaths = []orderPath{
	{
		name: "open", increases: true, records: true, depthChecked: true,
		traced: traced{sent: kinds(domain.EventOpening, domain.EventStep, domain.EventOpened), refused: kinds(domain.EventOpening, domain.EventNotSent, domain.EventFailed)},
		setup: func(venues) *domain.Position {
			return pendingPosition("open", domain.SizeTypeQuantity, "0.01", "", 0)
		},
		run: func(_ *testing.T, tr *Trader, p *domain.Position) {
			_ = tr.executeOpen(context.Background(), p.UserID, p.ID)
		},
	},
	{
		name: "stepped open", increases: true, records: true, depthChecked: true,
		traced: traced{sent: kinds(domain.EventOpening, domain.EventStep, domain.EventStep, domain.EventOpened), refused: kinds(domain.EventOpening, domain.EventNotSent, domain.EventFailed)},
		setup: func(venues) *domain.Position {
			return pendingPosition("stepped", domain.SizeTypeQuantity, "0.02", "0.01", 2)
		},
		run: func(_ *testing.T, tr *Trader, p *domain.Position) {
			_ = tr.executeOpen(context.Background(), p.UserID, p.ID)
		},
	},
	{
		name: "close", records: true,
		traced: traced{sent: kinds(domain.EventClosed), refused: kinds(domain.EventNotSent, domain.EventCloseNotSent)},
		setup:  func(venues) *domain.Position { return heldPosition(domain.PositionStatusClosing) },
		run: func(_ *testing.T, tr *Trader, p *domain.Position) {
			_ = tr.executeClose(context.Background(), p.UserID, p.ID)
		},
	},
	{
		name: "rollback of a half-filled open", silent: true,
		traced: traced{sent: kinds(domain.EventRollback), refused: kinds(domain.EventRollback)},
		setup:  func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpening) },
		run: func(t *testing.T, tr *Trader, p *domain.Position) {
			ctx := operatorCtx()
			long, err := tr.tradingExchangeForLeg(ctx, p, "long")
			if err != nil {
				t.Fatal(err)
			}
			short, err := tr.tradingExchangeForLeg(ctx, p, "short")
			if err != nil {
				t.Fatal(err)
			}
			filled := orderIntent(p, "long", "open", dec("0.1"))
			filled.Status, filled.FilledQty, filled.AveragePrice = "closed", dec("0.1"), dec("50000")
			none := orderIntent(p, "short", "open", dec("0.1"))
			none.Status = "failed"
			// The events go to the write that ends the open, which is not part
			// of this path.
			_, events, _ := tr.attemptRollback(ctx, p, &openLeg{exch: long, order: &filled}, &openLeg{exch: short, order: &none})
			tr.appendEvents(ctx, events...)
		},
	},
	{
		name: "auto-close", streamFed: true, records: true, switches: []orderguard.Path{orderguard.PathAutoClose},
		traced: traced{sent: kinds(domain.EventCloseRequested, domain.EventClosed), refused: kinds(domain.EventNotSent),
			noticed: kinds(domain.EventLegLost)},
		setup: func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		run: func(_ *testing.T, tr *Trader, _ *domain.Position) {
			_ = tr.handlePositionEvent(context.Background(), eventOn("bybit", "0"))
		},
	},
	{
		name: "rebalance", streamFed: true, records: true, switches: []orderguard.Path{orderguard.PathRebalance},
		traced: traced{sent: kinds(domain.EventRebalanced), refused: kinds(domain.EventNotSent),
			noticed: kinds(domain.EventLegLost)},
		setup: func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		run: func(_ *testing.T, tr *Trader, _ *domain.Position) {
			_ = tr.handlePositionEvent(context.Background(), eventOn("bybit", "0.05"))
		},
	},
	{
		name: "armed entry", increases: true, waits: true, streamFed: true, depthChecked: true,
		switches: []orderguard.Path{orderguard.PathArmedEntry},
		traced:   traced{sent: kinds(domain.EventTriggered, domain.EventOpening, domain.EventStep, domain.EventOpened), refused: kinds(domain.EventNotSent)},
		setup: func(venues) *domain.Position {
			return pendingPosition("armed", domain.SizeTypeQuantity, "0.01", "", 0)
		},
		run: runArmed,
	},
	{
		name: "armed stepped entry", increases: true, waits: true, streamFed: true, depthChecked: true,
		switches: []orderguard.Path{orderguard.PathArmedEntry},
		traced:   traced{sent: kinds(domain.EventTriggered, domain.EventOpening, domain.EventStep, domain.EventStep, domain.EventOpened), refused: kinds(domain.EventNotSent)},
		setup: func(venues) *domain.Position {
			return pendingPosition("armed-steps", domain.SizeTypeQuantity, "0.02", "0.01", 2)
		},
		run: runArmed,
	},
	{
		// The evaluator watches the deal's pair, and finds its offer written
		// without the tick: the same entry, handed to the executor (issue #252).
		name: "armed entry on an offer", increases: true, waits: true, streamFed: true, depthChecked: true,
		switches: []orderguard.Path{orderguard.PathArmedEntry},
		traced:   traced{sent: kinds(domain.EventTriggered, domain.EventOpening, domain.EventStep, domain.EventOpened), refused: kinds(domain.EventNotSent)},
		setup: func(venues) *domain.Position {
			return pendingPosition("armed-offer", domain.SizeTypeQuantity, "0.01", "", 0)
		},
		run: runArmedOnOffer,
	},
	{
		name: "spread monitor", streamFed: true, records: true, switches: []orderguard.Path{orderguard.PathSpreadMonitor},
		traced: traced{sent: kinds(domain.EventCloseRequested, domain.EventClosed), refused: kinds(domain.EventNotSent)},
		setup:  func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		run: func(_ *testing.T, tr *Trader, p *domain.Position) {
			newSpreadMonitor(tr, tr.marketStore).triggerClose(context.Background(), p, domain.CloseReasonStopLoss, domain.ExitSnapshot{})
			// What the executor does with the signal; it skips a position that
			// the monitor did not mark closing.
			_ = tr.executeClose(context.Background(), p.UserID, p.ID)
		},
	},
	{
		// The monitor reads a quote of a leg and closes the position as the poll
		// would, which is the same close (issue #251).
		name: "spread monitor on a quote", streamFed: true, records: true, switches: []orderguard.Path{orderguard.PathSpreadMonitor},
		traced: traced{sent: kinds(domain.EventCloseRequested, domain.EventClosed), refused: kinds(domain.EventNotSent)},
		setup: func(venues) *domain.Position {
			p := heldPosition(domain.PositionStatusOpen)
			p.ArbitrageType, p.TargetSpreadPct = domain.ArbitrageTypeSpread, dec("0.5")
			return p
		},
		run: func(_ *testing.T, tr *Trader, p *domain.Position) {
			market := tr.marketStore.(*mockMarketStore)
			market.setTicker(p.LongExchangeID, p.Symbol, dec("50000"), dec("50010"))
			market.setTicker(p.ShortExchangeID, p.Symbol, dec("50000"), dec("50010")) // the target is met
			monitor := newSpreadMonitor(tr, tr.marketStore)
			monitor.apply(context.Background(), *p)
			monitor.quote(rediskey.TickerSymbolPubSub(p.ShortExchangeID, p.Symbol))
			monitor.evaluateQuoted(context.Background())
			_ = tr.executeClose(context.Background(), p.UserID, p.ID)
		},
	},
	{
		name: "reconcile auto-close", records: true,
		traced: traced{sent: kinds(domain.EventCloseRequested, domain.EventClosed), refused: kinds(domain.EventNotSent),
			noticed: kinds(domain.EventLegLost)},
		switches: []orderguard.Path{orderguard.PathReconcile, orderguard.PathAutoClose},
		setup: func(v venues) *domain.Position {
			v.bybit.fetchedPosition, v.okx.fetchedPosition = venueHolds("0"), venueHolds("0.1")
			return heldPosition(domain.PositionStatusOpen)
		},
		run: func(_ *testing.T, tr *Trader, _ *domain.Position) {
			_ = tr.reconcileOpenPositions(context.Background())
		},
	},
	{
		name: "reconcile rollback of a lone leg", records: true,
		traced:   traced{sent: kinds(domain.EventRollback, domain.EventFailed), refused: kinds(domain.EventNotSent)},
		switches: []orderguard.Path{orderguard.PathReconcile},
		setup: func(v venues) *domain.Position {
			v.bybit.fetchedPosition = venueHolds("0.1")
			return stuckOpening()
		},
		run: func(_ *testing.T, tr *Trader, _ *domain.Position) {
			_ = tr.recoverStuckOpening(context.Background())
		},
	},
	{
		name: "reconcile of unequal legs", increases: true, records: true,
		traced:   traced{sent: kinds(domain.EventOpened), refused: kinds(domain.EventNotSent, domain.EventOpened)},
		switches: []orderguard.Path{orderguard.PathReconcile},
		setup: func(v venues) *domain.Position {
			v.bybit.fetchedPosition, v.okx.fetchedPosition = venueHolds("0.1"), venueHolds("0.07")
			return stuckOpening()
		},
		run: func(_ *testing.T, tr *Trader, _ *domain.Position) {
			_ = tr.recoverStuckOpening(context.Background())
		},
	},
	{
		name: "reconcile of a stuck close", records: true,
		traced:   traced{sent: kinds(domain.EventClosed), refused: kinds(domain.EventNotSent, domain.EventCloseNotSent)},
		switches: []orderguard.Path{orderguard.PathReconcile},
		setup:    func(venues) *domain.Position { return heldPosition(domain.PositionStatusClosing) },
		run: func(_ *testing.T, tr *Trader, _ *domain.Position) {
			_ = tr.recoverStuckClosing(context.Background())
		},
	},
	{
		name: "size increase", increases: true, records: true,
		traced: traced{sent: kinds(domain.EventSizeChanged), refused: kinds(domain.EventNotSent, domain.EventSizeFailed)},
		setup:  func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		run:    resize(domain.SizeActionIncrease),
	},
	{
		name: "size reduce", records: true,
		traced: traced{sent: kinds(domain.EventSizeChanged), refused: kinds(domain.EventNotSent, domain.EventSizeFailed)},
		setup:  func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		run:    resize(domain.SizeActionReduce),
	},
	{
		name: "rule entry, first chunk", increases: true, waits: true, streamFed: true, depthChecked: true,
		switches: []orderguard.Path{orderguard.PathArmedEntry},
		traced: traced{sent: kinds(domain.EventTriggered, domain.EventOpening, domain.EventStep, domain.EventOpened),
			refused: kinds(domain.EventWorkHeld)},
		setup: func(venues) *domain.Position {
			return pendingPosition("rule-first", domain.SizeTypeQuantity, "0.02", "", 0)
		},
		arm: armFirstChunk,
		run: runWorkOrder,
	},
	{
		name: "rule entry, later chunk", increases: true, records: true, streamFed: true, depthChecked: true,
		switches: []orderguard.Path{orderguard.PathArmedEntry},
		traced: traced{sent: kinds(domain.EventWorkChunk, domain.EventSizeChanged),
			refused: kinds(domain.EventWorkHeld)},
		setup: func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		arm:   armLaterChunk,
		run:   runWorkOrder,
	},
	{
		name: "exit rule, a chunk", records: true, streamFed: true, readsBooks: true,
		switches: []orderguard.Path{orderguard.PathExitOrder},
		traced: traced{sent: kinds(domain.EventWorkChunk, domain.EventSizeChanged),
			refused: kinds(domain.EventWorkHeld)},
		setup: func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		arm:   armExit(func(x *domain.ExitTerms) { x.ChunkSize = dec("0.05") }),
		run:   runWorkOrder,
	},
	{
		name: "exit rule, all at once", records: true, streamFed: true, readsBooks: true,
		switches: []orderguard.Path{orderguard.PathExitOrder},
		traced: traced{sent: kinds(domain.EventCloseRequested, domain.EventWorkChunk, domain.EventClosed),
			refused: kinds(domain.EventWorkHeld)},
		setup: func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		arm:   armExit(nil),
		run:   runWorkOrder,
	},
	{
		name: "exit stop-loss", records: true, streamFed: true,
		switches: []orderguard.Path{orderguard.PathExitOrder},
		traced: traced{sent: kinds(domain.EventCloseRequested, domain.EventWorkChunk, domain.EventClosed),
			refused: kinds(domain.EventWorkHeld)},
		setup: func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		arm: armExit(func(x *domain.ExitTerms) {
			x.StopLossSpreadPct = dec("1")
		}),
		run: func(t *testing.T, tr *Trader, p *domain.Position) {
			quoteVenues(tr, "49999", "50001", "50799", "50801")
			runWorkOrder(t, tr, p)
		},
	},
	{
		// The second chunk was out when the process stopped, and only its long
		// leg filled.
		name: "recovery of an unequal chunk", records: true,
		switches: []orderguard.Path{orderguard.PathReconcile, orderguard.PathArmedEntry},
		traced: traced{sent: kinds(domain.EventSizeChanged, domain.EventWorkEnded),
			refused: kinds(domain.EventNotSent, domain.EventWorkEnded)},
		setup: func(venues) *domain.Position { return heldPosition(domain.PositionStatusOpen) },
		arm:   armInterrupted,
		run: func(t *testing.T, tr *Trader, _ *domain.Position) {
			if err := tr.recoverWorkOrders(context.Background()); err != nil {
				t.Fatal(err)
			}
		},
	},
	{
		name:   "margin transfer",
		traced: traced{sent: kinds(domain.EventMarginDone), refused: kinds(domain.EventNotSent, domain.EventMarginFailed)},
		setup: func(v venues) *domain.Position {
			v.bybit.fetchedPosition = venueHolds("0.1")
			v.bybit.fetchedPosition.Collateral = dec("100")
			return heldPosition(domain.PositionStatusOpen)
		},
		run: func(_ *testing.T, tr *Trader, p *domain.Position) {
			_ = tr.executeMargin(context.Background(), p.UserID, askedTransfer(tr, p, "5"))
		},
	},
	{
		name: "automatic margin top-up", switches: []orderguard.Path{orderguard.PathMarginTopUp},
		traced: traced{
			sent:    kinds(domain.EventMarginRequest, domain.EventMarginDone),
			refused: kinds(domain.EventMarginBlocked),
		},
		setup: nearLiquidation,
		arm:   func(tr *Trader, ps *mockPositionStore, p *domain.Position) { optIn(tr, ps, p, "25", "30") },
		run: func(_ *testing.T, tr *Trader, _ *domain.Position) {
			u := newTopper(tr)
			u.check(context.Background())
			u.wg.Wait()
		},
	},
	{
		name: "close before a liquidation", records: true, switches: []orderguard.Path{orderguard.PathMarginClose},
		traced: traced{
			sent:    kinds(domain.EventCloseRequested, domain.EventClosed),
			refused: kinds(domain.EventMarginCloseBlocked),
		},
		setup: nearTaken,
		arm:   func(tr *Trader, ps *mockPositionStore, p *domain.Position) { closeAt(tr, ps, p, "8") },
		run: func(_ *testing.T, tr *Trader, _ *domain.Position) {
			c := newCloser(tr)
			c.check(context.Background())
			c.wg.Wait()
			// What the executor does with what was asked for.
			tr.closeUrgent()
		},
	},
}

type outcome struct {
	received []string
	position domain.Position
	dryRuns  int
	events   []domain.DealEvent
	// said is where a refusal is told: the error on the position, or, of a deal
	// that has none, the detail of its last not_sent event.
	said string
	// deal is the deal of a path that waits, as it was left.
	deal domain.Deal
}

// preparePath is a trader with what a path starts from.
func preparePath(path orderPath, ps *mockPositionStore, v venues, settings orderguard.Settings) (*Trader, *guardState, *domain.Position) {
	p := path.setup(v)
	if !path.waits {
		ps.positions[p.ID] = p
	}
	tr, state := guardedTrader(ps, v, settings)
	switch {
	case path.arm != nil:
		path.arm(tr, ps, p)
	case path.waits:
		armFor(tr, ps, p)
	}
	return tr, state, p
}

// runPath runs one order path under the guard settings. tweaks change the trader
// before the path runs.
func runPath(t *testing.T, path orderPath, settings orderguard.Settings, halted bool, tweaks ...func(*Trader)) outcome {
	t.Helper()
	ps, v := newMockPositionStore(), newVenues()
	tr, state, p := preparePath(path, ps, v, settings)
	if halted {
		state.kill = domain.KillSwitch{Halted: true, Reason: "test", Since: time.Now()}
	}
	for _, tweak := range tweaks {
		tweak(tr)
	}
	path.run(t, tr, p)

	ps.mu.Lock()
	defer ps.mu.Unlock()
	out := outcome{received: v.received(), events: slices.Clone(ps.events)}
	if path.waits {
		out.deal = *ps.deals[0]
		for _, position := range ps.positions {
			if position.DealID == out.deal.ID {
				out.position = *position
			}
		}
	} else {
		out.position = *ps.positions[p.ID]
	}
	out.said = out.position.ErrorMessage
	if out.said == "" && len(ps.works) > 0 {
		out.said = ps.works[0].HoldDetail
	}
	if out.said == "" && path.waits {
		out.said = lastNotSent(out.events)
	}
	if out.said == "" {
		out.said = lastBlocked(out.events)
	}
	for _, o := range ps.orders {
		if o.Status == dryRunStatus {
			out.dryRuns++
		}
	}
	return out
}

// Without this, the tests below could pass because a path never sends anything.
func TestEveryOrderPathSendsWhenAllowed(t *testing.T) {
	for _, path := range orderPaths {
		t.Run(path.name, func(t *testing.T) {
			got := runPath(t, path, openSettings(), false)
			if len(got.received) == 0 {
				t.Fatalf("nothing reached a venue; it says %q", got.said)
			}
			if strings.Contains(got.said, guardNote) {
				t.Errorf("it says %q", got.said)
			}
		})
	}
}

func TestDryRunSendsNothingOnAnyPath(t *testing.T) {
	settings := openSettings()
	settings.Mode = orderguard.ModeDryRun
	for _, path := range orderPaths {
		t.Run(path.name, func(t *testing.T) {
			got := runPath(t, path, settings, false)
			if len(got.received) != 0 {
				t.Errorf("the venues received %v", got.received)
			}
			if path.records && got.dryRuns == 0 {
				t.Error("nothing records what would have been sent")
			}
			if !path.silent && !strings.Contains(got.said, string(orderguard.RuleDryRun)) {
				t.Errorf("it says %q, want the dry_run refusal", got.said)
			}
		})
	}
}

func TestModeOffSendsNothingOnAnyPath(t *testing.T) {
	settings := openSettings()
	settings.Mode = orderguard.ModeOff
	for _, path := range orderPaths {
		t.Run(path.name, func(t *testing.T) {
			got := runPath(t, path, settings, false)
			if len(got.received) != 0 {
				t.Errorf("the venues received %v", got.received)
			}
			if got.dryRuns != 0 {
				t.Errorf("%d dry-run records in mode off", got.dryRuns)
			}
			if !path.silent && !strings.Contains(got.said, string(orderguard.RuleModeOff)) {
				t.Errorf("it says %q, want the mode_off refusal", got.said)
			}
		})
	}
}

func TestNoGuardSendsNothingOnAnyPath(t *testing.T) {
	for _, path := range orderPaths {
		t.Run(path.name, func(t *testing.T) {
			ps, v := newMockPositionStore(), newVenues()
			tr, _, p := preparePath(path, ps, v, openSettings())
			tr.guard = nil
			path.run(t, tr, p)
			if got := v.received(); len(got) != 0 {
				t.Errorf("the venues received %v", got)
			}
		})
	}
}

func TestKillSwitchStopsIncreasesAndLetsClosesThroughOnEveryPath(t *testing.T) {
	for _, path := range orderPaths {
		t.Run(path.name, func(t *testing.T) {
			got := runPath(t, path, openSettings(), true)
			if !path.increases {
				if len(got.received) == 0 {
					t.Errorf("nothing sent; position says %q", got.position.ErrorMessage)
				}
				return
			}
			if len(got.received) != 0 {
				t.Errorf("the venues received %v", got.received)
			}
			if !strings.Contains(got.said, string(orderguard.RuleKillSwitch)) {
				t.Errorf("it says %q, want the kill switch", got.said)
			}
			if path.waits && got.deal.State != domain.DealStateArmed {
				t.Errorf("the deal is %s: the kill switch cancels nothing", got.deal.State)
			}
		})
	}
}

// paused has the user pause their own trading before the path runs.
func paused(userID string) func(*Trader) {
	return func(tr *Trader) { setGuard(tr, openSettings()).pause(userID) }
}

// A user's pause of their own trading holds every path that opens or increases
// their exposure, and none that closes or adds margin (issue #398).
func TestAPausedUserOpensNothingOnAnyPathAndStillCloses(t *testing.T) {
	for _, path := range orderPaths {
		t.Run(path.name, func(t *testing.T) {
			got := runPath(t, path, openSettings(), false, paused("test-user-id"))
			if !path.increases {
				if len(got.received) == 0 {
					t.Errorf("nothing sent; position says %q", got.position.ErrorMessage)
				}
				return
			}
			if len(got.received) != 0 {
				t.Errorf("the venues received %v", got.received)
			}
			if !strings.Contains(got.said, string(orderguard.RuleTradingPaused)) {
				t.Errorf("it says %q, want the user's pause", got.said)
			}
			if path.waits && got.deal.State != domain.DealStateArmed {
				t.Errorf("the deal is %s: a pause cancels nothing", got.deal.State)
			}
		})
	}
}

// One user's pause changes nothing for another, on any path.
func TestAnotherUsersPauseChangesNothingOnAnyPath(t *testing.T) {
	for _, path := range orderPaths {
		t.Run(path.name, func(t *testing.T) {
			want := runPath(t, path, openSettings(), false).received
			got := runPath(t, path, openSettings(), false, paused("someone-else"))
			if len(got.received) == 0 || !slices.Equal(got.received, want) {
				t.Errorf("the venues received %v, want %v; it says %q", got.received, want, got.said)
			}
		})
	}
}

func TestEachAutomaticSwitchStopsItsPath(t *testing.T) {
	for _, path := range orderPaths {
		for _, off := range path.switches {
			t.Run(path.name+" without "+string(off), func(t *testing.T) {
				settings := openSettings()
				switchOff(&settings, off)
				got := runPath(t, path, settings, false)
				if len(got.received) != 0 {
					t.Errorf("the venues received %v", got.received)
				}
				if !strings.Contains(got.said, string(orderguard.RulePathOff)) {
					t.Errorf("it says %q, want path_off", got.said)
				}
			})
		}
	}
}

// A position feed that is not current holds every path that is decided from it,
// and no other (issue #68): a manually requested close is how a stale feed is
// dealt with, and reconciliation reads the venue itself. A hold is not a refusal
// by the guard: it leaves the position as it is and writes nothing to it, and a
// deal that waits goes on waiting.
func TestAStaleFeedHoldsTheStreamFedPathsAndNoOther(t *testing.T) {
	feeds := map[string]func(*Trader){
		"no heartbeat": func(tr *Trader) { tr.feeds = staleFeeds(tr.logger) },
		"no gate":      func(tr *Trader) { tr.feeds = nil },
	}
	for name, tweak := range feeds {
		for _, path := range orderPaths {
			t.Run(name+"/"+path.name, func(t *testing.T) {
				got := runPath(t, path, openSettings(), false, tweak)
				if !path.streamFed {
					if len(got.received) == 0 {
						t.Errorf("nothing sent; position says %q", got.position.ErrorMessage)
					}
					return
				}
				if len(got.received) != 0 {
					t.Errorf("the venues received %v", got.received)
				}
				if got.dryRuns != 0 {
					t.Errorf("%d dry-run records: a hold is decided before anything is sent", got.dryRuns)
				}
				if path.waits {
					if got.deal.State != domain.DealStateArmed || got.position.ID != "" {
						t.Errorf("deal %s, position %q: a held deal waits", got.deal.State, got.position.ID)
					}
					return
				}
				if got.position.Status != domain.PositionStatusOpen || got.position.ErrorMessage != "" {
					t.Errorf("status %s, message %q: a hold leaves the position as it is", got.position.Status, got.position.ErrorMessage)
				}
			})
		}
	}
}

// Every path that the feed gates is covered by the test above only if it is
// marked: those decided from the feed's events, and an armed entry, which is
// not to open what nothing is watching.
func TestTheStreamFedPathsAreTheOnesThatAreDecidedFromEvents(t *testing.T) {
	var got []string
	for _, path := range orderPaths {
		if path.streamFed {
			got = append(got, path.name)
		}
	}
	slices.Sort(got)
	want := []string{"armed entry", "armed entry on an offer", "armed stepped entry", "auto-close", "exit rule, a chunk",
		"exit rule, all at once", "exit stop-loss", "rebalance", "rule entry, first chunk", "rule entry, later chunk",
		"spread monitor", "spread monitor on a quote"}
	if !slices.Equal(got, want) {
		t.Errorf("stream-fed paths %v, want %v", got, want)
	}
}

// With every automatic switch off, what an operator asks for still goes.
func TestOperatorPathsNeedNoSwitch(t *testing.T) {
	settings := openSettings()
	settings.Automatic.AutoClose, settings.Automatic.Rebalance = false, false
	settings.Automatic.SpreadMonitor, settings.Automatic.Reconcile = false, false
	settings.Automatic.ArmedEntry, settings.Automatic.ExitOrder = false, false
	for _, path := range orderPaths {
		if len(path.switches) > 0 {
			continue
		}
		t.Run(path.name, func(t *testing.T) {
			if got := runPath(t, path, settings, false); len(got.received) == 0 {
				t.Errorf("nothing sent; position says %q", got.position.ErrorMessage)
			}
		})
	}
}

// The short leg alone is over the order cap. Neither leg is sent.
func TestARefusalOfOneLegLeavesBothUntouched(t *testing.T) {
	settings := openSettings()
	settings.Caps.MaxOrderNotional = dec("600")
	ps, v := newMockPositionStore(), newVenues()
	p := pendingPosition("over", domain.SizeTypeQuantity, "0.01", "", 0)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, settings)
	ms := newMockMarketStore()
	ms.setMarket(domain.Market{ExchangeID: "bybit", Symbol: limitsSymbol, ContractSize: dec("1"), AmountStep: dec("0.001")})
	ms.setMarket(domain.Market{ExchangeID: "okx", Symbol: limitsSymbol, ContractSize: dec("1"), AmountStep: dec("0.001")})
	ms.setPrice("bybit", limitsSymbol, dec("50000")) // 500
	ms.setPrice("okx", limitsSymbol, dec("70000"))   // 700
	tr.marketStore = ms

	err := tr.executeOpen(context.Background(), p.UserID, p.ID)

	if _, ok := orderguard.AsRefusal(err); !ok {
		t.Errorf("err %v, want the guard's refusal", err)
	}
	if got := v.received(); len(got) != 0 {
		t.Errorf("the venues received %v", got)
	}
	got := ps.positions[p.ID]
	if got.Status != domain.PositionStatusFailed {
		t.Errorf("status %s, want failed", got.Status)
	}
	for _, want := range []string{string(orderguard.RuleOrderNotional), "okx", "700", "600"} {
		if !strings.Contains(got.ErrorMessage, want) {
			t.Errorf("position says %q, which does not mention %q", got.ErrorMessage, want)
		}
	}
	if len(ps.orders) != 0 {
		t.Errorf("%d order records written, want none", len(ps.orders))
	}
}

func TestARefusedIncreaseIsRecordedAndChangesNothing(t *testing.T) {
	settings := openSettings()
	settings.Caps.MaxLegNotional = dec("6000") // 0.1 held is 5000; 0.05 more is 7500
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, settings)

	err := tr.executeResize(context.Background(), p.UserID, domain.PositionSizeSignal{
		PositionID: p.ID, Action: domain.SizeActionIncrease, DeltaBaseQty: dec("0.05"),
	})

	if _, ok := orderguard.AsRefusal(err); !ok {
		t.Errorf("err %v, want a refusal", err)
	}
	if got := v.received(); len(got) != 0 {
		t.Errorf("the venues received %v", got)
	}
	got := ps.positions[p.ID]
	if got.Status != domain.PositionStatusOpen || !got.LongFilledQty.Equal(dec("0.1")) ||
		!got.RequestedBaseQty.Equal(dec("0.1")) {
		t.Errorf("position changed: status %s, long %s, requested %s", got.Status, got.LongFilledQty, got.RequestedBaseQty)
	}
	if !strings.Contains(got.ErrorMessage, string(orderguard.RuleLegNotional)) {
		t.Errorf("position says %q", got.ErrorMessage)
	}
}

// A refused close leaves the position open, to be closed again once allowed.
func TestARefusedCloseLeavesThePositionOpen(t *testing.T) {
	settings := openSettings()
	settings.Mode = orderguard.ModeOff
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusClosing)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, settings)

	if err := tr.executeClose(context.Background(), p.UserID, p.ID); err == nil {
		t.Fatal("expected a refusal")
	}
	if got := ps.positions[p.ID]; got.Status != domain.PositionStatusOpen || got.CloseReason != "" {
		t.Errorf("status %s, close reason %q; want open and none", got.Status, got.CloseReason)
	}
	// gembo tells a close that was not sent by how the message starts.
	if got := ps.positions[p.ID].ErrorMessage; !strings.HasPrefix(got, domain.CloseNotSentNote) {
		t.Errorf("message %q does not start with %q", got, domain.CloseNotSentNote)
	}

	setGuard(tr, openSettings())
	ps.positions[p.ID].Status = domain.PositionStatusClosing
	if err := tr.executeClose(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("close once allowed: %v", err)
	}
	if got := ps.positions[p.ID]; got.Status != domain.PositionStatusClosed || got.ErrorMessage != "" {
		t.Errorf("status %s, message %q; want closed and none", got.Status, got.ErrorMessage)
	}
}

// An automatic path asks again on every event; the position is written once.
func TestARepeatedRefusalIsRecordedOnce(t *testing.T) {
	settings := openSettings()
	settings.Mode = orderguard.ModeDryRun
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, settings)
	monitor := newSpreadMonitor(tr, tr.marketStore)

	for range 3 {
		monitor.triggerClose(context.Background(), p, domain.CloseReasonStopLoss, domain.ExitSnapshot{})
	}

	if len(ps.orders) != 2 {
		t.Errorf("%d order records, want one per leg", len(ps.orders))
	}
	if p.Status != domain.PositionStatusOpen {
		t.Errorf("status %s, want open", p.Status)
	}
}

// Losing closes set the kill switch, which then refuses the next open.
func TestALosingCloseSetsTheKillSwitch(t *testing.T) {
	settings := openSettings()
	settings.Caps.MaxDailyRealizedLoss = dec("10")
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusClosing)
	p.LongEntryPrice = dec("51000") // filled at 50000: 100 lost on 0.1
	ps.positions[p.ID] = p
	tr, state := guardedTrader(ps, v, settings)

	if err := tr.executeClose(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("close: %v", err)
	}
	// The short sold at 50100 and bought back at 50000: 10 won.
	sum := dec("0")
	for _, r := range state.realized {
		sum = sum.Add(r.PnL)
	}
	if !sum.Equal(dec("-90")) {
		t.Errorf("realized P&L %s, want -90", sum)
	}
	if !state.kill.Halted {
		t.Fatal("the kill switch is not set")
	}

	next := pendingPosition("next", domain.SizeTypeQuantity, "0.01", "", 0)
	ps.positions[next.ID] = next
	before := len(v.received())
	err := tr.executeOpen(context.Background(), next.UserID, next.ID)
	if err == nil || !strings.Contains(err.Error(), string(orderguard.RuleKillSwitch)) {
		t.Errorf("err %v, want the kill switch", err)
	}
	if got := v.received(); len(got) != before {
		t.Errorf("the venues received %v", got[before:])
	}
}

// beforeOrderExchange runs a hook before an order that opens.
type beforeOrderExchange struct {
	*mockTradingExchange
	beforeCreate func() error
}

func (h beforeOrderExchange) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	if err := h.beforeCreate(); err != nil {
		return nil, err
	}
	return h.mockTradingExchange.CreateMarketOrder(ctx, symbol, side, amount, clientOrderID)
}

// The kill switch set between two portions stops the second.
func TestSteppedOpenAsksAgainBeforeEachPortion(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	p := pendingPosition("halted-midway", domain.SizeTypeQuantity, "0.02", "0.01", 2)
	ps.positions[p.ID] = p
	var state *guardState
	long := beforeOrderExchange{v.bybit, func() error {
		return state.SetKillSwitch(context.Background(), true, "operator")
	}}
	tr := newTestTrader(ps, long, v.okx)
	state = setGuard(tr, openSettings())

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeOpen: %v", err)
	}

	wantAmounts(t, "bybit", v.bybit.orderAmounts(), 0.01)
	wantAmounts(t, "okx", v.okx.orderAmounts(), 0.01)
	got := ps.positions[p.ID]
	if got.Status != domain.PositionStatusOpen || got.StepsCompleted != 1 || got.StopReason != domain.StopReasonOrderGuard {
		t.Errorf("status %s, steps %d, stop reason %s", got.Status, got.StepsCompleted, got.StopReason)
	}
	if !strings.Contains(got.ErrorMessage, string(orderguard.RuleKillSwitch)) {
		t.Errorf("position says %q", got.ErrorMessage)
	}
}

func TestSteppedOpenStopsAtAPauseMidway(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	p := pendingPosition("paused-midway", domain.SizeTypeQuantity, "0.02", "0.01", 2)
	ps.positions[p.ID] = p
	var state *guardState
	long := beforeOrderExchange{v.bybit, func() error {
		state.pause(p.UserID)
		return nil
	}}
	tr := newTestTrader(ps, long, v.okx)
	state = setGuard(tr, openSettings())

	if err := tr.executeOpen(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("executeOpen: %v", err)
	}

	wantAmounts(t, "bybit", v.bybit.orderAmounts(), 0.01)
	wantAmounts(t, "okx", v.okx.orderAmounts(), 0.01)
	got := ps.positions[p.ID]
	if got.Status != domain.PositionStatusOpen || got.StepsCompleted != 1 || got.StopReason != domain.StopReasonOrderGuard {
		t.Errorf("status %s, steps %d, stop reason %s", got.Status, got.StepsCompleted, got.StopReason)
	}
	if !strings.Contains(got.ErrorMessage, string(orderguard.RuleTradingPaused)) {
		t.Errorf("position says %q", got.ErrorMessage)
	}
}

func TestSizeChangeMovesBothLegs(t *testing.T) {
	tests := []struct {
		action, wantQty string
		sides           []string
	}{
		{domain.SizeActionIncrease, "0.15", []string{"bybit buy", "okx sell"}},
		{domain.SizeActionReduce, "0.05", []string{"bybit sell", "okx buy"}},
	}
	for _, tt := range tests {
		t.Run(tt.action, func(t *testing.T) {
			ps, v := newMockPositionStore(), newVenues()
			p := heldPosition(domain.PositionStatusOpen)
			ps.positions[p.ID] = p
			tr, state := guardedTrader(ps, v, openSettings())

			resize(tt.action)(t, tr, p)

			if got := v.received(); !slices.Equal(got, tt.sides) {
				t.Errorf("the venues received %v, want %v", got, tt.sides)
			}
			got := ps.positions[p.ID]
			for name, q := range map[string]string{
				"long": got.LongFilledQty.String(), "short": got.ShortFilledQty.String(),
				"long base": got.LongFilledBaseQty.String(), "requested": got.RequestedBaseQty.String(),
			} {
				if q != tt.wantQty {
					t.Errorf("%s quantity %s, want %s", name, q, tt.wantQty)
				}
			}
			if len(ps.orders) != 2 {
				t.Errorf("%d order records, want 2", len(ps.orders))
			}
			// Only a reduction realizes anything.
			if want := map[string]int{domain.SizeActionReduce: 2}[tt.action]; len(state.realized) != want {
				t.Errorf("%d realized P&L entries, want %d", len(state.realized), want)
			}
		})
	}
}

// The short order is never accepted, so the long one is put back.
func TestSizeIncreaseWithAFailedLegIsUndone(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	short := beforeOrderExchange{v.okx, func() error { return errors.New("insufficient margin") }}
	tr := newTestTrader(ps, v.bybit, short)

	resize(domain.SizeActionIncrease)(t, tr, p)

	if got, want := v.received(), []string{"bybit buy", "bybit sell"}; !slices.Equal(got, want) {
		t.Errorf("the venues received %v, want %v", got, want)
	}
	got := ps.positions[p.ID]
	if !got.LongFilledQty.Equal(dec("0.1")) || !got.ShortFilledQty.Equal(dec("0.1")) {
		t.Errorf("legs %s and %s, want 0.1 each", got.LongFilledQty, got.ShortFilledQty)
	}
	for _, want := range []string{"insufficient margin", "the long leg was put back"} {
		if !strings.Contains(got.ErrorMessage, want) {
			t.Errorf("position says %q, which does not mention %q", got.ErrorMessage, want)
		}
	}
}

// While a size change is out, its own fills are not a partial close.
func TestTheReactorLeavesAHeldPositionAlone(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	tr, _ := guardedTrader(ps, v, openSettings())

	release := tr.holdPosition(p.ID)
	if err := tr.handlePositionEvent(context.Background(), eventOn("bybit", "0.05")); err != nil {
		t.Fatal(err)
	}
	if got := v.received(); len(got) != 0 {
		t.Errorf("held: the venues received %v", got)
	}
	release()
	if err := tr.handlePositionEvent(context.Background(), eventOn("bybit", "0.05")); err != nil {
		t.Fatal(err)
	}
	if got := v.received(); len(got) != 1 {
		t.Errorf("released: the venues received %v, want the rebalance", got)
	}
}

// With auto-close off, the records keep both legs, and the flat one is refused
// by the venue as already closed when an operator then closes the position.
func TestCloseAfterARefusedAutoClose(t *testing.T) {
	settings := openSettings()
	settings.Automatic.AutoClose = false
	ps, v := newMockPositionStore(), newVenues()
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	flat := &mockReconcileAlreadyClosedExchange{
		mockReconcileExchange: mockReconcileExchange{mockTradingExchange: mockTradingExchange{id: "bybit"}},
	}
	tr := newTestTrader(ps, flat, v.okx)
	setGuard(tr, settings)

	if err := tr.handlePositionEvent(context.Background(), eventOn("bybit", "0")); err != nil {
		t.Fatal(err)
	}
	if got := ps.positions[p.ID]; got.Status != domain.PositionStatusOpen || len(v.received()) != 0 {
		t.Fatalf("status %s, venues %v", got.Status, v.received())
	}

	ps.positions[p.ID].Status = domain.PositionStatusClosing
	if err := tr.executeClose(context.Background(), p.UserID, p.ID); err != nil {
		t.Fatalf("close: %v", err)
	}
	if received, want := v.received(), []string{"okx buy"}; !slices.Equal(received, want) {
		t.Errorf("the venues received %v, want %v", received, want)
	}
	if got := ps.positions[p.ID]; got.Status != domain.PositionStatusClosed {
		t.Errorf("status %s, want closed", got.Status)
	}
}
