package positionmanager

import (
	"context"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

// These are of issue #370: a close asked for while a size change is running
// stands, however the change ends.

// hookedMarkets runs a hook when the size change reads its markets, after it has
// read the position and before anything is decided.
type hookedMarkets struct {
	*mockMarketStore
	hook func()
}

func (h *hookedMarkets) GetMarket(ctx context.Context, exchangeID, symbol string) (*domain.Market, error) {
	if h.hook != nil {
		h.hook()
		h.hook = nil
	}
	return h.mockMarketStore.GetMarket(ctx, exchangeID, symbol)
}

func TestACloseAskedForDuringASizeChangeIsCarriedOut(t *testing.T) {
	type world struct {
		f       *rebalanceFixture
		state   *guardState
		markets *hookedMarkets
		ask     func()
	}
	tests := map[string]struct {
		delta string
		setup func(w world)
		// held is what each leg holds when the close runs.
		held float64
	}{
		"that is about to fail": {delta: "0.0005", held: 0.1, setup: func(w world) { w.markets.hook = w.ask }},
		"that is about to be refused": {delta: "0.05", held: 0.1, setup: func(w world) {
			w.state.kill = domain.KillSwitch{Halted: true, Reason: "test"}
			w.markets.hook = w.ask
		}},
		"whose orders the venues refuse": {delta: "0.05", held: 0.1, setup: func(w world) {
			w.f.okx.script = func(n int, _ venueCall) callResult {
				if n == 1 {
					return refuses
				}
				return takes
			}
			w.f.bybit.script = func(n int, _ venueCall) callResult {
				if n == 1 {
					w.ask()
					return refuses
				}
				return takes
			}
		}},
		"that succeeds": {delta: "0.05", held: 0.15, setup: func(w world) {
			w.f.bybit.script = func(n int, _ venueCall) callResult {
				if n == 1 {
					w.ask()
				}
				return takes
			}
		}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := newRebalanceFixture()
			state := setGuard(f.tr, openSettings())
			markets := &hookedMarkets{mockMarketStore: f.tr.marketStore.(*mockMarketStore)}
			f.tr.marketStore = markets
			// What the API does for POST /v1/positions/{id}/close.
			ask := func() {
				_, err := f.ps.ChangePosition(context.Background(), "test-user-id", "pos-1",
					func(p *domain.Position) ([]domain.DealEvent, error) {
						p.Status = domain.PositionStatusClosing
						return []domain.DealEvent{{Kind: domain.EventCloseRequested}}, nil
					})
				if err != nil {
					t.Errorf("ask to close: %v", err)
				}
			}
			tt.setup(world{f: f, state: state, markets: markets, ask: ask})

			_ = f.tr.executeResize(context.Background(), "test-user-id", domain.PositionSizeSignal{
				PositionID: "pos-1", Action: domain.SizeActionIncrease, DeltaBaseQty: dec(tt.delta),
			})

			p, _ := f.ps.GetPosition(context.Background(), "test-user-id", "pos-1")
			if p.Status != domain.PositionStatusClosing {
				t.Errorf("status %s after the size change, want closing", p.Status)
			}
			sent := [2]int{len(f.bybit.callList()), len(f.okx.callList())}
			if err := f.tr.executeClose(context.Background(), "test-user-id", "pos-1"); err != nil {
				t.Fatalf("close: %v", err)
			}
			for i, v := range []*fakeVenue{f.bybit, f.okx} {
				calls := v.callList()[sent[i]:]
				if len(calls) != 1 || !calls[0].reduceOnly || calls[0].amount != tt.held {
					t.Errorf("%s was asked to close %+v, want %v", v.id, calls, tt.held)
				}
			}
			if p, _ = f.ps.GetPosition(context.Background(), "test-user-id", "pos-1"); p.Status != domain.PositionStatusClosed {
				t.Errorf("status %s, want closed", p.Status)
			}
		})
	}
}
