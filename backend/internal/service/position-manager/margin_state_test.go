package positionmanager

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// What is kept of a leg's margin figures (issue #352).

// fullRead is a REST read of a leg that states every figure.
func fullRead(at time.Time) *domain.ExchangePositionEvent {
	return &domain.ExchangePositionEvent{
		Source: "rest", Timestamp: at, Contracts: dec("0.1"), ContractSize: dec("1"),
		MarkPrice: dec("50000"), UnrealizedPnL: dec("1"), LiquidationPrice: dec("30000"),
		Leverage: dec("2"), MarginMode: "isolated", Notional: dec("5000"),
		InitialMargin: dec("2500"), MaintenanceMargin: dec("25"), MarginRatio: dec("0.01"),
		Collateral: dec("2501"), AdlQuantile: 2,
	}
}

// binanceMessage is what a message of Binance's stream states: no mark price,
// no liquidation price and no margin figure.
func binanceMessage(at time.Time) *domain.ExchangePositionEvent {
	return &domain.ExchangePositionEvent{
		Source: domain.PositionEventSourceStream, Timestamp: at, Contracts: dec("0.1"),
		EntryPrice: dec("50000"), UnrealizedPnL: dec("-3"), MarginMode: "isolated",
	}
}

func TestAStreamMessageKeepsTheFiguresItDoesNotState(t *testing.T) {
	for _, leg := range []string{"long", "short"} {
		tr := newTestTrader(newMockPositionStore())
		p := newOpenPosition()
		read := time.Now().UTC().Add(-10 * time.Second)
		tr.applyPositionEvent(p, fullRead(read), leg)
		tr.applyPositionEvent(p, binanceMessage(time.Now()), leg)

		s, _ := legStateOf(p, leg)
		for name, got := range map[string][2]decimal.Decimal{
			"mark price":         {*s.markPrice, dec("50000")},
			"liquidation price":  {*s.liquidationPrice, dec("30000")},
			"leverage":           {*s.leverage, dec("2")},
			"notional":           {*s.notional, dec("5000")},
			"initial margin":     {*s.initialMargin, dec("2500")},
			"maintenance margin": {*s.maintenanceMargin, dec("25")},
			"margin ratio":       {*s.marginRatio, dec("0.01")},
			"collateral":         {*s.collateral, dec("2501")},
			// What it states is taken.
			"unrealized pnl": {*s.unrealizedPnL, dec("-3")},
		} {
			if !got[0].Equal(got[1]) {
				t.Errorf("%s %s = %s, want %s", leg, name, got[0], got[1])
			}
		}
		if *s.marginMode != "isolated" || *s.adlQuantile != 2 {
			t.Errorf("%s: mode %q, adl %d", leg, *s.marginMode, *s.adlQuantile)
		}
		// The message says nothing of the liquidation price, so its age is the read's.
		if *s.readAt == nil || !(*s.readAt).Equal(read) {
			t.Errorf("%s read at = %v, want %v", leg, *s.readAt, read)
		}
	}
}

func TestAStreamMessageWithALiquidationPriceRefreshesIt(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	tr.applyPositionEvent(p, fullRead(time.Now().Add(-time.Minute)), "long")

	now := time.Now().UTC()
	message := binanceMessage(now)
	message.LiquidationPrice = dec("31000")
	tr.applyPositionEvent(p, message, "long")

	if !p.LongLiquidationPrice.Equal(dec("31000")) || p.LongMarginReadAt == nil || !p.LongMarginReadAt.Equal(now) {
		t.Errorf("liquidation price %s read at %v, want 31000 at %v", p.LongLiquidationPrice, p.LongMarginReadAt, now)
	}
}

