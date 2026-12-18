package arbitrageworker

// What the worker stores, and when (issue #250): a row only when its terms
// changed or its quote times fell behind, a removal as soon as its pair stops
// qualifying, one pipeline for a pass.

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// rowsPerSymbol is what three venues make of one symbol: a funding and a spread
// opportunity for each of three pairs.
const rowsPerSymbol = 3 * 2

// heartbeat is every venue sending the book it has again, with a later time: no
// input changes, and the quote times a stored row carries fall behind.
func heartbeat(w *Worker, clk *clock) {
	for _, venue := range venues3 {
		held, _ := w.inputs.Ticker(venue, sym)
		now := clk.now()
		held.SourceTime, held.ReceivedAt, held.QuoteReceivedAt, held.UpdatedAt = now, now, now, now
		w.apply(tickerMsg(held), now)
	}
}

func TestAnUnchangedRowIsNotWrittenBeforeTheRefreshIntervalAndIsAfterIt(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0, WithRefreshInterval(time.Second))
	w.reload(ctx)
	settle(t, w, clk)
	if got := st.written(); got != rowsPerSymbol {
		t.Fatalf("the first recompute stored %d rows, want %d", got, rowsPerSymbol)
	}
	first := st.all()

	// Nothing changed, and a reload recomputes every pair: each row has the version
	// it was stored with.
	clk.advance(300 * time.Millisecond)
	w.reload(ctx)
	settle(t, w, clk)
	if got := st.written(); got != rowsPerSymbol {
		t.Fatalf("%d rows were stored again 300 ms after they were, with nothing changed and a refresh interval of 1 s", got-rowsPerSymbol)
	}
	for key, a := range st.all() {
		if !a.UpdatedAt.Equal(first[key].UpdatedAt) {
			t.Errorf("%s was not stored again, but its updated_at moved", key)
		}
	}

	// Once the interval has passed since it was stored, the same row is stored
	// again: its updated_at and its TTL start over.
	clk.advance(time.Second)
	w.reload(ctx)
	settle(t, w, clk)
	if got := st.written(); got != 2*rowsPerSymbol {
		t.Fatalf("%d rows were stored again after the refresh interval, want %d", got-rowsPerSymbol, rowsPerSymbol)
	}
	for key, a := range st.all() {
		if !a.UpdatedAt.After(first[key].UpdatedAt) {
			t.Errorf("%s was stored again but its updated_at did not move", key)
		}
		if a.Version != first[key].Version {
			t.Errorf("%s changed its version with nothing changed", key)
		}
	}
}

func TestAChangedRowIsStoredInThePassThatFoundItChanged(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0, WithRefreshInterval(time.Hour)) // no refresh in this test
	w.reload(ctx)
	settle(t, w, clk)
	stored, pipelines := st.written(), st.pipelines()
	before := st.all()

	// bybit's quote moves, 10 ms after the rows were stored: its two pairs change,
	// in both strategies. okx and gate's pair does not.
	clk.advance(10 * time.Millisecond)
	held, _ := w.inputs.Ticker("bybit", sym)
	held.Bid, held.Ask = held.Bid.Add(decimal.NewFromInt(1)), held.Ask.Add(decimal.NewFromInt(1))
	held.SourceTime = clk.now()
	w.apply(tickerMsg(held), clk.now())

	done, _ := w.computeDue(ctx)
	if done != 1 {
		t.Fatalf("a pass recomputed %d symbols, want 1", done)
	}
	if got := st.written() - stored; got != 4 {
		t.Errorf("the pass stored %d rows, want the 4 of bybit's two pairs", got)
	}
	if got := st.pipelines() - pipelines; got != 1 {
		t.Errorf("the pass used %d pipelines, want 1", got)
	}
	for key, a := range st.all() {
		moved := !a.UpdatedAt.Equal(before[key].UpdatedAt)
		onBybit := strings.Contains(key, "bybit")
		if moved != onBybit {
			t.Errorf("%s: stored again = %v, want %v", key, moved, onBybit)
		}
		if onBybit && a.Version == before[key].Version {
			t.Errorf("%s carries the version it had before bybit's quote moved", key)
		}
	}
}

