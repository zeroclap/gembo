package positionmanager

// Tests of the work orders (issue #362): what sends a chunk, what stops it, what
// a chunk makes of the order, and what a restart makes of one. The order path
// table (order_guard_test.go) runs them under every mode and the switches.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// quickLookups makes the lookups of a failed order not wait.
func quickLookups(t *testing.T) {
	was := lookupDelays
	lookupDelays = []time.Duration{0, 0}
	t.Cleanup(func() { lookupDelays = was })
}

type workTest struct {
	t    *testing.T
	tr   *Trader
	ps   *mockPositionStore
	ms   *mockMarketStore
	v    venues
	work *domain.WorkOrder
	eval *workEvaluator
	// clock is the time the trader of a test reads, zero for the real one; the
	// quotes are stamped with it.
	clock time.Time
}

// quotes sets both venues' tickers and books: bybit's (long) and okx's (short),
// each a bid and an ask.
func (w *workTest) quotes(longBid, longAsk, shortBid, shortAsk string) {
	var age time.Duration
	if !w.clock.IsZero() {
		age = time.Since(w.clock)
	}
	w.ms.setQuote("bybit", limitsSymbol, dec(longBid), dec(longAsk), age)
	w.ms.setQuote("okx", limitsSymbol, dec(shortBid), dec(shortAsk), age)
	w.tr.depthReaders = books{
		&fakeBook{bids: [][2]string{{longBid, "1000000"}}, asks: [][2]string{{longAsk, "1000000"}}},
		&fakeBook{bids: [][2]string{{shortBid, "1000000"}}, asks: [][2]string{{shortAsk, "1000000"}}},
	}.readers()
}

// The quotes of most tests: going in the short is 0.2 % above the long, and
// coming out it costs about as much.
func (w *workTest) wide() { w.quotes("49999", "50001", "50099", "50101") }

// converged is the quotes at which the venues agree.
func (w *workTest) converged() { w.quotes("49999", "50001", "49999", "50001") }

func rule(figure domain.Figure, op domain.RuleOp, limit string) domain.Rule {
	return domain.Rule{Conditions: []domain.Condition{{Figure: figure, Op: op, Limit: dec(limit)}}}
}

// quoteVenues sets both venues' tickers and books.
func quoteVenues(tr *Trader, longBid, longAsk, shortBid, shortAsk string) {
	(&workTest{tr: tr, ms: tr.marketStore.(*mockMarketStore)}).quotes(longBid, longAsk, shortBid, shortAsk)
}

// armWork gives the trader the work order of the deal of p's open, which enters
// while the spread is over 0.1, and the quotes it is judged on. edit changes it
// before it is stored.
func armWork(tr *Trader, ps *mockPositionStore, p *domain.Position,
	edit func(*domain.WorkOrder, *domain.EntryTerms, *domain.ExitTerms)) *domain.WorkOrder {
	d := armedDeal(p)
	tr.armed = newArmedEntries(ps)
	tr.work = newWorkOrders(ps)
	tr.work.holdBackoff, tr.work.bookBackoff, tr.work.bookSpacing = 0, 0, 0
	entry := &domain.EntryTerms{
		Rules: []domain.Rule{rule(domain.FigureSpread, domain.OpAbove, "0.1")}, ChunkSize: dec("0.004"),
		MaxImpactPct: dec("0.5"), ExpiresAt: time.Now().Add(time.Hour),
	}
	exit := &domain.ExitTerms{}
	order := &domain.WorkOrder{
		ID: "work-1", UserID: d.UserID, DealID: d.ID, Phase: domain.WorkEntry, State: domain.WorkWaiting,
		Entry: entry, Symbol: limitsSymbol, LongExchangeID: "bybit", ShortExchangeID: "okx",
		Strategy: d.Strategy, Request: d.Request, CreatedAt: time.Now(),
	}
	if edit != nil {
		edit(order, entry, exit)
	}
	if len(exit.Rules) > 0 || !exit.StopLossSpreadPct.IsZero() || exit.MaxHoldMs != 0 {
		order.Exit = exit
	}
	ps.deals, ps.works = append(ps.deals, d), append(ps.works, order)
	quoteVenues(tr, "49999", "50001", "50099", "50101")
	return order
}

