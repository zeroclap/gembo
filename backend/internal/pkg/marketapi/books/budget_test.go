package books

import (
	"testing"
	"testing/synctest"
	"time"
)

// A read takes from both venues' budgets or from neither.
func TestBudgetTakesFromAllOrNone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Budget
		for range Burst("okx") {
			if venue, _ := l.Take("okx"); venue != "" {
				t.Fatalf("refused %s within the burst", venue)
			}
		}
		venue, wait := l.Take("bybit", "okx")
		if venue != "okx" || wait != 500*time.Millisecond {
			t.Fatalf("Take = %q, %s; want okx in 500ms", venue, wait)
		}
		// bybit's budget was not spent by the refusal.
		for i := range Burst("bybit") {
			if venue, _ := l.Take("bybit"); venue != "" {
				t.Fatalf("read %d of bybit refused", i)
			}
		}
		if venue, _ := l.Take("bybit"); venue != "bybit" {
			t.Error("bybit's burst was not the limit")
		}
		// A venue named twice is read twice, and one with no budget of its own
		// has the default.
		time.Sleep(time.Hour)
		for range defaultBudget.burst / 2 {
			if venue, _ := l.Take("elsewhere", "elsewhere"); venue != "" {
				t.Fatal("refused within the burst")
			}
		}
		if venue, _ := l.Take("elsewhere", "elsewhere"); venue != "elsewhere" {
			t.Error("a venue named twice was counted once")
		}
	})
}
