package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// lossesOf are the leg_lost events the store holds.
func lossesOf(t *testing.T, ps *mockPositionStore) []domain.LegLostEvent {
	t.Helper()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var out []domain.LegLostEvent
	for _, e := range ps.events {
		if e.Kind != domain.EventLegLost {
			continue
		}
		var p domain.LegLostEvent
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if e.Actor.Kind != domain.ActorReactor || e.PositionID == "" {
			t.Errorf("event %+v", e)
		}
		out = append(out, p)
	}
	return out
}

// losingTrader is a trader that holds a position and does nothing about a loss,
// so that the feed says it again on every read.
func losingTrader(t *testing.T) (*Trader, *mockPositionStore) {
	t.Helper()
	ps, v := newMockPositionStore(), newVenues()
	settings := openSettings()
	switchOff(&settings, orderguard.PathAutoClose)
	switchOff(&settings, orderguard.PathRebalance)
	tr, _ := guardedTrader(ps, v, settings)
	p := heldPosition(domain.PositionStatusOpen)
	ps.positions[p.ID] = p
	return tr, ps
}

func feed(t *testing.T, tr *Trader, contracts ...string) {
	t.Helper()
	for _, c := range contracts {
		if err := tr.handlePositionEvent(context.Background(), eventOn("bybit", c)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestALostLegIsRecordedOnce(t *testing.T) {
	tr, ps := losingTrader(t)
	feed(t, tr, "0.1")
	if got := lossesOf(t, ps); len(got) != 0 {
		t.Fatalf("a leg held as recorded: %+v", got)
	}
	feed(t, tr, "0", "0", "0")
	got := lossesOf(t, ps)
	if len(got) != 1 {
		t.Fatalf("losses %+v, want one", got)
	}
	if l := got[0]; l.Leg != "long" || l.Venue != "bybit" || !l.Whole || !l.Contracts.Equal(dec("0.1")) ||
		!l.RemainingContracts.IsZero() || !l.RemainingBaseQty.IsZero() {
		t.Errorf("loss %+v", l)
	}
}

// A further loss is another one, and so is the same loss after the venue was seen
// to hold the leg as recorded.
func TestEachFurtherLossIsRecorded(t *testing.T) {
	tr, ps := losingTrader(t)
	feed(t, tr, "0.06", "0.06", "0.03", "0.03", "0.1", "0.06")
	var left []string
	for _, l := range lossesOf(t, ps) {
		if l.Whole {
			t.Errorf("a part was lost: %+v", l)
		}
		left = append(left, l.RemainingContracts.String()+" of "+l.Contracts.Add(l.RemainingContracts).String())
	}
	want := []string{"0.06 of 0.1", "0.03 of 0.1", "0.06 of 0.1"}
	if len(left) != len(want) || left[0] != want[0] || left[1] != want[1] || left[2] != want[2] {
		t.Errorf("left %v, want %v", left, want)
	}
}

// updateRefuser fails the writes of a position while refuse is set.
type updateRefuser struct {
	*mockPositionStore
	refuse bool
}

func (s *updateRefuser) UpdatePosition(ctx context.Context, p *domain.Position, events ...domain.DealEvent) error {
	if s.refuse {
		return errors.New("database down")
	}
	return s.mockPositionStore.UpdatePosition(ctx, p, events...)
}

func TestALossThatCouldNotBeWrittenIsWrittenLater(t *testing.T) {
	tr, ps := losingTrader(t)
	refusing := &updateRefuser{mockPositionStore: ps, refuse: true}
	tr.store = refusing
	feed(t, tr, "0")
	if got := lossesOf(t, ps); len(got) != 0 {
		t.Fatalf("losses %+v", got)
	}
	refusing.refuse = false
	feed(t, tr, "0", "0")
	if got := lossesOf(t, ps); len(got) != 1 {
		t.Errorf("losses %+v, want one", got)
	}
}