// newWorkTest is a trader with one armed rule deal of 0.01 on each leg, which
// enters in chunks of 0.004.
func newWorkTest(t *testing.T, edit ...func(*domain.EntryTerms, *domain.ExitTerms)) *workTest {
	t.Helper()
	ps, v := newMockPositionStore(), newVenues()
	tr, _ := guardedTrader(ps, v, openSettings())
	order := armWork(tr, ps, pendingPosition("work", domain.SizeTypeQuantity, "0.01", "", 0),
		func(_ *domain.WorkOrder, e *domain.EntryTerms, x *domain.ExitTerms) {
			for _, f := range edit {
				f(e, x)
			}
		})
	w := &workTest{t: t, tr: tr, ps: ps, ms: tr.marketStore.(*mockMarketStore), v: v, work: order}
	w.eval = newWorkEvaluator(tr)
	w.eval.open = nil
	return w
}

// The order paths of work orders (order_guard_test.go).

// runWorkOrder is one evaluation and what the executor does with its answers.
func runWorkOrder(_ *testing.T, tr *Trader, _ *domain.Position) {
	e := newWorkEvaluator(tr)
	e.open = nil
	(&workTest{tr: tr, eval: e}).tick()
}

func armFirstChunk(tr *Trader, ps *mockPositionStore, p *domain.Position) {
	armWork(tr, ps, p, func(_ *domain.WorkOrder, e *domain.EntryTerms, _ *domain.ExitTerms) {
		e.ChunkSize = dec("0.01")
	})
}

// entered makes p, which holds 0.1 on each leg, the position of the order, with
// total the size it was armed for.
func entered(tr *Trader, ps *mockPositionStore, p *domain.Position, total string,
	edit func(*domain.WorkOrder, *domain.EntryTerms, *domain.ExitTerms)) {
	asked := *p
	asked.SizeType, asked.RequestedSize = domain.SizeTypeQuantity, dec(total)
	order := armWork(tr, ps, &asked, edit)
	now := time.Now()
	order.PositionID, p.DealID, p.MaxImpactPct = p.ID, order.DealID, dec("0.5")
	p.SizeType, p.RequestedSize = domain.SizeTypeQuantity, dec("0.1")
	order.Chunks = 1
	order.Progress = domain.WorkProgress{
		EntryDone: dec("0.1"), EntryBaseQty: dec("0.1"), EntryLongValue: dec("5000"), EntryShortValue: dec("5010"),
		EntryChunks: 1, EntryRule: 1, FirstFillAt: &now,
	}
}

func armLaterChunk(tr *Trader, ps *mockPositionStore, p *domain.Position) {
	entered(tr, ps, p, "0.2", func(_ *domain.WorkOrder, e *domain.EntryTerms, _ *domain.ExitTerms) {
		e.ChunkSize = dec("0.05")
	})
}

// armExit arms the exit of a held position, by a rule that the quotes meet.
func armExit(edit func(*domain.ExitTerms)) func(*Trader, *mockPositionStore, *domain.Position) {
	return func(tr *Trader, ps *mockPositionStore, p *domain.Position) {
		entered(tr, ps, p, "0.1", func(o *domain.WorkOrder, _ *domain.EntryTerms, x *domain.ExitTerms) {
			o.Phase = domain.WorkExit
			x.SizeType = domain.SizeTypeQuantity
			x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")}
			if edit != nil {
				edit(x)
			}
		})
		quoteVenues(tr, "49999", "50001", "49999", "50001")
	}
}