// A read states all the venue has: what it leaves out, the venue does not state.
func TestAReadReplacesEveryFigure(t *testing.T) {
	for _, source := range []string{"rest", domain.PositionEventSourceReconcile} {
		tr := newTestTrader(newMockPositionStore())
		p := newOpenPosition()
		tr.applyPositionEvent(p, fullRead(time.Now().Add(-time.Minute)), "short")

		now := time.Now().UTC()
		tr.applyPositionEvent(p, &domain.ExchangePositionEvent{Source: source, Timestamp: now, Contracts: dec("0.1")}, "short")

		if !p.ShortLiquidationPrice.IsZero() || !p.ShortCollateral.IsZero() || !p.ShortMarkPrice.IsZero() {
			t.Errorf("%s: kept liquidation %s, collateral %s, mark %s", source,
				p.ShortLiquidationPrice, p.ShortCollateral, p.ShortMarkPrice)
		}
		// The mode is a setting, and a read that does not say keeps it.
		if p.ShortMarginMode != "isolated" || p.ShortMarginReadAt == nil || !p.ShortMarginReadAt.Equal(now) {
			t.Errorf("%s: mode %q, read at %v", source, p.ShortMarginMode, p.ShortMarginReadAt)
		}
	}
}

func TestAClosedLegKeepsNoFigures(t *testing.T) {
	tr := newTestTrader(newMockPositionStore())
	p := newOpenPosition()
	tr.applyPositionEvent(p, fullRead(time.Now().Add(-time.Minute)), "long")
	tr.applyPositionEvent(p, &domain.ExchangePositionEvent{
		Source: domain.PositionEventSourceStream, Timestamp: time.Now(), Contracts: decimal.Zero,
	}, "long")

	if !p.LongLiquidationPrice.IsZero() || !p.LongCollateral.IsZero() || !p.LongMarkPrice.IsZero() {
		t.Errorf("a closed leg kept liquidation %s, collateral %s, mark %s",
			p.LongLiquidationPrice, p.LongCollateral, p.LongMarkPrice)
	}
}

// The read a stuck open is completed from, at startup, keeps every figure.
func TestStartupReadKeepsTheMarginFigures(t *testing.T) {
	held := &base.ExchangePosition{
		Symbol: limitsSymbol, Side: domain.PositionSideLong, Contracts: dec("0.1"), EntryPrice: dec("50000"),
		MarkPrice: dec("50010"), LiquidationPrice: dec("30000"), MarginMode: "isolated",
		InitialMargin: dec("2500"), MaintenanceMargin: dec("25"), MarginRatio: dec("0.01"),
		Collateral: dec("2501"), AdlQuantile: 3,
	}
	event := readEvent("bybit", limitsSymbol, held, decimal.NewFromInt(1))
	if !event.Collateral.Equal(dec("2501")) || !event.InitialMargin.Equal(dec("2500")) ||
		!event.MaintenanceMargin.Equal(dec("25")) || !event.MarginRatio.Equal(dec("0.01")) || event.AdlQuantile != 3 {
		t.Errorf("the read dropped figures: %+v", event)
	}

	ps := newMockPositionStore()
	p := newOpenPosition()
	p.Symbol, p.Status, p.CreatedAt = limitsSymbol, domain.PositionStatusOpening, time.Now().Add(-time.Hour)
	ps.positions[p.ID] = p
	long := &mockTradingExchange{id: "bybit", fetchedPosition: held}
	short := &mockTradingExchange{id: "okx", fetchedPosition: held}
	tr := newTestTrader(ps, long, short)

	if err := tr.recoverStuckOpening(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := ps.positions[p.ID]
	if got.Status != domain.PositionStatusOpen {
		t.Fatalf("status = %s", got.Status)
	}
	if !got.LongCollateral.Equal(dec("2501")) || !got.ShortMaintenanceMargin.Equal(dec("25")) ||
		got.LongAdlQuantile != 3 || got.LongMarginReadAt == nil || got.ShortMarginReadAt == nil {
		t.Errorf("stored long collateral %s, short maintenance %s, adl %d, read %v and %v",
			got.LongCollateral, got.ShortMaintenanceMargin, got.LongAdlQuantile,
			got.LongMarginReadAt, got.ShortMarginReadAt)
	}
}