func TestAPassIsOnePipelineWhateverItsSize(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()
	st := newMemStore()
	symbols := []string{"A/USDT:USDT", "B/USDT:USDT", "C/USDT:USDT", "D/USDT:USDT", "E/USDT:USDT"}
	world(st, t0, venues3, symbols...)
	w, clk := newWorker(st, venues3, t0)
	w.reload(ctx)

	done, _ := w.computeDue(ctx)
	if done != len(symbols) {
		t.Fatalf("the pass recomputed %d symbols, want %d", done, len(symbols))
	}
	if got := st.pipelines(); got != 1 {
		t.Errorf("%d pipelines for one pass, want 1", got)
	}
	if got := st.written(); got != len(symbols)*rowsPerSymbol {
		t.Errorf("%d rows stored, want %d", got, len(symbols)*rowsPerSymbol)
	}
	_ = clk

	// A pass that has nothing to store sends nothing.
	w.reload(ctx)
	w.computeDue(ctx)
	if got := st.pipelines(); got != 1 {
		t.Errorf("a pass with nothing changed used a pipeline (%d in all)", got)
	}
}

// What max_offer_age_ms reads is the quote times a stored row carries, not when it
// was stored. A venue that sends the same book again with a later time changes no
// input, so the worker stores the row again once per refresh interval, and a row
// whose quotes are still good is never refused for its age.
func TestMaxOfferAgeAcceptsAQuietRowThatIsStillGood(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0, WithRefreshInterval(time.Second))
	w.reload(ctx)
	settle(t, w, clk)
	initial := st.written()

	bound := domain.DealBounds{MaxOfferAgeMs: 2000}
	const tick = 100 * time.Millisecond
	var oldest time.Duration
	for i := 1; i <= 200; i++ { // 20 s: the spread opportunity's TTL is 30 s
		clk.advance(tick)
		heartbeat(w, clk)
		w.computeDue(ctx)
		if i < 15 {
			continue // the rows of the snapshot carry the quotes of the snapshot
		}
		for key, a := range st.all() {
			age, known := a.OldestQuoteAge(clk.now())
			if !known {
				t.Fatalf("%s: the age of its quotes is not known", key)
			}
			oldest = max(oldest, age)
			if short := bound.Shortfall(a, clk.now()); short != nil {
				t.Fatalf("at %s: %s is refused: %s", clk.now().Sub(t0), key, short.Message)
			}
		}
	}
	if oldest > time.Second {
		t.Errorf("a stored row was %s behind its quotes, want at most the refresh interval", oldest)
	}
	// 20 s of the same book is one store of each row a second, not one per message
	// (30 a second), and not none.
	got := st.written() - initial
	if want := 20 * rowsPerSymbol; got != want {
		t.Errorf("%d rows were stored in 20 s of quiet updates, want %d (each row once a second)", got, want)
	}
}

// The age is the quotes' own: a row whose quotes really are old is refused,
// whether or not it was stored lately.
func TestMaxOfferAgeStillRefusesARowWhoseQuotesAreOld(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0, WithRefreshInterval(time.Second))
	w.reload(ctx)
	settle(t, w, clk)

	// Three seconds with no message at all: nothing marks the symbol, and the rows
	// carry quotes that are 3.5 s old.
	clk.advance(3 * time.Second)
	w.sweep(clk.now())
	w.computeDue(ctx)
	bound := domain.DealBounds{MaxOfferAgeMs: 2000}
	for key, a := range st.all() {
		if bound.Shortfall(a, clk.now()) == nil {
			age, _ := a.OldestQuoteAge(clk.now())
			t.Errorf("%s is accepted with quotes %s old", key, age)
		}
	}
}