// armInterrupted is an entry whose second chunk, 0.05, was being sent: the long
// leg filled and the short one did not, and the start has counted the fill.
func armInterrupted(tr *Trader, ps *mockPositionStore, p *domain.Position) {
	entered(tr, ps, p, "0.2", nil)
	order := ps.works[0]
	order.State, order.Chunks = domain.WorkSending, 2
	p.LongFilledQty, p.LongFilledBaseQty = dec("0.15"), dec("0.15")
	long := orderIntent(p, "long", "open", dec("0.05"))
	long.Status, long.FilledQty, long.FilledBaseQty, long.AveragePrice = "closed", dec("0.05"), dec("0.05"), dec("50000")
	short := orderIntent(p, "short", "open", dec("0.05"))
	short.Status = "failed"
	for _, o := range []*domain.ExchangeOrder{&long, &short} {
		o.WorkOrderID, o.WorkChunk, o.ClientOrderID = "work-1", 2, "chunk-2-"+o.Leg
		if err := ps.CreateOrder(context.Background(), o); err != nil {
			panic(err)
		}
	}
}

// tick is one evaluation and what the executor does with its answers.
func (w *workTest) tick() {
	ctx := context.Background()
	w.eval.tick(ctx)
	for {
		select {
		case s := <-w.tr.work.ready:
			w.tr.runWork(ctx, s)
		default:
			return
		}
	}
}

func (w *workTest) position() *domain.Position {
	for _, p := range w.ps.positions {
		return p
	}
	return nil
}

// held fails the test unless each leg holds qty base units.
func (w *workTest) held(qty string) {
	w.t.Helper()
	p := w.position()
	if p == nil {
		w.t.Fatalf("no position; the order is %s held by %q %s", w.work.State, w.work.HoldReason, w.work.HoldDetail)
	}
	if long, short := legBaseQty(p, "long"), legBaseQty(p, "short"); !long.Equal(dec(qty)) || !short.Equal(dec(qty)) {
		w.t.Fatalf("legs hold %s and %s, want %s each; order %s/%s held by %q %s", long, short, qty,
			w.work.Phase, w.work.State, w.work.HoldReason, w.work.HoldDetail)
	}
}

func (w *workTest) orderIs(phase domain.WorkPhase, state domain.WorkState, reason string) {
	w.t.Helper()
	o := w.work
	if o.Phase != phase || o.State != state || o.EndReason != reason {
		w.t.Errorf("order %s/%s %q (entry %q), held by %q %s; want %s/%s %q", o.Phase, o.State, o.EndReason,
			o.EntryEndReason, o.HoldReason, o.HoldDetail, phase, state, reason)
	}
}

// entered runs ticks until the entry has nothing more to do.
func (w *workTest) entered() {
	w.t.Helper()
	for range 10 {
		if w.work.Phase != domain.WorkEntry || w.work.State == domain.WorkEnded {
			return
		}
		w.tick()
	}
	w.t.Fatalf("still entering: %s, held by %q %s", w.work.State, w.work.HoldReason, w.work.HoldDetail)
}

func TestAnEntryGoesInByChunks(t *testing.T) {
	w := newWorkTest(t)
	w.tick()
	w.held("0.004")
	w.orderIs(domain.WorkEntry, domain.WorkWaiting, "")
	if got := w.work.Progress; !got.EntryBaseQty.Equal(dec("0.004")) || got.EntryChunks != 1 || got.EntryRule != 1 {
		t.Errorf("progress %+v", got)
	}
	w.tick()
	w.held("0.008")
	w.tick()
	w.held("0.01")
	w.orderIs(domain.WorkEntry, domain.WorkEnded, domain.WorkComplete)
	// Both legs of the fake venues fill at 50,000.
	if got := w.work.Progress.EntrySpread(); !got.Valid || !got.Decimal.IsZero() {
		t.Errorf("entry spread %v", got)
	}
	orders, err := w.ps.ListOrdersByPosition(context.Background(), "", w.position().ID)
	if err != nil {
		t.Fatal(err)
	}
	chunks := map[int]int{}
	for _, o := range orders {
		if o.WorkOrderID != "work-1" || o.Unapplied {
			t.Errorf("order %s %s chunk %d of %q, unapplied %v", o.Leg, o.Action, o.WorkChunk, o.WorkOrderID, o.Unapplied)
		}
		chunks[o.WorkChunk]++
	}
	if chunks[1] != 2 || chunks[2] != 2 || chunks[3] != 2 || len(chunks) != 3 {
		t.Errorf("orders by chunk %v", chunks)
	}
}

