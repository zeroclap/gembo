package positionmanager

// Issue #221: a leg that the venue liquidated or auto-deleveraged is told apart
// from one closed by hand, by its trades.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// liquidationFixture is an open position, 0.1 long on bybit and 0.1 short on
// okx, with a fill sync to look with and its log. position is as it was made:
// now() is what the store holds.
type liquidationFixture struct {
	trader   *Trader
	ps       *mockPositionStore
	pnl      *fakePnLStore
	bybit    *mockTradingExchange
	okx      *mockTradingExchange
	position *domain.Position
	log      *bytes.Buffer
}

func newLiquidationFixture(t *testing.T, settings orderguard.Settings) *liquidationFixture {
	t.Helper()
	p := heldPosition(domain.PositionStatusOpen)
	p.CreatedAt = time.Now().Add(-time.Hour)
	f := &liquidationFixture{
		ps:       newMockPositionStore(),
		bybit:    &mockTradingExchange{id: "bybit"},
		okx:      &mockTradingExchange{id: "okx"},
		position: p,
		log:      &bytes.Buffer{},
	}
	f.ps.positions[p.ID] = p
	f.trader = newTestTrader(f.ps, f.bybit, f.okx)
	setGuard(f.trader, settings)
	f.trader.logger = slog.New(slog.NewTextHandler(f.log, nil))
	f.pnl = &fakePnLStore{positions: f.ps, reports: map[string]domain.PositionPnL{}}
	f.trader.pnl = f.pnl
	return f
}

// now is the position as the store has it.
func (f *liquidationFixture) now() *domain.Position {
	f.ps.mu.Lock()
	defer f.ps.mu.Unlock()
	return f.ps.positions[f.position.ID]
}

// venueTrade is a trade on the long leg's venue, ago before now.
func (f *liquidationFixture) venueTrade(id string, side domain.OrderSide, amount string,
	forced domain.ForcedClose, ago time.Duration) {
	f.bybit.trades = append(f.bybit.trades, base.Trade{
		ID: id, OrderID: "order-" + id, Symbol: f.position.Symbol, Side: side,
		Amount: dec(amount), Price: dec("40000"), Timestamp: time.Now().Add(-ago), Forced: forced,
	})
}

// feed delivers a position event for the long leg, as the collector would.
func (f *liquidationFixture) feed(t *testing.T, contracts string) {
	t.Helper()
	if err := f.trader.handlePositionEvent(context.Background(), eventOn("bybit", contracts)); err != nil {
		t.Fatal(err)
	}
}

// look runs the looks that are due by then, as the fill sync's ticks do.
func (f *liquidationFixture) look() {
	f.trader.checkSuspects(context.Background(), time.Now().Add(time.Hour))
}

func (f *liquidationFixture) recorded(t *testing.T) []domain.LiquidationEvent {
	t.Helper()
	var out []domain.LiquidationEvent
	for _, e := range f.ps.events {
		if e.Kind != domain.EventLiquidation {
			continue
		}
		var l domain.LiquidationEvent
		if err := json.Unmarshal(e.Payload, &l); err != nil {
			t.Fatal(err)
		}
		out = append(out, l)
	}
	return out
}

func (f *liquidationFixture) errorLines(text string) int {
	n := 0
	for _, line := range strings.Split(f.log.String(), "\n") {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, text) {
			n++
		}
	}
	return n
}

func TestLiquidatedLegClosesThePositionAsLiquidated(t *testing.T) {
	f := newLiquidationFixture(t, openSettings())
	f.venueTrade("liq", domain.OrderSideSell, "0.1", domain.ForcedLiquidation, time.Minute)

	f.feed(t, "0")

	// The other leg is closed without waiting for the venue's trade list.
	if len(f.okx.createdOrders) != 1 || len(f.bybit.tradeQueries) != 0 {
		t.Fatalf("orders %v, trade queries %v", f.okx.createdOrders, f.bybit.tradeQueries)
	}
	if f.now().Status != domain.PositionStatusClosed || f.now().CloseReason != domain.CloseReasonAutoClose {
		t.Fatalf("before the look: %s, %s", f.now().Status, f.now().CloseReason)
	}

	f.look()

	if f.now().CloseReason != domain.CloseReasonLiquidated {
		t.Errorf("close reason = %s", f.now().CloseReason)
	}
	want := domain.LegLiquidation{Leg: "long", Kind: domain.ForcedLiquidation, Whole: true}
	if len(f.now().Liquidations) != 1 {
		t.Fatalf("liquidations = %+v", f.now().Liquidations)
	}
	got := f.now().Liquidations[0]
	got.At = time.Time{}
	if got != want {
		t.Errorf("liquidation = %+v, want %+v", got, want)
	}
	events := f.recorded(t)
	if len(events) != 1 {
		t.Fatalf("events = %+v", events)
	}
	e := events[0]
	if e.Leg != "long" || e.Venue != "bybit" || e.Kind != domain.ForcedLiquidation || e.VenueOrderID != "order-liq" ||
		!e.Contracts.Equal(dec("0.1")) || !e.BaseQty.Equal(dec("0.1")) || !e.Price.Equal(dec("40000")) {
		t.Errorf("event = %+v", e)
	}
	if f.errorLines("liquidation detected") != 1 {
		t.Errorf("log:\n%s", f.log)
	}
}

