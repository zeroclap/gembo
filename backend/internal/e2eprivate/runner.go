package e2eprivate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const (
	// testLeverage is the leverage every position is opened at: the ci profile's
	// cap, so that an order of up to 10 USDT needs about 5 USDT of margin on
	// each leg and the accounts' 10 USDT minimum is enough.
	testLeverage = 2
	// cleanupBudget bounds the cleanup, which runs after the deadline.
	cleanupBudget = 3 * time.Minute
	// depthCandidates is how many of a pair's cheapest markets have their order
	// books read, at most.
	depthCandidates = 20
	// marketDataWait is how long the collectors are given to fill the store.
	marketDataWait = 3 * time.Minute
	// minTickersPerVenue is how many usable tickers a venue must have in the
	// store before a selection is made from it.
	minTickersPerVenue = 50
	// ledgerPoll is how often the reconciliation is asked, which only changes
	// when position-manager has read the ledger.
	ledgerPoll = 10 * time.Second
)

var errTimeout = errors.New("timed out")

// runner is one run.
type runner struct {
	env  Env
	spec Spec
	t    Timing
	clk  Clock
	rep  Report
	out  io.Writer

	snap   Snapshot
	chosen map[Pair]Candidate
	pairs  []Pair
	// topUpCaps are the caps of automatic top-ups the stack published.
	topUpCaps config.MarginTopUpCaps
	books     map[string]*base.OrderBook

	// created holds the positions this run created, so that the cleanup knows
	// what to look for.
	created []string
	// armed holds the deals this run armed, so that the cleanup cancels any
	// that still waits.
	armed []string
	// ruleOrders are the work orders the run armed or gave a position, so that
	// the cleanup can cancel what still waits.
	ruleOrders []string
	// maxLeg is the leg cap the stack enforces.
	maxLeg decimal.Decimal
	// settle holds the positions whose P&L and ledger verdict are checked at the
	// end of the run.
	settle []settleItem
	// halted is that a step turned the kill switch on and has not seen it off.
	halted bool
	// mayHold is that an order may have been sent, so that the cleanup closes
	// what the accounts hold. Before it, whatever an account holds is not this
	// run's to close.
	mayHold bool
	pmMode  orderguard.Mode
}

// Run carries out a spec against an environment and returns what it found. It
// does not return an error: a run that could not be carried out is a report that
// says it was aborted and why.
//
// Whatever happens, an account that this run may have traded on is flattened
// at the end, with a cleanup that has its own time and needs neither gembo, the
// API nor the database. Nothing is closed that was already open when the run
// started, unless the spec says so.
func Run(ctx context.Context, env Env, spec Spec) (report Report) {
	r := &runner{
		env: env, spec: spec, t: spec.Timing.withDefaults(), clk: env.Clock, out: env.Out,
		chosen: map[Pair]Candidate{}, books: map[string]*base.OrderBook{}, pmMode: orderguard.ModeLive,
	}
	if r.clk == nil {
		r.clk = realClock{}
	}
	if r.out == nil {
		r.out = io.Discard
	}
	r.rep = Report{Commit: env.Commit, Started: r.clk.Now(), Suites: spec.Suites, Selected: map[string]string{}}
	if err := spec.Validate(); err != nil {
		r.rep.Aborted = err.Error()
		return r.rep
	}

	runCtx, cancel := context.WithTimeout(ctx, spec.EffectiveDeadline())
	defer cancel()
	defer func() {
		r.cleanup()
		r.rep.Elapsed = r.clk.Now().Sub(r.rep.Started)
		if !r.rep.Passed() && env.LogTail != nil {
			r.rep.LogTail = env.LogTail()
		}
		// The result is set here, after the cleanup: a return statement would have
		// copied the report before it ran.
		report = r.rep
	}()

	r.run(runCtx)
	if err := runCtx.Err(); err != nil && r.rep.Aborted == "" {
		r.rep.Aborted = "the run's deadline or an interrupt came before the steps were done: " + err.Error()
	}
	return r.rep
}