func TestAnUpdateThatChangesNoInputMarksARefreshOnlyForASymbolWithRows(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0, WithRefreshInterval(time.Second))

	// Nothing is stored yet: nothing carries what the update changes.
	held := st.tickers["bybit"][sym]
	w.inputs.SetTicker(held, clk.now())
	heartbeat(w, clk)
	if got := dirtySymbols(w); len(got) != 0 {
		t.Fatalf("an update that changes no input marked %v while no row of it is stored", got)
	}

	w.reload(ctx)
	settle(t, w, clk)
	heartbeat(w, clk)
	e := w.dirty[sym]
	if e == nil || !e.quiet || !e.back {
		t.Fatalf("dirty entry = %+v, want a refresh that yields to a change", e)
	}
	// It is not due before the interval has passed since the symbol was recomputed.
	if done, next := w.computeDue(ctx); done != 0 || !next.Equal(w.last[sym].Add(time.Second)) {
		t.Errorf("computeDue = %d, %s; want 0 and the end of the refresh interval %s", done, next, w.last[sym].Add(time.Second))
	}
	clk.advance(time.Second)
	if done, _ := w.computeDue(ctx); done != 1 {
		t.Errorf("the refresh was not recomputed once the interval had passed (%d)", done)
	}

	// A change while it waits makes it due at the minimum interval.
	heartbeat(w, clk)
	held, _ = w.inputs.Ticker("okx", sym)
	held.Bid = held.Bid.Add(decimal.NewFromInt(1))
	w.apply(tickerMsg(held), clk.now())
	if e := w.dirty[sym]; e == nil || e.quiet {
		t.Errorf("a change left the entry %+v, want one that is not a refresh", e)
	}
}

func TestARowIsRemovedWhenItsPairStopsQualifying(t *testing.T) {
	ctx := context.Background()
	policy := domain.DefaultQualityPolicy()
	type gone struct {
		kind domain.ArbitrageType
		a, b string
	}
	bybitPairs := func(kinds ...domain.ArbitrageType) []gone {
		var out []gone
		for _, kind := range kinds {
			out = append(out, gone{kind, "bybit", "gate"}, gone{kind, "bybit", "okx"})
		}
		return out
	}
	both := []domain.ArbitrageType{domain.ArbitrageTypeFunding, domain.ArbitrageTypeSpread}

	for _, tc := range []struct {
		name string
		do   func(st *memStore, w *Worker, clk *clock)
		gone []gone
	}{
		{
			// bybit stops sending; okx and gate go on.
			name: "a quote went stale",
			do: func(st *memStore, w *Worker, clk *clock) {
				clk.advance(policy.MaxTickerAge + time.Second)
				for _, venue := range []string{"okx", "gate"} {
					held, _ := w.inputs.Ticker(venue, sym)
					held.SourceTime = clk.now()
					w.inputs.SetTicker(held, clk.now())
					st.setTicker(held) // the collector stores what it receives
				}
				w.sweep(clk.now())
			},
			gone: bybitPairs(both...),
		},
		{
			// A spread needs no funding rate: only the funding opportunity goes.
			name: "a funding rate went stale",
			do: func(st *memStore, w *Worker, clk *clock) {
				clk.advance(policy.MaxFundingAge + time.Second)
				for _, venue := range venues3 {
					held, _ := w.inputs.Ticker(venue, sym)
					held.SourceTime = clk.now()
					w.inputs.SetTicker(held, clk.now())
					st.setTicker(held)
				}
				for _, venue := range []string{"okx", "gate"} {
					fr := st.funding[venue][sym]
					fr.FetchedAt = clk.now()
					w.inputs.SetFundingRate(fr, clk.now())
					st.setFunding(fr)
				}
				w.sweep(clk.now())
			},
			gone: bybitPairs(domain.ArbitrageTypeFunding),
		},
		{
			name: "a contract stopped trading",
			do: func(st *memStore, w *Worker, clk *clock) {
				m := market("bybit", sym)
				m.TradingStatus = domain.TradingStatusNotTrading
				st.setMarket(m)
				w.reload(ctx)
			},
			gone: bybitPairs(both...),
		},
		{
			name: "a contract was delisted",
			do: func(st *memStore, w *Worker, clk *clock) {
				st.mu.Lock()
				delete(st.markets["bybit"], sym)
				st.mu.Unlock()
				w.reload(ctx)
			},
			gone: bybitPairs(both...),
		},
		{
			name: "a venue no longer lists it",
			do: func(st *memStore, w *Worker, clk *clock) {
				st.mu.Lock()
				delete(st.tickers["bybit"], sym)
				delete(st.funding["bybit"], sym)
				st.mu.Unlock()
				w.reload(ctx)
			},
			gone: bybitPairs(both...),
		},
		{
			name: "no venue holds anything of the symbol",
			do: func(st *memStore, w *Worker, clk *clock) {
				st.mu.Lock()
				for _, venue := range venues3 {
					delete(st.tickers[venue], sym)
					delete(st.funding[venue], sym)
				}
				st.mu.Unlock()
				w.reload(ctx)
			},
			gone: func() []gone {
				var out []gone
				for _, kind := range both {
					out = append(out, gone{kind, "bybit", "gate"}, gone{kind, "bybit", "okx"}, gone{kind, "gate", "okx"})
				}
				return out
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Now()
			st := newMemStore()
			world(st, t0, venues3, sym)
			w, clk := newWorker(st, venues3, t0)
			w.reload(ctx)
			settle(t, w, clk)
			w.sweep(clk.now()) // takes note of what is usable now
			if got := len(st.all()); got != rowsPerSymbol {
				t.Fatalf("%d rows to start with, want %d", got, rowsPerSymbol)
			}
			before := st.all()
			published := len(st.published())

			tc.do(st, w, clk)
			settle(t, w, clk)

			want := map[string]bool{}
			for _, g := range tc.gone {
				want[rowKeyOf(g.kind, sym, g.a, g.b)] = true
			}
			rows := st.all()
			for key, a := range before {
				_, stored := rows[key]
				if want[key] && stored {
					t.Errorf("%s is still stored", key)
				}
				if !want[key] && !stored {
					t.Errorf("%s was removed, and its pair still qualifies", key)
				}
				if !want[key] && stored && !rows[key].UpdatedAt.Equal(a.UpdatedAt) && !strings.Contains(tc.name, "stale") {
					t.Errorf("%s was written again, and nothing of it changed", key)
				}
			}

			// Each removal was published, once, on its pair's channel, stamped with the
			// time of the pass that made it.
			announced := map[string]time.Time{}
			for _, ev := range st.published()[published:] {
				if !ev.removal {
					continue
				}
				if _, twice := announced[ev.key]; twice {
					t.Errorf("%s was announced twice", ev.key)
				}
				if ev.at.IsZero() {
					t.Errorf("the removal of %s carries no time", ev.key)
				}
				announced[ev.key] = ev.at
			}
			if got := slices.Sorted(maps.Keys(announced)); !slices.Equal(got, slices.Sorted(maps.Keys(want))) {
				t.Errorf("removals announced for %v, want %v", got, slices.Sorted(maps.Keys(want)))
			}

			// What the API reads no longer holds them.
			page, err := st.ListArbitrage(ctx, store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding})
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range page.Rows {
				if want[rowKeyOf(a.Type, a.Symbol, a.ExchangeA, a.ExchangeB)] {
					t.Errorf("ListArbitrage still returns %s %s-%s", a.Type, a.ExchangeA, a.ExchangeB)
				}
			}

			// And the worker does not announce it again.
			announcedBefore := st.removed()
			w.reload(ctx)
			settle(t, w, clk)
			if got := st.removed(); got != announcedBefore {
				t.Errorf("the next reload removed %d rows that were already gone", got-announcedBefore)
			}
		})
	}
}

