package postgres_test

// Reading deals (issues #211 and #212). These need PostgreSQL
// (GEMBO_TEST_DATABASE_URL).

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestReadDealReturnsEverythingStoredOfOne(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	order := newOrder(p, "coid-read", 1, "closed")
	if err := ps.CreateOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	report := &domain.PositionPnL{
		PositionID: p.ID, Status: p.Status, Currency: "USDT", Complete: true,
		Net: decimal.RequireFromString("1.5"), ComputedAt: time.Now().UTC(),
	}
	if err := ps.SavePositionPnL(ctx, p.UserID, report); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{p.DealID, p.ID} {
		rec, err := ps.ReadDeal(ctx, p.UserID, id)
		if err != nil || rec == nil {
			t.Fatalf("read %s: %v, %v", id, rec, err)
		}
		if rec.Deal.ID != p.DealID || rec.Position == nil || rec.Position.ID != p.ID || len(rec.Orders) != 1 ||
			rec.Orders[0].ClientOrderID != "coid-read" || rec.PnL == nil || !rec.PnL.Net.Equal(report.Net) ||
			len(rec.Events) != 1 || rec.Events[0].Kind != domain.EventCreated {
			t.Errorf("record of %s: %+v", id, rec)
		}
	}
	const other = "00000000-0000-4000-8000-000000000001"
	if rec, err := ps.ReadDeal(ctx, other, p.DealID); err != nil || rec != nil {
		t.Errorf("another user's deal: %+v, %v", rec, err)
	}

	// A deleted position leaves the deal and its events.
	if err := ps.DeletePosition(ctx, p.UserID, p.ID); err != nil {
		t.Fatal(err)
	}
	rec, err := ps.ReadDeal(ctx, p.UserID, p.DealID)
	if err != nil || rec == nil || rec.Position != nil || rec.PnL != nil || len(rec.Orders) != 0 || len(rec.Events) != 1 {
		t.Errorf("after the delete: %+v, %v", rec, err)
	}
}

func TestReadDealsFiltersAndReadsOnlyWhatIsAsked(t *testing.T) {
	ctx := context.Background()
	ps, first := ordersFixture(t)
	second := *first
	second.ID, second.DealID, second.ArbitrageType, second.Status = "", "", domain.ArbitrageTypeSpread, domain.PositionStatusPending
	if err := createPosition(ctx, ps, &second); err != nil {
		t.Fatal(err)
	}
	first.Status = domain.PositionStatusOpen
	if err := ps.UpdatePosition(ctx, first, dealEventFor(first, domain.EventStep), dealEventFor(first, domain.EventOpened)); err != nil {
		t.Fatal(err)
	}
	created := dealOf(t, ps, first.UserID, first.DealID).CreatedAt

	ids := func(f domain.DealFilter) []string {
		t.Helper()
		records, err := ps.ReadDeals(ctx, first.UserID, f)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range records {
			out = append(out, r.Deal.ID)
			if r.Position == nil || r.Position.DealID != r.Deal.ID || r.Orders != nil {
				t.Errorf("record %+v", r)
			}
		}
		return out
	}
	both, a, b := []string{second.DealID, first.DealID}, []string{first.DealID}, []string{second.DealID}
	for name, tt := range map[string]struct {
		filter domain.DealFilter
		want   []string // newest first
	}{
		"all":            {domain.DealFilter{}, both},
		"held":           {domain.DealFilter{States: []domain.DealState{domain.DealStateHeld}}, a},
		"two states":     {domain.DealFilter{States: []domain.DealState{domain.DealStateHeld, domain.DealStateEntering}}, both},
		"spread":         {domain.DealFilter{Strategy: domain.ArbitrageTypeSpread}, b},
		"from the first": {domain.DealFilter{From: created}, both},
		"before it":      {domain.DealFilter{Before: created}, []string{}},
		"after both":     {domain.DealFilter{From: created.Add(time.Hour)}, []string{}},
	} {
		if got := ids(tt.filter); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}

	records, err := ps.ReadDeals(ctx, first.UserID, domain.DealFilter{Strategy: domain.ArbitrageTypeFunding})
	if err != nil || len(records) != 1 || records[0].Events != nil {
		t.Fatalf("no events asked: %+v, %v", records, err)
	}
	records, err = ps.ReadDeals(ctx, first.UserID, domain.DealFilter{
		Strategy: domain.ArbitrageTypeFunding, EventKinds: []domain.DealEventKind{domain.EventOpened},
	})
	if err != nil || len(records) != 1 || len(records[0].Events) != 1 || records[0].Events[0].Kind != domain.EventOpened {
		t.Errorf("the opened events: %+v, %v", records, err)
	}
}

// A deal is read at one instant: the state, the position and the events of a
// read agree while another writes them.
func TestADealIsReadAtOneInstant(t *testing.T) {
	ctx := context.Background()
	ps, p := ordersFixture(t)
	p.Status = domain.PositionStatusOpen
	if err := ps.UpdatePosition(ctx, p, dealEventFor(p, domain.EventCloseNotSent)); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		writing := *p
		for {
			for _, step := range []struct {
				status domain.PositionStatus
				kind   domain.DealEventKind
			}{{domain.PositionStatusClosing, domain.EventCloseRequested}, {domain.PositionStatusOpen, domain.EventCloseNotSent}} {
				select {
				case <-done:
					return
				default:
				}
				writing.Status = step.status
				if err := ps.UpdatePosition(ctx, &writing, dealEventFor(&writing, step.kind)); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	defer func() {
		close(done)
		wg.Wait()
	}()

	for range 200 {
		rec, err := ps.ReadDeal(ctx, p.UserID, p.DealID)
		if err != nil {
			t.Fatal(err)
		}
		last := rec.Events[len(rec.Events)-1].Kind
		closing := rec.Position.Status == domain.PositionStatusClosing
		if closing != (rec.Deal.State == domain.DealStateExiting) || closing != (last == domain.EventCloseRequested) {
			t.Fatalf("read a deal %s, a position %s and a last event %s", rec.Deal.State, rec.Position.Status, last)
		}
	}
}