func (r *runner) run(ctx context.Context) {
	if !r.startChecks(ctx) {
		return
	}
	// Orders may be sent from here on.
	r.mayHold = true
	if !r.waitReady(ctx) || !r.selectMarkets(ctx) {
		return
	}
	for _, suite := range r.spec.Suites {
		if ctx.Err() != nil {
			return
		}
		switch suite {
		case SuiteOpenClose:
			r.suiteOpenClose(ctx)
		case SuiteArmed:
			r.suiteArmed(ctx)
		case SuiteRules:
			r.suiteRules(ctx)
		case SuiteAutoPaths:
			r.suiteAutoPaths(ctx)
		case SuiteTopUp:
			r.suiteTopUp(ctx)
		case SuiteMarginClose:
			r.suiteMarginClose(ctx)
		case SuiteNegative:
			r.suiteNegative(ctx)
		case SuiteFunding:
			r.suiteFunding(ctx)
		}
	}
	r.stepEquity(ctx)
}

// ---- steps -----------------------------------------------------------------

func (r *runner) progress(format string, args ...any) {
	_, _ = fmt.Fprintf(r.out, format+"\n", args...)
}

// step runs fn and records how it ended. It reports whether it passed.
func (r *runner) step(suite, pair, name string, fn func() (string, error)) bool {
	start := r.clk.Now()
	detail, err := fn()
	s := Step{Suite: suite, Pair: pair, Name: name, Status: StatusPass, Detail: detail, Took: r.clk.Now().Sub(start)}
	if err != nil {
		s.Status, s.Detail = StatusFail, err.Error()
	}
	r.record(s)
	return err == nil
}

// skip records a step that was not run. A suite named by flag cannot be skipped:
// the step fails.
func (r *runner) skip(suite, pair, name, why string) {
	s := Step{Suite: suite, Pair: pair, Name: name, Status: StatusSkip, Detail: why}
	if r.spec.SuitesNamed {
		s.Status, s.Detail = StatusFail, "not run, and the suite was named: "+why
	}
	r.record(s)
}

func (r *runner) record(s Step) {
	r.rep.Steps = append(r.rep.Steps, s)
	line := fmt.Sprintf("%s %s", s.Status, label(s))
	if s.Detail != "" {
		line += ": " + s.Detail
	}
	r.progress("%s", line)
}

// until polls fn every poll until it says it is done, it fails, or timeout has
// passed. The error is errTimeout then, so that a caller can say what it was
// waiting for.
func (r *runner) until(ctx context.Context, timeout, poll time.Duration, fn func() (bool, error)) error {
	deadline := r.clk.Now().Add(timeout)
	for {
		done, err := fn()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if !r.clk.Now().Before(deadline) {
			return errTimeout
		}
		if err := r.clk.Sleep(ctx, poll); err != nil {
			return err
		}
	}
}

// ---- start checks ------------------------------------------------------------

// startChecks makes sure each account can be traded on and is flat. A venue's
// free balance is a minimum only and is never printed. A leftover position fails
// the run and nothing is closed, unless the spec says to close it.
func (r *runner) startChecks(ctx context.Context) bool {
	ok := true
	for _, venue := range r.spec.Venues {
		ok = r.step("start", venue, "free balance", func() (string, error) {
			free, err := r.env.Venues.FreeUSD(ctx, venue)
			if err != nil {
				return "", fmt.Errorf("could not read the balance: %w", err)
			}
			if free.LessThan(decimal.NewFromInt(int64(r.spec.MinFreeUSD))) {
				return "", fmt.Errorf("less than %d %s free in the derivatives wallet", r.spec.MinFreeUSD, SettleCoin(venue))
			}
			return "", nil
		}) && ok
	}
	for _, venue := range r.spec.Venues {
		ok = r.leftovers(ctx, venue) && ok
	}
	if !ok {
		r.rep.Aborted = "the start checks failed: nothing was sent"
		// An account that was not flat is shown as it is.
		r.rep.CleanupRan = true
		return false
	}
	return true
}

func (r *runner) leftovers(ctx context.Context, venue string) bool {
	return r.step("start", venue, "no open position", func() (string, error) {
		held, err := r.env.Venues.Open(ctx, venue)
		if err != nil {
			return "", fmt.Errorf("could not list the positions: %w", err)
		}
		if len(held) == 0 {
			return "", nil
		}
		if !r.spec.CloseLeftovers {
			r.rep.Cleanup = append(r.rep.Cleanup, Leftover{Venue: venue, Found: len(held), Flat: false})
			return "", fmt.Errorf("%d position(s) are open; nothing was closed (-close-leftovers closes them)", len(held))
		}
		res := r.env.Venues.Flatten(ctx, venue)
		if !res.Flat() {
			r.rep.Cleanup = append(r.rep.Cleanup, Leftover{Venue: venue, Found: res.Found, Flat: false})
			return "", fmt.Errorf("%d position(s) were open and could not all be closed", res.Found)
		}
		return fmt.Sprintf("closed %d leftover position(s)", res.Found), nil
	})
}