// A pair that stops qualifying and then qualifies again is stored again.
func TestAPairThatQualifiesAgainIsStoredAgain(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(ctx)
	settle(t, w, clk)

	notTrading := market("bybit", sym)
	notTrading.TradingStatus = domain.TradingStatusNotTrading
	st.setMarket(notTrading)
	w.reload(ctx)
	settle(t, w, clk)
	if got := len(st.all()); got != 2 {
		t.Fatalf("%d rows while bybit is not trading, want the 2 of okx and gate", got)
	}

	st.setMarket(market("bybit", sym))
	w.reload(ctx)
	settle(t, w, clk)
	if got := len(st.all()); got != rowsPerSymbol {
		t.Errorf("%d rows after bybit trades again, want %d", got, rowsPerSymbol)
	}
}

// A quote that aged out and is sent again, with the same bid and ask and a later
// time, is usable again, and its pairs come back at once: no input changed, so
// nothing but the quote becoming usable can say so (issue #250).
func TestAStaleQuoteThatComesBackWithTheSameBookBringsItsPairsBack(t *testing.T) {
	ctx := context.Background()
	policy := domain.DefaultQualityPolicy()
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)
	w.reload(ctx)
	settle(t, w, clk)
	w.sweep(clk.now())

	// bybit says nothing for longer than a quote is good for; the others go on.
	clk.advance(policy.MaxTickerAge + time.Second)
	for _, venue := range []string{"okx", "gate"} {
		held, _ := w.inputs.Ticker(venue, sym)
		held.SourceTime = clk.now()
		w.inputs.SetTicker(held, clk.now())
		st.setTicker(held)
	}
	w.sweep(clk.now())
	settle(t, w, clk)
	if got := len(st.all()); got != 2 {
		t.Fatalf("%d rows while bybit's quote is stale, want the 2 of okx and gate", got)
	}

	// Its venue sends the same book again, now.
	held, _ := w.inputs.Ticker("bybit", sym)
	held.SourceTime, held.ReceivedAt, held.QuoteReceivedAt = clk.now(), clk.now(), clk.now()
	w.apply(tickerMsg(held), clk.now())
	if got := changed(w); !slices.Equal(got, []string{sym}) {
		t.Fatalf("the quote is usable again but marked %v for a recompute, want %s", got, sym)
	}
	settle(t, w, clk)
	if got := len(st.all()); got != rowsPerSymbol {
		t.Errorf("%d rows after the quote came back, want %d", got, rowsPerSymbol)
	}
}