func TestAnEntryWaitsForItsRule(t *testing.T) {
	w := newWorkTest(t)
	w.converged()
	w.tick()
	if got := w.v.received(); len(got) != 0 || w.position() != nil {
		t.Fatalf("sent %v", got)
	}
	w.orderIs(domain.WorkEntry, domain.WorkWaiting, "")
	w.wide()
	w.tick()
	w.held("0.004")
}

func TestARuleIsConfirmedBeforeAChunk(t *testing.T) {
	w := newWorkTest(t, func(e *domain.EntryTerms, _ *domain.ExitTerms) { e.ConfirmForMs = 5000 })
	w.clock = time.Now()
	w.tr.work.now = func() time.Time { return w.clock }
	// after moves the clock and looks at quotes of then.
	after := func(d time.Duration, quote func()) {
		w.clock = w.clock.Add(d)
		quote()
		w.tick()
	}
	after(0, w.wide)
	after(4*time.Second, w.wide)
	if got := w.v.received(); len(got) != 0 {
		t.Fatalf("sent before the rule held for 5 s: %v", got)
	}
	// A break starts the wait again.
	after(0, w.converged)
	after(2*time.Second, w.wide)
	after(4*time.Second, w.wide)
	if got := w.v.received(); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}
	after(2*time.Second, w.wide)
	w.held("0.004")
}

// Rules that are changed while one is being confirmed are confirmed from the
// start: how long the old one held counts for nothing.
func TestChangedRulesAreConfirmedAgain(t *testing.T) {
	w := newWorkTest(t, func(e *domain.EntryTerms, _ *domain.ExitTerms) { e.ConfirmForMs = 5000 })
	w.clock = time.Now()
	w.tr.work.now = func() time.Time { return w.clock }
	after := func(d time.Duration) {
		w.clock = w.clock.Add(d)
		w.wide()
		w.tick()
	}
	after(0)
	after(4 * time.Second)
	w.work.Entry.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAbove, "0.05")}
	after(2 * time.Second) // 6 s after the first rule held, 0 s after the new one
	after(4 * time.Second)
	if got := w.v.received(); len(got) != 0 {
		t.Fatalf("sent before the changed rule held for 5 s: %v", got)
	}
	after(time.Second)
	w.held("0.004")
}

// funding stores each venue's rate per 8 hours.
func (w *workTest) funding(long, short string) {
	w.ms.setFunding("bybit", limitsSymbol, dec(long))
	w.ms.setFunding("okx", limitsSymbol, dec(short))
}

// The funding of the pair is recorded as it was at the first fill and at the
// end, to judge afterwards whether waiting paid.
func TestTheFundingAtFirstFillAndAtTheEndIsRecorded(t *testing.T) {
	w := newWorkTest(t)
	w.funding("0.0001", "0.0005")
	w.tick()
	w.held("0.004")
	w.funding("0.0001", "0.0002")
	w.entered()
	w.orderIs(domain.WorkEntry, domain.WorkEnded, domain.WorkComplete)
	for name, got := range map[string]decimal.NullDecimal{
		"43.8": w.work.Baseline.FundingAPRAtFill, "10.95": w.work.Baseline.FundingAPRAtEnd,
	} {
		if !got.Valid || !got.Decimal.Equal(dec(name)) {
			t.Errorf("funding = %v, want %s", got, name)
		}
	}
}