// ---- readiness and selection -------------------------------------------------

// waitReady waits for position-manager to take requests with the settings the
// run needs, and for the collectors to have filled the store.
func (r *runner) waitReady(ctx context.Context) bool {
	ready := r.step("stack", "", "order guard live with the ci caps", func() (string, error) {
		last, err := r.waitListening(ctx, orderguard.ModeLive)
		if err != nil {
			return "", err
		}
		var off []string
		for name, on := range map[string]bool{
			"auto_close": last.AutoClose, "rebalance": last.Rebalance,
			"spread_monitor": last.SpreadMonitor, "reconcile": last.Reconcile,
			"armed_entry":  last.ArmedEntry || !r.spec.has(SuiteArmed) && !r.spec.has(SuiteRules),
			"exit_order":   last.ExitOrder || !r.spec.has(SuiteRules),
			"margin_topup": last.MarginTopUp || !r.spec.has(SuiteTopUp),
			"margin_close": last.MarginClose || !r.spec.has(SuiteMarginClose),
		} {
			if !on {
				off = append(off, name)
			}
		}
		if len(off) > 0 {
			sort.Strings(off)
			return "", fmt.Errorf("automatic paths are off: %s (owner decision 8 has them on for the test accounts)", strings.Join(off, ", "))
		}
		// The selection sizes orders to the cap; a stack with a smaller one would
		// refuse them, and a larger one is not what the owner confirmed.
		if !last.MaxOrderNotional.Equal(r.spec.Rules.MaxOrderUSD) {
			return "", fmt.Errorf("the order cap is %s, the run sizes orders to %s", last.MaxOrderNotional, r.spec.Rules.MaxOrderUSD)
		}
		r.maxLeg, r.topUpCaps = last.MaxLegNotional, last.TopUpCaps
		if last.Halted {
			return "", errors.New("the kill switch is on")
		}
		return "", nil
	})
	if !ready {
		r.rep.Aborted = "the stack is not ready: nothing was sent"
		return false
	}

	filled := r.step("stack", "", "market data", func() (string, error) {
		err := r.until(ctx, marketDataWait, 5*time.Second, func() (bool, error) {
			snap, err := r.env.Market.Snapshot(ctx, r.spec.Venues)
			if err != nil {
				return false, err
			}
			for _, v := range r.spec.Venues {
				usable := 0
				for _, view := range snap.Venues[v] {
					if view.Ticker.Usable {
						usable++
					}
				}
				if usable < minTickersPerVenue {
					return false, nil
				}
			}
			r.snap = snap
			return true, nil
		})
		if errors.Is(err, errTimeout) {
			return "", errors.New("the stores did not fill with usable tickers for every venue")
		}
		return "", err
	})
	if !filled {
		r.rep.Aborted = "no market data: nothing was sent"
	}
	return filled
}

// selectMarkets picks the cheapest market that passes the rules for each pair,
// and decides which pairs the run covers. Nothing is sent when nothing passes.
func (r *runner) selectMarkets(ctx context.Context) bool {
	if !slices.ContainsFunc(r.spec.Suites, func(s string) bool { return s != SuiteFunding }) {
		return true // the funding suite selects its own
	}
	found := map[Pair]Candidate{}
	costs := map[Pair]decimal.Decimal{}
	for _, pair := range r.spec.AllPairs() {
		c, why, ok := r.cheapest(ctx, pair, r.snap, QuietWindow())
		if ok {
			found[pair] = c
			costs[pair] = c.EstCost
			continue
		}
		if r.spec.Pairs == PairsAll {
			r.step("select", pair.String(), "market", func() (string, error) {
				return "", fmt.Errorf("no market passes the rules (%s)", why)
			})
		}
	}
	pairs, ok := r.spec.ChoosePairs(costs)
	if !ok {
		r.step("select", "", fmt.Sprintf("pairs (%s)", r.spec.Pairs), func() (string, error) {
			return "", errors.New("no market passes the rules for the pairs this mode needs, so nothing is sent")
		})
		r.rep.Aborted = "no market passes the rules: nothing was sent"
		return false
	}
	r.pairs = pairs
	for _, pair := range pairs {
		r.chosen[pair] = found[pair]
		r.rep.Selected[pair.String()] = found[pair].Symbol
	}
	return true
}

