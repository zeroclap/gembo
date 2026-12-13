package pacer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestNoWindowHoldsMoreThanTheBudget(t *testing.T) {
	for _, budget := range []struct {
		requests int
		per      time.Duration
	}{
		{180, 5 * time.Second},
		{150, 5 * time.Minute},
		{3, 2 * time.Second}, // does not divide into nanoseconds
		{60, 10 * time.Second},
		{1, time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			p := New(budget.requests, budget.per)
			var sent []time.Time
			for range 3 * budget.requests {
				if err := p.Wait(context.Background()); err != nil {
					t.Fatal(err)
				}
				sent = append(sent, time.Now())
			}
			for i := budget.requests; i < len(sent); i++ {
				if span := sent[i].Sub(sent[i-budget.requests]); span < budget.per {
					t.Fatalf("%d per %s: requests %d to %d went within %s", budget.requests, budget.per, i-budget.requests, i, span)
				}
			}
			// And the budget is used: it is not spaced further apart than needed.
			if took, most := sent[len(sent)-1].Sub(sent[0]), 3*budget.per; took > most {
				t.Errorf("%d per %s: %d requests took %s", budget.requests, budget.per, len(sent), took)
			}
		})
	}
}

func TestAnIdlePacerDoesNotSaveUpABurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := New(2, time.Second)
		ctx := context.Background()
		_ = p.Wait(ctx)
		time.Sleep(time.Minute)
		start := time.Now()
		for range 3 {
			_ = p.Wait(ctx)
		}
		if took := time.Since(start); took != time.Second {
			t.Errorf("three requests after a minute idle took %s, want 1s", took)
		}
	})
}

func TestWaitGoesByTheContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		for range 5 {
			if err := Wait(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		if time.Since(start) != 0 {
			t.Errorf("a context without a pacer waited %s", time.Since(start))
		}

		ctx, cancel := context.WithTimeout(With(context.Background(), New(1, time.Hour)), time.Minute)
		defer cancel()
		if err := Wait(ctx); err != nil {
			t.Fatal(err)
		}
		if err := Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting past the context's end = %v", err)
		}
	})
}
