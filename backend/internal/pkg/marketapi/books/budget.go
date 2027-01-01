package books

import (
	"math"
	"sync"
	"time"
)

// venueBudget is how often one venue's books are read: so many a second, with a
// burst of so many.
type venueBudget struct {
	perSecond float64
	burst     int
}

// budgets keeps a program's book reads to about a tenth of each venue's
// documented IP limit (#162 §4), which the collectors on the same address also
// spend: a script looping over pairs is refused, and they are not starved.
var budgets = map[string]venueBudget{
	"bybit":   {10, 20}, // ~600 requests in 5 s, shared by the market endpoints
	"aster":   {2, 10},  // 2,400 weight a minute, and a 50-level book weighs 2 (measured 2026-12-18)
	"binance": {2, 10},  // 2,400 weight a minute, and a 50-level book weighs 2
	"bitget":  {2, 10},  // 20 requests a second (documented, issue #247)
	"okx":     {2, 10},  // 40 requests in 2 s
	"gate":    {2, 10},  // 200 requests in 10 s
	"htx":     {10, 20}, // 800 market data requests a second documented, not measured (issue #244)
	// 2,000 weight in 30 s, shared by every public call, and a book of up to
	// 100 levels weighs 10.
	"kucoin": {0.5, 5},
	// 1,200 weight a minute, and a book weighs 2: the venue's published figures,
	// not measured (issue #246).
	"hyperliquid": {1, 5},
	// 600 requests of the order book in 10 s, documented (issue #337).
	"whitebit": {6, 10},
}

// defaultBudget is for a venue that has no budget of its own.
var defaultBudget = venueBudget{1, 5}

func budgetOf(venue string) venueBudget {
	if b, ok := budgets[venue]; ok {
		return b
	}
	return defaultBudget
}

// Burst is how many reads of a venue's books a full budget lets through at once.
func Burst(venue string) int {
	return budgetOf(venue).burst
}

// Budget is a token bucket per venue. It never waits: a read over budget is
// refused, and whoever asked is told to come back. The zero value is full.
type Budget struct {
	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	at     time.Time // when tokens was last brought up to date
}

// Take takes one read from each venue's budget, from all of them or from none.
// When one has none left it is returned, with how long until it has.
func (l *Budget) Take(venues ...string) (refused string, wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
	}
	now := time.Now()
	want := map[string]float64{}
	for _, v := range venues {
		want[v]++
	}
	for _, v := range venues {
		budget := budgetOf(v)
		b := l.buckets[v]
		if b == nil {
			b = &bucket{tokens: float64(budget.burst), at: now}
			l.buckets[v] = b
		}
		b.tokens = math.Min(float64(budget.burst), b.tokens+now.Sub(b.at).Seconds()*budget.perSecond)
		b.at = now
		if missing := want[v] - b.tokens; missing > 0 {
			return v, time.Duration(missing / budget.perSecond * float64(time.Second))
		}
	}
	for v, n := range want {
		l.buckets[v].tokens -= n
	}
	return "", 0
}