// A rule of two conditions needs both, and an exit on funding alone takes
// whatever the spread costs.
func TestRulesOnFundingAndSpread(t *testing.T) {
	w := newWorkTest(t, exitBy("", func(x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureFundingAPR, domain.OpBelow, "0")}
	}), func(e *domain.EntryTerms, _ *domain.ExitTerms) {
		e.Rules = []domain.Rule{{Conditions: []domain.Condition{
			{Figure: domain.FigureFundingAPR, Op: domain.OpAbove, Limit: dec("10")},
			{Figure: domain.FigureSpread, Op: domain.OpAbove, Limit: dec("0.1")},
		}}}
	})
	nothingSent := func(why string) {
		t.Helper()
		w.tick()
		if got := w.v.received(); len(got) != 0 {
			t.Fatalf("%s: sent %v", why, got)
		}
	}
	nothingSent("no funding rate is known")
	w.funding("0.0001", "0.00011") // about 1 % a year
	nothingSent("the funding is under the limit")
	w.funding("0.0001", "0.0005") // about 44 % a year
	w.converged()
	nothingSent("the spread is under the limit")

	w.wide()
	w.entered()
	w.held("0.01")
	w.tick()
	w.held("0.01")
	w.funding("0.0005", "0.0001")
	w.tick()
	if p := w.position(); p.Status != domain.PositionStatusClosed || p.CloseReason != domain.CloseReasonExitRule {
		t.Errorf("position %s closed by %q, held by %q %s", p.Status, p.CloseReason, w.work.HoldReason, w.work.HoldDetail)
	}
}

func TestARuleThatHoldsAtTheBestPricesOnlySendsNothing(t *testing.T) {
	w := newWorkTest(t)
	w.tr.depthReaders = books{
		&fakeBook{bids: [][2]string{{"49999", "1000000"}}, asks: [][2]string{{"50001", "0.0001"}, {"50090", "1000000"}}},
		&fakeBook{bids: [][2]string{{"50099", "1000000"}}, asks: [][2]string{{"50101", "1000000"}}},
	}.readers()
	w.tick()
	if got := w.v.received(); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}
}

func TestAnEntryExpiresWithWhatItHolds(t *testing.T) {
	w := newWorkTest(t, func(_ *domain.EntryTerms, x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")}
	})
	w.tick()
	w.held("0.004")
	w.work.Entry.ExpiresAt = time.Now().Add(-time.Second)
	w.tick()
	w.orderIs(domain.WorkExit, domain.WorkWaiting, "")
	if w.work.EntryEndReason != domain.WorkExpired {
		t.Errorf("the entry ended %q", w.work.EntryEndReason)
	}
	w.held("0.004")
}

func TestAnEntryThatExpiresEmptyExpiresItsDeal(t *testing.T) {
	w := newWorkTest(t)
	w.converged()
	w.work.Entry.ExpiresAt = time.Now().Add(-time.Second)
	expired := time.Now().Add(-time.Second)
	w.ps.deals[0].ExpiresAt = &expired
	w.tick()
	w.orderIs(domain.WorkEntry, domain.WorkEnded, domain.WorkExpired)
	if d := w.ps.deals[0]; d.State != domain.DealStateExpired {
		t.Errorf("the deal is %s", d.State)
	}
}

// exitBy enters in one chunk and exits by these terms, in chunks of chunk.
func exitBy(chunk string, edit func(*domain.ExitTerms)) func(*domain.EntryTerms, *domain.ExitTerms) {
	return func(e *domain.EntryTerms, x *domain.ExitTerms) {
		e.ChunkSize = dec("0")
		x.SizeType = domain.SizeTypeQuantity
		if chunk != "" {
			x.ChunkSize = dec(chunk)
		}
		edit(x)
	}
}

func TestAnExitComesOutByChunks(t *testing.T) {
	w := newWorkTest(t, exitBy("0.004", func(x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")}
	}))
	w.entered()
	w.held("0.01")
	w.orderIs(domain.WorkExit, domain.WorkWaiting, "")
	w.tick()
	w.held("0.01") // the spread has not converged

	w.converged()
	w.tick()
	w.held("0.006")
	w.orderIs(domain.WorkExit, domain.WorkWaiting, "")
	w.tick()
	// 0.002 is left, under the chunk: the last chunk closes the position.
	w.held("0.002")
	w.tick()
	p := w.position()
	if p.Status != domain.PositionStatusClosed || p.CloseReason != domain.CloseReasonExitRule {
		t.Fatalf("position %s closed by %q; order %s/%s held by %q %s", p.Status, p.CloseReason,
			w.work.Phase, w.work.State, w.work.HoldReason, w.work.HoldDetail)
	}
	w.orderIs(domain.WorkExit, domain.WorkEnded, string(domain.CloseReasonExitRule))
	if got := w.work.Progress; !got.ExitBaseQty.Equal(dec("0.01")) || got.ExitChunks != 3 {
		t.Errorf("progress %+v", got)
	}
}