// With auto-close off the position stays open and the reactor sees the leg gone
// on every read of the feed: it is looked at once, and says what became of it.
func TestLiquidationIsReportedWithAutoCloseOff(t *testing.T) {
	settings := openSettings()
	settings.Automatic.AutoClose = false
	f := newLiquidationFixture(t, settings)
	f.venueTrade("adl", domain.OrderSideSell, "0.1", domain.ForcedADL, time.Minute)

	f.feed(t, "0")
	f.feed(t, "0")
	f.look()
	f.feed(t, "0")
	f.look()

	if len(f.okx.createdOrders) != 0 || f.now().Status != domain.PositionStatusOpen || f.now().CloseReason != "" {
		t.Fatalf("orders %v, %s, %q", f.okx.createdOrders, f.now().Status, f.now().CloseReason)
	}
	if len(f.now().Liquidations) != 1 || f.now().Liquidations[0].Kind != domain.ForcedADL ||
		!f.now().Liquidations[0].Whole {
		t.Errorf("liquidations = %+v", f.now().Liquidations)
	}
	if len(f.recorded(t)) != 1 || f.errorLines("auto-deleveraging detected") != 1 || len(f.bybit.tradeQueries) != 1 {
		t.Errorf("events %+v, queries %d, log:\n%s", f.recorded(t), len(f.bybit.tradeQueries), f.log)
	}
	q := f.bybit.tradeQueries[0]
	if q.OrderID != "" || q.Symbol != f.position.Symbol || !q.Since.Equal(f.position.CreatedAt.Add(-orderClockSkew)) {
		t.Errorf("query = %+v", q)
	}
}

// A leg closed by hand is looked at a few times, in case the venue lists its
// trades late, and then left as it is.
func TestLegClosedByHandIsNoLiquidation(t *testing.T) {
	f := newLiquidationFixture(t, openSettings())
	f.venueTrade("hand", domain.OrderSideSell, "0.1", "", time.Minute)

	f.feed(t, "0")
	for range len(fillRetryDelays) + 3 {
		f.look()
	}

	if f.now().CloseReason != domain.CloseReasonAutoClose || len(f.now().Liquidations) != 0 || len(f.recorded(t)) != 0 {
		t.Errorf("%s, %+v", f.now().CloseReason, f.now().Liquidations)
	}
	if got, want := len(f.bybit.tradeQueries), len(fillRetryDelays)+1; got != want {
		t.Errorf("looked %d times, want %d", got, want)
	}
	if strings.Contains(f.log.String(), "liquidation detected") {
		t.Errorf("log:\n%s", f.log)
	}
}

// The venue lists the trade a while after the position was gone.
func TestLiquidationListedLateIsStillFound(t *testing.T) {
	f := newLiquidationFixture(t, openSettings())
	f.feed(t, "0")
	f.look()
	if len(f.recorded(t)) != 0 {
		t.Fatal("found with no trade")
	}

	f.venueTrade("liq", domain.OrderSideSell, "0.1", domain.ForcedLiquidation, time.Minute)
	f.look()

	if len(f.recorded(t)) != 1 || f.now().CloseReason != domain.CloseReasonLiquidated {
		t.Errorf("events %+v, close reason %s", f.recorded(t), f.now().CloseReason)
	}
}

// A venue that cannot be read is asked again, and an operator told when it never
// answered.
func TestLiquidationCheckThatCannotReadTheVenue(t *testing.T) {
	f := newLiquidationFixture(t, openSettings())
	f.bybit.tradesErr = errors.New("venue down")

	f.feed(t, "0")
	for range len(fillRetryDelays) + 3 {
		f.look()
	}

	if len(f.bybit.tradeQueries) != len(fillRetryDelays)+1 ||
		f.errorLines("could not check whether a leg was liquidated") != 1 {
		t.Errorf("queries %d, log:\n%s", len(f.bybit.tradeQueries), f.log)
	}
}

// Part of a leg taken by the venue is recorded, and does not decide why the
// position ends.
func TestPartialLiquidationIsNotTheCloseReason(t *testing.T) {
	f := newLiquidationFixture(t, openSettings())
	f.venueTrade("part", domain.OrderSideSell, "0.06", domain.ForcedLiquidation, time.Minute)

	f.feed(t, "0.04")
	f.look()

	if len(f.okx.createdOrders) != 1 || f.now().Status != domain.PositionStatusPartiallyOpen {
		t.Fatalf("orders %v, %s", f.okx.createdOrders, f.now().Status)
	}
	if len(f.now().Liquidations) != 1 || f.now().Liquidations[0].Whole || f.now().CloseReason != "" {
		t.Errorf("liquidations %+v, close reason %q", f.now().Liquidations, f.now().CloseReason)
	}
	if events := f.recorded(t); len(events) != 1 || !events[0].Contracts.Equal(dec("0.06")) {
		t.Errorf("events = %+v", events)
	}

	// The venue takes the rest later, which is another loss to look at.
	f.venueTrade("rest", domain.OrderSideSell, "0.04", domain.ForcedLiquidation, time.Second)
	f.feed(t, "0")
	f.look()

	if f.now().CloseReason != domain.CloseReasonLiquidated || len(f.recorded(t)) != 2 {
		t.Errorf("close reason %q, events %+v", f.now().CloseReason, f.recorded(t))
	}
}

