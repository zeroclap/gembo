package positionmanager

// That the monitor runs at all, and what it leaves alone while it does.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// closeSignaller reports the first write that marks a position closing.
type closeSignaller struct {
	*mockPositionStore
	closing chan domain.CloseReason
}

func (s *closeSignaller) UpdatePosition(ctx context.Context, p *domain.Position, events ...domain.DealEvent) error {
	if p.Status == domain.PositionStatusClosing {
		s.closing <- p.CloseReason
	}
	return s.mockPositionStore.UpdatePosition(ctx, p, events...)
}

// position-manager registers no exchange: its clients come from stored
// credentials. The monitor once took its ticker channels from that registry, and
// so never checked anything.
func TestSpreadMonitor_RunsWithNoRegisteredExchange(t *testing.T) {
	ps := &closeSignaller{mockPositionStore: newMockPositionStore(), closing: make(chan domain.CloseReason, 1)}
	p := newSpreadPosition("pos-loop")
	ps.positions[p.ID] = p
	tr := newTestTrader(ps)
	ms := newMockMarketStore()
	ms.setTicker("binance", "BTC/USDT:USDT", dec("49990"), dec("50000"))
	ms.setTicker("bybit", "BTC/USDT:USDT", dec("50100"), dec("50110"))
	sm := newSpreadMonitor(tr, ms)
	sm.interval = time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.run(ctx) }()

	select {
	case reason := <-ps.closing:
		if reason != domain.CloseReasonTargetReached {
			t.Errorf("reason %s, want target_reached", reason)
		}
	case <-time.After(5 * time.Second):
		t.Error("the position was never closed")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}

func TestSpreadMonitor_LeavesAPositionWhoseSizeIsChanging(t *testing.T) {
	f := newSpreadFixture("0.5", "0")
	f.quotes(quote{bid: "50000", ask: "50010"}, quote{bid: "50000", ask: "50010"})

	release := f.trader.holdPosition(f.position.ID)
	f.evaluate()
	f.wantOpen(t)

	release()
	f.evaluate()
	f.wantClosing(t, domain.CloseReasonTargetReached)
}

// What the monitor listed may be behind what has been written since.
func TestSpreadMonitor_ClosesThePositionAsItIsNow(t *testing.T) {
	f := newSpreadFixture("0.5", "0")
	listed := *f.position
	current := *f.position
	current.LongFilledQty = dec("0.2")
	f.store.positions[current.ID] = &current

	f.monitor.triggerClose(context.Background(), &listed, domain.CloseReasonStopLoss, domain.ExitSnapshot{})

	got := f.store.positions[current.ID]
	if got.Status != domain.PositionStatusClosing || !got.LongFilledQty.Equal(dec("0.2")) {
		t.Errorf("status %s, long qty %s; want closing with 0.2", got.Status, got.LongFilledQty)
	}
}

func TestSpreadMonitor_DoesNotReopenAClosedPosition(t *testing.T) {
	f := newSpreadFixture("0.5", "0")
	listed := *f.position
	f.position.Status = domain.PositionStatusClosed

	f.monitor.triggerClose(context.Background(), &listed, domain.CloseReasonStopLoss, domain.ExitSnapshot{})

	if got := f.store.positions[f.position.ID].Status; got != domain.PositionStatusClosed {
		t.Errorf("status %s, want closed", got)
	}
}