func TestAnExitRuleThatClosesAllAtOnce(t *testing.T) {
	w := newWorkTest(t, exitBy("0.004", func(x *domain.ExitTerms) {
		r := rule(domain.FigureSpread, domain.OpAtMost, "0.05")
		r.AllAtOnce = true
		x.Rules = []domain.Rule{r}
	}))
	w.entered()
	w.converged()
	w.tick()
	if p := w.position(); p.Status != domain.PositionStatusClosed {
		t.Fatalf("position %s", p.Status)
	}
}

func TestAStopLossClosesAll(t *testing.T) {
	w := newWorkTest(t, exitBy("0.004", func(x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")}
		x.StopLossSpreadPct = dec("1")
	}))
	w.entered()
	w.tick()
	w.held("0.01")
	w.quotes("49999", "50001", "50799", "50801")
	w.tick()
	p := w.position()
	if p.Status != domain.PositionStatusClosed || p.CloseReason != domain.CloseReasonExitStopLoss {
		t.Fatalf("position %s closed by %q", p.Status, p.CloseReason)
	}
	w.orderIs(domain.WorkExit, domain.WorkEnded, string(domain.CloseReasonExitStopLoss))
}

func TestAMaxHoldClosesOrKeeps(t *testing.T) {
	for _, keep := range []bool{false, true} {
		w := newWorkTest(t, exitBy("", func(x *domain.ExitTerms) {
			x.MaxHoldMs = time.Hour.Milliseconds()
			x.AtMaxHold = domain.AtMaxHoldClose
			if keep {
				x.AtMaxHold = domain.AtMaxHoldKeep
			}
		}))
		w.entered()
		past := time.Now().Add(-2 * time.Hour)
		w.work.Progress.FirstFillAt = &past
		w.tick()
		p := w.position()
		if keep {
			w.held("0.01")
			w.orderIs(domain.WorkExit, domain.WorkEnded, domain.WorkKeptAtMaxHold)
			continue
		}
		if p.Status != domain.PositionStatusClosed || p.CloseReason != domain.CloseReasonExitMaxHold {
			t.Errorf("position %s closed by %q", p.Status, p.CloseReason)
		}
	}
}

func TestAnExitThatIsSwitchedOffWaits(t *testing.T) {
	w := newWorkTest(t, exitBy("", func(x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")}
	}))
	w.entered()
	off := openSettings()
	off.Automatic.ExitOrder = false
	setGuard(w.tr, off)
	w.converged()
	w.tick()
	w.held("0.01")
	w.orderIs(domain.WorkExit, domain.WorkWaiting, "")
	if w.work.HoldReason != "order_guard/path_off" {
		t.Errorf("held by %q %s", w.work.HoldReason, w.work.HoldDetail)
	}
	setGuard(w.tr, openSettings())
	w.tick()
	if p := w.position(); p.Status != domain.PositionStatusClosed {
		t.Errorf("position %s", p.Status)
	}
}