// cheapest returns the cheapest candidate of a pair that passes every rule, or
// why none does.
func (r *runner) cheapest(ctx context.Context, pair Pair, snap Snapshot, want Window) (Candidate, string, bool) {
	sel := Select(r.spec.Rules, snap, pair[0], pair[1], want, r.spec.Symbol)
	why := sel.Why
	cands := sel.Candidates
	if len(cands) > depthCandidates {
		cands = cands[:depthCandidates]
	}
	kept, depthWhy := ApplyDepth(r.spec.Rules, cands, func(venue, symbol string) (base.OrderBook, bool) {
		return r.book(ctx, venue, symbol)
	})
	for k, n := range depthWhy {
		why[k] += n
	}
	if len(kept) == 0 {
		return Candidate{}, summarize(why), false
	}
	return kept[0], "", true
}

// book reads an order book once.
func (r *runner) book(ctx context.Context, venue, symbol string) (base.OrderBook, bool) {
	key := venue + "|" + symbol
	if b, ok := r.books[key]; ok {
		if b == nil {
			return base.OrderBook{}, false
		}
		return *b, true
	}
	b, err := r.env.Market.Book(ctx, venue, symbol)
	if err != nil {
		r.books[key] = nil
		return base.OrderBook{}, false
	}
	r.books[key] = &b
	return b, true
}

// summarize says how many markets each rule left out, most first.
func summarize(why map[string]int) string {
	type kv struct {
		k string
		n int
	}
	var all []kv
	for k, n := range why {
		all = append(all, kv{k, n})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].n != all[j].n {
			return all[i].n > all[j].n
		}
		return all[i].k < all[j].k
	})
	parts := make([]string, 0, len(all))
	for _, e := range all {
		parts = append(parts, fmt.Sprintf("%d: %s", e.n, e.k))
	}
	if len(parts) == 0 {
		return "no market was listed on both venues"
	}
	return strings.Join(parts, "; ")
}

// ---- opening, and waits ------------------------------------------------------

// create asks gembo to open a position and notes it for the cleanup.
func (r *runner) create(ctx context.Context, req OpenRequest) (domain.Position, error) {
	return r.noteCreated(ctx, r.env.Gembo.Open, req)
}

// createPastGembo asks the API for the open itself, for the one open that gembo
// will not ask for.
func (r *runner) createPastGembo(ctx context.Context, req OpenRequest) (domain.Position, error) {
	return r.noteCreated(ctx, r.env.API.Create, req)
}

func (r *runner) noteCreated(ctx context.Context, open func(context.Context, OpenRequest) (domain.Position, error), req OpenRequest) (domain.Position, error) {
	// An order may be sent from the moment the API answers; the cleanup has to
	// know, also when the answer is an error that says it may have arrived.
	r.mayHold = true
	p, err := open(ctx, req)
	if p.ID != "" {
		r.created = append(r.created, p.ID)
	}
	return p, err
}

// waitStatus waits, with `gembo positions wait`, for a position to be open,
// closed or failed. gembo gives up at once on a position that will not get there:
// one that failed instead, or that a close left held.
func (r *runner) waitStatus(ctx context.Context, id string, want domain.PositionStatus, timeout time.Duration) (domain.Position, error) {
	return r.env.Gembo.Wait(ctx, id, want, timeout)
}

// waitListening waits for position-manager to take requests with the order guard
// in a mode, as `gembo guard` reports it. A gembo command that fails is not tried
// again.
func (r *runner) waitListening(ctx context.Context, mode orderguard.Mode) (GuardView, error) {
	var last GuardView
	err := r.until(ctx, r.t.Listening, r.t.Poll, func() (bool, error) {
		g, err := r.env.Gembo.Guard(ctx)
		if err != nil {
			return false, err
		}
		last = g
		return g.Listening && g.Published && g.Mode == mode, nil
	})
	if errors.Is(err, errTimeout) {
		return last, fmt.Errorf("position-manager is not listening in %s mode (listening=%v, published=%v, mode=%q)",
			mode, last.Listening, last.Published, last.Mode)
	}
	return last, err
}