// What the store did not take is not remembered as stored, so that the next
// recompute stores it again, and the next removal removes it again.
func TestAWriteThatFailsIsTriedAgain(t *testing.T) {
	ctx := context.Background()
	t0 := time.Now()
	st := newMemStore()
	world(st, t0, venues3, sym)
	w, clk := newWorker(st, venues3, t0)

	st.setWriteErr(errors.New("redis is down"))
	w.reload(ctx)
	if done, _ := w.computeDue(ctx); done != 1 {
		t.Fatalf("the pass recomputed %d symbols, want 1", done)
	}
	if got := st.written(); got != 0 {
		t.Fatalf("%d rows stored by a store that is down", got)
	}
	if len(w.stored[sym]) != 0 {
		t.Errorf("the worker remembers %d rows the store did not take", len(w.stored[sym]))
	}
	if e := w.dirty[sym]; e == nil || !e.all {
		t.Fatalf("dirty entry = %+v, want the symbol marked for every pair, to try again", e)
	}

	st.setWriteErr(nil)
	clk.advance(time.Second)
	settle(t, w, clk)
	if got := len(st.all()); got != rowsPerSymbol {
		t.Errorf("%d rows once the store was back, want %d", got, rowsPerSymbol)
	}

	// A removal the store did not take is asked for again.
	st.mu.Lock()
	delete(st.tickers["bybit"], sym)
	delete(st.funding["bybit"], sym)
	st.mu.Unlock()
	st.setWriteErr(errors.New("redis is down"))
	w.reload(ctx)
	w.computeDue(ctx)
	if got := len(st.all()); got != rowsPerSymbol {
		t.Fatalf("a store that is down removed rows (%d left)", got)
	}
	st.setWriteErr(nil)
	clk.advance(time.Second)
	settle(t, w, clk)
	if got := len(st.all()); got != 2 {
		t.Errorf("%d rows after the removal was tried again, want the 2 of okx and gate", got)
	}
}

// The channels a pair's opportunities are published on end in the pair, never in
// the names the worker subscribes to (a ticker or a funding rate of a venue), so
// that a write is never read as an update of a venue (issue #250).
func TestThePairChannelsAreNotUpdatesOfAVenue(t *testing.T) {
	glob := func(pattern string) *regexp.Regexp {
		return regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$")
	}
	channels := []string{
		rediskey.ArbitragePairPubSub("funding", "BTC/USDT:USDT", "bybit", "okx"),
		rediskey.ArbitragePairPubSub("spread", "BTC/USDT:USDT", "bybit", "okx"),
		rediskey.TickerSymbolPubSub("bybit", "BTC/USDT:USDT"),
	}
	for _, pattern := range patterns {
		for _, channel := range channels {
			if glob(pattern).MatchString(channel) {
				t.Errorf("%s matches %s, so a worker would read it as an update", pattern, channel)
			}
		}
		// The check is not vacuous.
		if !glob(pattern).MatchString(rediskey.TickerPubSub("bybit")) && !glob(pattern).MatchString(rediskey.FundingRatePubSub("bybit")) {
			t.Errorf("%s matches neither venue channel: the glob in this test is wrong", pattern)
		}
	}
}