// The kill switch holds back an entry chunk and never an exit.
func TestTheKillSwitchHoldsEntriesOnly(t *testing.T) {
	w := newWorkTest(t, func(_ *domain.EntryTerms, x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")}
	})
	w.tick()
	w.held("0.004")
	state := setGuard(w.tr, openSettings())
	if err := state.SetKillSwitch(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	w.tick()
	w.held("0.004")
	if w.work.HoldReason != "order_guard/kill_switch" {
		t.Errorf("held by %q %s", w.work.HoldReason, w.work.HoldDetail)
	}
	w.work.Entry.ExpiresAt = time.Now().Add(-time.Second)
	w.tick()
	w.converged()
	w.tick()
	if p := w.position(); p.Status != domain.PositionStatusClosed {
		t.Errorf("position %s held by %q %s", p.Status, w.work.HoldReason, w.work.HoldDetail)
	}
}

// failingShort replaces the short venue with one that says how every order goes.
func (w *workTest) failingShort(how callResult, lookup error) *fakeVenue {
	f := newFakeVenue("okx")
	f.script = func(int, venueCall) callResult { return how }
	f.lookupErr = lookup
	reg := base.NewPrivateExchangeRegistry()
	reg.Register(w.v.bybit)
	reg.Register(f)
	w.tr.registry = reg
	return f
}

func TestALegThatFailsIsCutBackAndEndsTheEntry(t *testing.T) {
	w := newWorkTest(t)
	w.tick()
	w.failingShort(refuses, nil)
	w.tick()
	w.held("0.004")
	w.orderIs(domain.WorkEntry, domain.WorkEnded, domain.WorkLegFailed)
	if got := w.work.Progress; !got.EntryBaseQty.Equal(dec("0.004")) {
		t.Errorf("progress %+v", got)
	}
}

func TestAnOrderWithAnUnknownResultEndsTheOrder(t *testing.T) {
	w := newWorkTest(t)
	quickLookups(t)
	w.tick()
	w.failingShort(loses, errTimeout)
	w.tick()
	w.orderIs(domain.WorkEntry, domain.WorkEnded, domain.WorkUnknownOrder)
}

func TestARestartEndsAnInterruptedEntry(t *testing.T) {
	w := newWorkTest(t, func(_ *domain.EntryTerms, x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")}
	})
	w.tick()
	// The second chunk's orders are out and filled when the process stops.
	p := w.position()
	for _, leg := range []string{"long", "short"} {
		o := orderIntent(p, leg, "open", baseQtyToContracts(dec("0.004"), legContractSize(p, leg)))
		o.WorkOrderID, o.WorkChunk, o.Unapplied, o.Status = "work-1", 2, true, "closed"
		o.FilledQty, o.FilledBaseQty, o.AveragePrice = o.RequestedQty, dec("0.004"), dec("50000")
		o.ClientOrderID = "chunk-2-" + leg
		if err := w.ps.CreateOrder(context.Background(), &o); err != nil {
			t.Fatal(err)
		}
	}
	w.work.State, w.work.Chunks = domain.WorkSending, 2
	if err := w.tr.applyFoundFills(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := w.tr.recoverWorkOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.held("0.008")
	w.orderIs(domain.WorkExit, domain.WorkWaiting, "")
	if w.work.EntryEndReason != domain.WorkInterrupted || !w.work.Progress.EntryBaseQty.Equal(dec("0.008")) {
		t.Errorf("entry ended %q with %s", w.work.EntryEndReason, w.work.Progress.EntryBaseQty)
	}
	before := len(w.v.received())
	w.tick()
	if got := len(w.v.received()); got != before {
		t.Errorf("an entry order was sent again")
	}
}

// Every event of a work order can be read back.
func TestWorkEventsAreRecorded(t *testing.T) {
	w := newWorkTest(t)
	w.tick()
	w.tick()
	w.tick()
	seen := map[domain.DealEventKind]int{}
	for _, e := range w.ps.events {
		seen[e.Kind]++
		// A position's events get their deal from the database.
		work := e.Kind == domain.EventWorkChunk || e.Kind == domain.EventWorkEnded || e.Kind == domain.EventTriggered
		if (work && e.DealID == "") || !json.Valid(e.Payload) {
			t.Errorf("event %s: deal %q, payload %s", e.Kind, e.DealID, e.Payload)
		}
	}
	if seen[domain.EventTriggered] != 1 || seen[domain.EventWorkChunk] != 2 || seen[domain.EventWorkEnded] != 1 {
		t.Errorf("events %v", seen)
	}
}