// clip keeps a message short enough for a line.
func clip(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// ---- cleanup -----------------------------------------------------------------

// cleanup closes whatever the run may have left open and confirms that every
// account is flat. It runs with a context of its own, after the deadline. It does
// not use gembo, which may be what is broken, and needs neither the API nor the
// database for the part that matters: what the venues hold.
func (r *runner) cleanup() {
	defer func() { r.rep.CleanupRan = true }()
	if !r.mayHold {
		// Nothing was sent. What the start checks found is already in the report.
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupBudget)
	defer cancel()

	// A close needs the mode to be live. Put it back if a step left it in dry_run.
	if r.pmMode != orderguard.ModeLive {
		if err := r.env.Stack.RestartPositionManager(ctx, orderguard.ModeLive); err == nil {
			r.pmMode = orderguard.ModeLive
		}
	}
	// The kill switch goes on first, so that no automatic path can open exposure
	// while the accounts are being flattened. Nothing it holds back matters to a
	// close. If the API cannot be reached the flatten below does not need it.
	if err := r.env.API.Halt(ctx, "e2e-private cleanup"); err != nil {
		r.progress("cleanup: the kill switch could not be set: %v", err)
	} else {
		r.rep.Halted = true
	}
	// A deal that still waits is cancelled, so that it enters nothing later. One
	// that entered or ended refuses the cancel, which is as good: its position
	// is closed below.
	for _, id := range r.armed {
		var refused *APIError
		if err := r.env.API.CancelDeal(ctx, id); err != nil && !errors.As(err, &refused) {
			r.progress("cleanup: an armed deal could not be cancelled: %v", err)
		}
	}
	// Work orders that still wait are cancelled the same way.
	for _, id := range r.ruleOrders {
		var refused *APIError
		if err := r.env.API.CancelRules(ctx, id); err != nil && !errors.As(err, &refused) {
			r.progress("cleanup: a work order could not be cancelled: %v", err)
		}
	}
	// Through Gembo first, so that its records say closed.
	r.closeActive(ctx)
	// Then what the venues say, which is what counts.
	r.rep.Cleanup = nil
	for _, venue := range r.spec.Venues {
		r.rep.Cleanup = append(r.rep.Cleanup, r.flatten(ctx, venue))
	}
}

// closeActive asks for the close of each position of this run that is still
// open, and waits for them for as long as the cleanup allows.
func (r *runner) closeActive(ctx context.Context) {
	r.noteActive(ctx)
	for _, id := range r.created {
		p, err := r.env.API.Position(ctx, id)
		if err != nil {
			continue
		}
		switch p.Status {
		case domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen:
			if err := r.env.API.Close(ctx, id); err != nil {
				r.progress("cleanup: close of a position was not taken: %v", err)
			}
		}
	}
	for _, id := range r.created {
		// A position still opening or closing is given the time to finish.
		_ = r.until(ctx, r.t.Close, r.t.Poll, func() (bool, error) {
			p, err := r.env.API.Position(ctx, id)
			if err != nil {
				return true, nil
			}
			switch p.Status {
			case domain.PositionStatusClosed, domain.PositionStatusFailed:
				return true, nil
			case domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen:
				// Not asked yet, or the ask was lost: ask again once it settles.
				_ = r.env.API.Close(ctx, id)
			}
			return false, nil
		})
	}
}

// noteActive adds every position that is neither closed nor failed to the run's:
// an open that stored one and was then reported as failed left no ID behind. The
// run's user and database are its own, so every position in it is this run's.
func (r *runner) noteActive(ctx context.Context) {
	active, err := r.env.API.Active(ctx)
	if err != nil {
		r.progress("cleanup: the open positions could not be listed: %v", err)
		return
	}
	for _, p := range active {
		if !slices.Contains(r.created, p.ID) {
			r.created = append(r.created, p.ID)
		}
	}
}

// flatten reads an account and, if it holds anything, closes it and reads it
// again. What the venue says is what counts, not what Gembo's records say.
func (r *runner) flatten(ctx context.Context, venue string) Leftover {
	held, err := r.env.Venues.Open(ctx, venue)
	if err == nil && len(held) == 0 {
		return Leftover{Venue: venue, Flat: true}
	}
	// A read that failed says nothing, so the account is flattened as if it held
	// something: a reduce-only close of nothing is refused, and the read after
	// it says what is left.
	res := r.env.Venues.Flatten(ctx, venue)
	return Leftover{Venue: venue, Found: max(len(held), res.Found), Flat: res.Flat()}
}