// A check that is over is not repeated while the loss stands, and is made again
// for a later one that leaves the leg as much as the first did.
func TestASecondLossOfTheSameSizeIsLookedAt(t *testing.T) {
	settings := openSettings()
	settings.Automatic.Rebalance = false
	f := newLiquidationFixture(t, settings)
	f.venueTrade("hand", domain.OrderSideSell, "0.06", "", 2*time.Minute)
	lookThrough := func() {
		for range len(fillRetryDelays) + 2 {
			f.look()
		}
	}

	f.feed(t, "0.04")
	lookThrough()
	f.feed(t, "0.04")
	lookThrough()
	asked := len(f.bybit.tradeQueries)
	if asked != len(fillRetryDelays)+1 {
		t.Fatalf("one loss looked at %d times", asked)
	}

	f.feed(t, "0.1") // bought back by hand
	f.venueTrade("liq", domain.OrderSideSell, "0.06", domain.ForcedLiquidation, time.Second)
	f.feed(t, "0.04")
	lookThrough()

	if len(f.recorded(t)) != 1 {
		t.Errorf("events = %+v after %d more queries", f.recorded(t), len(f.bybit.tradeQueries)-asked)
	}
}

// What took the last of a leg decides: here a hand did.
func TestLegPartlyLiquidatedAndThenClosedByHand(t *testing.T) {
	f := newLiquidationFixture(t, openSettings())
	f.venueTrade("part", domain.OrderSideSell, "0.06", domain.ForcedLiquidation, 2*time.Minute)
	f.venueTrade("hand", domain.OrderSideSell, "0.04", "", time.Minute)

	f.feed(t, "0")
	f.look()

	if f.now().CloseReason != domain.CloseReasonAutoClose || len(f.now().Liquidations) != 1 ||
		f.now().Liquidations[0].Whole || len(f.recorded(t)) != 1 {
		t.Errorf("close reason %q, liquidations %+v", f.now().CloseReason, f.now().Liquidations)
	}
}

// Trades that did not take this leg of this position say nothing about it.
func TestLiquidationsOfOtherPositionsAreLeftAlone(t *testing.T) {
	f := newLiquidationFixture(t, openSettings())
	f.venueTrade("buy", domain.OrderSideBuy, "0.1", domain.ForcedLiquidation, time.Minute) // the other side
	f.venueTrade("old", domain.OrderSideSell, "0.1", domain.ForcedLiquidation, 2*time.Hour)
	f.venueTrade("theirs", domain.OrderSideSell, "0.1", domain.ForcedLiquidation, time.Minute)
	_ = f.pnl.SaveFill(context.Background(), &domain.Fill{
		UserID: f.position.UserID, PositionID: "pos-0", ExchangeID: "bybit",
		Symbol: f.position.Symbol, TradeID: "theirs",
	})

	f.feed(t, "0")
	f.look()

	if len(f.recorded(t)) != 0 || len(f.now().Liquidations) != 0 {
		t.Errorf("events %+v, liquidations %+v", f.recorded(t), f.now().Liquidations)
	}
}

// The fill sync finds the trades behind contracts that left a settled position,
// which also covers what the reactor did not see: a restart, or a leg the venue
// took as Gembo was closing it.
func TestFillSyncFindsALiquidation(t *testing.T) {
	f := newFillFixture(t)
	f.position.CloseReason = domain.CloseReasonNormal
	refused := orderIntent(f.position, "long", "close", dec("1"))
	refused.Status = "closed"
	_ = f.ps.CreateOrder(context.Background(), &refused)
	f.order("short", "close", "100", "S2")
	f.trade(f.okx, "t5", "S2", domain.OrderSideBuy, "100", "108", "0.1")
	f.trade(f.bybit, "liq", "venue-order", domain.OrderSideSell, "1", "90", "0.1")
	f.bybit.trades[len(f.bybit.trades)-1].Forced = domain.ForcedLiquidation

	if got := f.sync(t); !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	f.trader.checkSuspects(context.Background(), time.Now().Add(time.Hour))

	p := f.ps.positions[f.position.ID]
	if p.CloseReason != domain.CloseReasonLiquidated || len(p.Liquidations) != 1 ||
		!p.Liquidations[0].Whole || p.Liquidations[0].Leg != "long" {
		t.Errorf("close reason %s, liquidations %+v", p.CloseReason, p.Liquidations)
	}
}
