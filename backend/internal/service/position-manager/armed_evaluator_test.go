package positionmanager

// The armed evaluator on the offers of its deals' pairs (issue #252): what it
// subscribes to, when an offer is evaluated, and what the tick still does. What a
// deal is held to, and what holds it, are armed_test.go's, and the order path
// table (order_guard_test.go) runs the path under every mode, the kill switch and
// a stale feed.

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// checkArmed is a check of every armed deal as the evaluator's tick makes it.
func (t *Trader) checkArmed(ctx context.Context) []domain.Deal {
	return newArmedEvaluator(t).tick(ctx)
}

// runArmedOnOffer is the evaluator hearing of the offer of each armed deal's
// pair, with no tick to evaluate it, and the executor entering what it hands over.
func runArmedOnOffer(_ *testing.T, tr *Trader, _ *domain.Position) {
	ctx := context.Background()
	e := newArmedEvaluator(tr)
	deals, _ := tr.listArmed(ctx)
	e.sync(deals)
	e.reconcile(ctx)
	for i := range deals {
		channel, _ := armedChannel(&deals[i])
		e.offer(channel)
	}
	e.evaluateOffered(ctx)
	for {
		select {
		case d := <-tr.armed.ready:
			tr.enterArmed(ctx, d)
		default:
			return
		}
	}
}

// countingOffers counts how often an offer is read: an evaluation of a deal that
// is not on backoff reads one.
type countingOffers struct {
	*mockMarketStore
	reads atomic.Int64
}

func (c *countingOffers) GetArbitrage(ctx context.Context, kind domain.ArbitrageType, symbol, a, b string) (*domain.Arbitrage, error) {
	c.reads.Add(1)
	return c.mockMarketStore.GetArbitrage(ctx, kind, symbol, a, b)
}

// btcFunding is the channel of the offers of the armed deal's pair.
var btcFunding = rediskey.ArbitragePairPubSub("funding", limitsSymbol, "bybit", "okx")

// offeredFixture is an armed trader whose evaluator holds a fake subscription and
// reads a clock the test moves. The offer starts below the deal's bounds. The
// evaluator is not running: the test calls what the loop calls.
type offeredFixture struct {
	a      *armedTrader
	eval   *armedEvaluator
	feed   *fakeQuotes
	clock  *stepClock
	reads  *countingOffers
	starts time.Time
}

func newOfferedFixture(edit ...func(*domain.DealRequest, *domain.DealBounds)) *offeredFixture {
	a := newArmedTrader(edit...)
	reads := &countingOffers{mockMarketStore: a.tr.marketStore.(*mockMarketStore)}
	a.tr.marketStore = reads
	f := &offeredFixture{a: a, feed: newFakeQuotes(), reads: reads, starts: time.Now()}
	f.clock = &stepClock{t: f.starts}
	a.tr.armed.now = f.clock.now
	f.eval = newArmedEvaluator(a.tr)
	f.eval.sub = f.feed
	f.setOffer("5") // the deal waits for 10 %
	return f
}

// setOffer is what the worker has written for the pair.
func (f *offeredFixture) setOffer(netAPR string) {
	_ = f.a.tr.marketStore.SetArbitrage(context.Background(), fundingOffer(netAPR))
}

// removeOffer is the worker removing the pair's opportunity.
func (f *offeredFixture) removeOffer() {
	f.reads.mu.Lock()
	defer f.reads.mu.Unlock()
	delete(f.reads.offers, offerKey(domain.ArbitrageTypeFunding, limitsSymbol, "bybit", "okx"))
}

// watch is what a tick does to what is watched, without evaluating anything.
func (f *offeredFixture) watch() {
	ctx := context.Background()
	deals, _ := f.a.tr.listArmed(ctx)
	f.eval.sync(deals)
	f.eval.reconcile(ctx)
}

// written is a message on the pair's channel, as the subscription delivers it.
func (f *offeredFixture) written() { f.eval.offer(btcFunding) }

func (f *offeredFixture) evaluate() time.Time { return f.eval.evaluateOffered(context.Background()) }

// handed is the deals the executor has been given and has not taken yet.
func (f *offeredFixture) handed() []domain.Deal {
	var out []domain.Deal
	for {
		select {
		case d := <-f.a.tr.armed.ready:
			out = append(out, d)
		default:
			return out
		}
	}
}

// evaluations is how many times an offer has been read.
func (f *offeredFixture) evaluations() int { return int(f.reads.reads.Load()) }

// An offer that meets the bounds is all it takes: no tick comes after the first,
// and the deal is handed to the executor because the message arrived.
func TestAnOfferThatMeetsTheBoundsHandsTheDealOverWithoutTheTick(t *testing.T) {
	a := newArmedTrader()
	_ = a.tr.marketStore.SetArbitrage(context.Background(), fundingOffer("5")) // below the 10 % the deal waits for
	feed := newFakeQuotes()
	ticks := make(chan time.Time)
	e := newArmedEvaluator(a.tr)
	e.open = func(context.Context) channelSubscription { return feed }
	e.ticks = ticks

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.run(ctx) }()

	// The first tick lists the deal, watches its pair, and finds the offer too low.
	ticks <- time.Now()
	waitFor(t, "the pair's channel is subscribed", func() bool { return slices.Equal(feed.channels(), []string{btcFunding}) })
	time.Sleep(20 * time.Millisecond)
	select {
	case d := <-a.tr.armed.ready:
		t.Fatalf("deal %s handed over before an offer met its bounds", d.ID)
	default:
	}

	// The worker writes an offer that meets them, and publishes it.
	_ = a.tr.marketStore.SetArbitrage(context.Background(), fundingOffer("20"))
	published := time.Now()
	feed.send(btcFunding)

	select {
	case d := <-a.tr.armed.ready:
		t.Logf("the deal was handed over %v after the offer was published", time.Since(published))
		if d.ID != a.deal.ID {
			t.Errorf("handed over %s, want %s", d.ID, a.deal.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the offer was never acted on")
	}
	// It is with the executor now: its channel is left.
	waitFor(t, "the handed deal's channel is dropped", func() bool { return len(feed.channels()) == 0 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}

// A removal is a message too, and reading it finds no offer. The deal waits for
// another and nothing ends it: only its expiry and an operator do.
func TestARemovalIsEvaluatedAndHoldsTheDealWithoutEndingIt(t *testing.T) {
	f := newOfferedFixture()
	f.watch()

	f.removeOffer()
	f.written()
	f.evaluate()

	if got := f.evaluations(); got != 1 {
		t.Errorf("%d reads of the offer, want the removal evaluated once", got)
	}
	if got := f.handed(); len(got) != 0 {
		t.Errorf("handed over %d deals with no offer listed", len(got))
	}
	f.a.waiting(t)
	if got := f.a.kinds(); len(got) != 0 {
		t.Errorf("events %v, want none: a removal writes nothing", got)
	}
	if got := f.feed.channels(); !slices.Equal(got, []string{btcFunding}) {
		t.Errorf("subscribed to %v: the deal is still watched", got)
	}

	// The pair qualifies again, with an offer that meets the bounds.
	f.clock.advance(f.eval.minEval)
	f.setOffer("20")
	f.written()
	f.evaluate()
	if got := f.handed(); len(got) != 1 {
		t.Errorf("handed over %d deals once an offer met the bounds, want 1", len(got))
	}
}

// What the evaluation of a message calls, the evaluation of the tick calls: a
// deal that something holds is left for its backoff, and asked again by the tick
// when it is over, not by every offer.
func TestADealOnBackoffIsNotEvaluatedByOffers(t *testing.T) {
	f := newOfferedFixture()
	f.a.tr.armed.backoff = 3 * time.Second
	f.setOffer("20") // meets the bounds
	current := f.a.tr.feeds
	f.a.tr.feeds = staleFeeds(f.a.tr.logger) // and the feed of a leg is not current
	f.watch()

	f.written()
	f.evaluate()
	if got := f.evaluations(); got != 1 {
		t.Fatalf("%d reads of the offer, want 1", got)
	}
	held := len(f.a.kinds())
	if held == 0 {
		t.Fatal("the hold was not said on the deal's timeline")
	}

	// Offers inside the backoff are not evaluated, and are not held for later.
	for range 10 {
		f.clock.advance(200 * time.Millisecond)
		f.written()
		f.evaluate()
	}
	if got := f.evaluations(); got != 1 {
		t.Errorf("%d reads of the offer within the backoff, want the first only", got)
	}
	if got := f.handed(); len(got) != 0 {
		t.Errorf("handed over %d deals that something holds", len(got))
	}
	if got := len(f.a.kinds()); got != held {
		t.Errorf("%d events within the backoff, want the %d of the hold", got, held)
	}

	// The backoff is over and what held the deal is gone: the next offer enters it.
	f.a.tr.feeds = current
	f.clock.advance(time.Second)
	f.written()
	f.evaluate()
	if got := f.handed(); len(got) != 1 {
		t.Errorf("handed over %d deals after the backoff, want 1", len(got))
	}
}

// Once the executor has the deal no offer hands it over again, and once it has
// claimed it nothing does: the tick does not list it, and an offer cannot find it.
func TestAClaimedDealIsNeverHandedAgain(t *testing.T) {
	f := newOfferedFixture()
	ctx := context.Background()
	f.setOffer("20")
	f.watch()

	f.written()
	f.evaluate()
	ready := f.handed()
	if len(ready) != 1 {
		t.Fatalf("handed over %d deals, want 1", len(ready))
	}
	// The executor has not taken it yet, and offers keep coming.
	for range 3 {
		f.clock.advance(f.eval.minEval)
		f.written()
		f.evaluate()
	}
	if got := f.handed(); len(got) != 0 {
		t.Errorf("handed over %d deals that the executor has", len(got))
	}

	// The executor claims it.
	f.a.tr.enterArmed(ctx, ready[0])
	if f.a.deal.State != domain.DealStateEntering || len(f.a.v.received()) == 0 {
		t.Fatalf("deal %s, venues received %v: it was not entered", f.a.deal.State, f.a.v.received())
	}
	for range 3 {
		f.clock.advance(f.eval.minEval)
		f.written()
		f.evaluate()
	}
	f.a.tr.checkArmed(ctx)
	if got := f.handed(); len(got) != 0 {
		t.Errorf("handed over %d deals that were claimed", len(got))
	}
	if got := f.feed.channels(); len(got) != 0 {
		t.Errorf("subscribed to %v with no armed deal", got)
	}
	triggered := 0
	for _, kind := range f.a.kinds() {
		if kind == domain.EventTriggered {
			triggered++
		}
	}
	if triggered != 1 {
		t.Errorf("%d triggered events, want 1", triggered)
	}
}

// What is evaluated is a copy of the deal as the tick listed it, and entering is
// the executor's claim, which only a deal that is armed now passes. A deal that
// was cancelled since the tick is handed over and enters nothing.
func TestADealCancelledSinceTheTickIsHandedOverAndEntersNothing(t *testing.T) {
	f := newOfferedFixture()
	f.watch()
	f.a.deal.State = domain.DealStateCancelled // an operator cancels it between two ticks

	f.setOffer("20")
	f.written()
	f.evaluate()
	ready := f.handed()
	if len(ready) != 1 {
		t.Fatalf("handed over %d deals, want the copy that was listed", len(ready))
	}
	f.a.tr.enterArmed(context.Background(), ready[0])

	if got := f.a.v.received(); len(got) != 0 {
		t.Errorf("the venues received %v", got)
	}
	if len(f.a.ps.positions) != 0 || f.a.deal.State != domain.DealStateCancelled {
		t.Errorf("deal %s, %d positions: a cancelled deal entered", f.a.deal.State, len(f.a.ps.positions))
	}
}

// A deal that does not fit in the executor's queue is evaluated again, as at the
// tick, and is still watched.
func TestADealThatDoesNotFitInTheQueueIsStillWatched(t *testing.T) {
	f := newOfferedFixture()
	f.setOffer("20")
	f.watch()
	for range cap(f.a.tr.armed.ready) {
		f.a.tr.armed.ready <- domain.Deal{ID: "waiting"}
	}

	f.written()
	f.evaluate()

	if f.a.tr.armed.queued[f.a.deal.ID] {
		t.Error("the deal is marked as queued, and would never be evaluated again")
	}
	if got := f.feed.channels(); !slices.Equal(got, []string{btcFunding}) {
		t.Errorf("subscribed to %v: the deal is still watched", got)
	}

	// There is room again.
	for range cap(f.a.tr.armed.ready) {
		<-f.a.tr.armed.ready
	}
	f.clock.advance(f.eval.minEval)
	f.written()
	f.evaluate()
	if got := f.handed(); len(got) != 1 {
		t.Errorf("handed over %d deals, want 1", len(got))
	}
}

// Two offers of a pair inside the interval are one evaluation of the deal, and
// the newest of them is read when the interval is over, so that the offer that
// meets the bounds is never left to the tick.
func TestOffersInsideTheIntervalAreOneEvaluationAndTheNewestIsNotLost(t *testing.T) {
	f := newOfferedFixture()
	f.watch()
	interval := f.eval.minEval

	f.written()
	f.evaluate()
	if got := f.evaluations(); got != 1 {
		t.Fatalf("%d evaluations, want 1", got)
	}

	f.clock.advance(10 * time.Millisecond)
	f.written()
	f.written()
	f.setOffer("20") // what the offers carry
	next := f.evaluate()
	if got := f.evaluations(); got != 1 {
		t.Errorf("%d evaluations inside the interval, want 1", got)
	}
	if want := f.starts.Add(interval); !next.Equal(want) {
		t.Errorf("next due at +%v, want +%v", next.Sub(f.starts), interval)
	}
	if got := f.handed(); len(got) != 0 {
		t.Fatalf("handed over %d deals inside the interval", len(got))
	}

	f.clock.advance(interval)
	if next := f.evaluate(); !next.IsZero() {
		t.Errorf("something is still waiting, due +%v", next.Sub(f.starts))
	}
	if got := f.evaluations(); got != 2 {
		t.Errorf("%d evaluations once the interval is over, want 2", got)
	}
	if got := f.handed(); len(got) != 1 {
		t.Errorf("handed over %d deals, want 1", len(got))
	}

	// Nothing is waiting any more: no offer, no evaluation.
	f.clock.advance(time.Second)
	f.evaluate()
	if got := f.evaluations(); got != 2 {
		t.Errorf("%d evaluations with no offer, want 2", got)
	}
}

// An offer of another pair, or of the same pair of another strategy, evaluates
// nothing.
func TestAnOfferOfAnotherPairEvaluatesNothing(t *testing.T) {
	f := newOfferedFixture()
	f.setOffer("20")
	f.watch()

	f.eval.offer(rediskey.ArbitragePairPubSub("funding", "ETH/USDT:USDT", "bybit", "okx"))
	f.eval.offer(rediskey.ArbitragePairPubSub("funding", limitsSymbol, "bybit", "gate"))
	f.eval.offer(rediskey.ArbitragePairPubSub("spread", limitsSymbol, "bybit", "okx"))
	f.evaluate()

	if got := f.evaluations(); got != 0 {
		t.Errorf("%d evaluations, want none", got)
	}
	if got := f.handed(); len(got) != 0 {
		t.Errorf("handed over %d deals", len(got))
	}
}

// A deal whose time has run out is ended by the message that finds it, as it
// would be by the tick, and is not watched any more.
func TestADealThatExpiredIsEndedByAnOffer(t *testing.T) {
	f := newOfferedFixture()
	f.setOffer("20")
	f.watch()

	f.clock.advance(2 * time.Hour)
	f.written()
	f.evaluate()

	if f.a.deal.State != domain.DealStateExpired {
		t.Errorf("deal %s, want expired", f.a.deal.State)
	}
	if got := f.handed(); len(got) != 0 {
		t.Errorf("handed over %d expired deals", len(got))
	}
	if got := f.feed.channels(); len(got) != 0 {
		t.Errorf("subscribed to %v for a deal that ended", got)
	}
}

// The channels are the pairs of the armed deals, however a deal names its legs,
// and a channel stays while a deal still needs it.
func TestTheSubscriptionFollowsTheArmedDeals(t *testing.T) {
	f := newOfferedFixture()
	reversed := pendingPosition("reversed", domain.SizeTypeQuantity, "0.01", "", 0)
	reversed.LongExchangeID, reversed.ShortExchangeID = "okx", "bybit"
	eth := pendingPosition("eth", domain.SizeTypeQuantity, "0.01", "", 0)
	eth.Symbol = "ETH/USDT:USDT"
	spread := pendingPosition("spread", domain.SizeTypeQuantity, "0.01", "", 0)
	spread.ArbitrageType = domain.ArbitrageTypeSpread
	sameBTC, ethDeal, spreadDeal := armedDeal(reversed), armedDeal(eth), armedDeal(spread)
	f.a.ps.deals = append(f.a.ps.deals, sameBTC, ethDeal, spreadDeal)

	f.watch()
	want := []string{
		btcFunding,
		rediskey.ArbitragePairPubSub("funding", "ETH/USDT:USDT", "bybit", "okx"),
		rediskey.ArbitragePairPubSub("spread", limitsSymbol, "bybit", "okx"),
	}
	slices.Sort(want)
	if got := f.feed.channels(); !slices.Equal(got, want) {
		t.Fatalf("subscribed to %v, want %v", got, want)
	}

	// The ETH deal ends: its channel goes.
	ethDeal.State = domain.DealStateCancelled
	f.watch()
	if got := f.feed.channels(); slices.Contains(got, rediskey.ArbitragePairPubSub("funding", "ETH/USDT:USDT", "bybit", "okx")) || len(got) != 2 {
		t.Errorf("subscribed to %v after the deal on ETH ended", got)
	}

	// Two deals share the BTC channel: one that ends leaves it held.
	f.a.deal.State = domain.DealStateCancelled
	f.watch()
	if got := f.feed.channels(); !slices.Contains(got, btcFunding) {
		t.Errorf("subscribed to %v, want the pair of the other deal left held", got)
	}
	sameBTC.State = domain.DealStateCancelled
	f.watch()
	if got := f.feed.channels(); slices.Contains(got, btcFunding) {
		t.Errorf("subscribed to %v with no deal on the pair", got)
	}

	// A deal armed later watches its pair again.
	again := armedDeal(pendingPosition("again", domain.SizeTypeQuantity, "0.01", "", 0))
	f.a.ps.deals = append(f.a.ps.deals, again)
	f.watch()
	if got := f.feed.channels(); !slices.Contains(got, btcFunding) {
		t.Errorf("subscribed to %v, want the pair of the new deal", got)
	}
}

// A subscription that fails is made again by the next tick, and the deal is
// evaluated by that tick meanwhile.
func TestASubscriptionThatFailedIsMadeAgainByTheTick(t *testing.T) {
	f := newOfferedFixture()
	f.setOffer("20")
	f.feed.failed = 1

	if ready := f.eval.tick(context.Background()); len(ready) != 1 {
		t.Errorf("the tick found %d deals ready, want 1: it does not depend on the subscription", len(ready))
	}
	if got := f.feed.channels(); len(got) != 0 {
		t.Fatalf("subscribed to %v, the first call failed", got)
	}

	f.eval.tick(context.Background())
	if got := f.feed.channels(); !slices.Equal(got, []string{btcFunding}) {
		t.Errorf("subscribed to %v after the next tick", got)
	}
}

// A message that was missed is made up for by the tick, and so is a deal that
// was armed after the last one: neither needs a message.
func TestTheTickEvaluatesWhatNoMessageSaid(t *testing.T) {
	f := newOfferedFixture()
	f.setOffer("20")
	f.watch() // watched, and the offer meets the bounds, but nothing was published

	ready := f.eval.tick(context.Background())

	if len(ready) != 1 || ready[0].ID != f.a.deal.ID {
		t.Fatalf("the tick found %v ready, want the deal", ready)
	}

	// A deal armed since: no message names it either.
	later := armedDeal(pendingPosition("later", domain.SizeTypeQuantity, "0.01", "", 0))
	f.a.ps.deals = append(f.a.ps.deals, later)
	f.a.tr.armed.hand(ready[0]) // the executor has the first
	ready = f.eval.tick(context.Background())
	if len(ready) != 1 || ready[0].ID != later.ID {
		t.Errorf("the tick found %v ready, want the deal armed since", ready)
	}
}

// After a restart nothing is watched: a message evaluates nothing, and the first
// tick evaluates every armed deal from the database.
func TestARestartWatchesNothingUntilItsFirstTick(t *testing.T) {
	f := newOfferedFixture()
	f.setOffer("20")
	restarted := newArmedEvaluator(f.a.tr)
	restarted.sub = f.feed

	restarted.offer(btcFunding)
	restarted.evaluateOffered(context.Background())
	if got := f.evaluations(); got != 0 {
		t.Errorf("%d evaluations before the first tick, want none", got)
	}
	if got := f.handed(); len(got) != 0 {
		t.Errorf("handed over %d deals before the first tick", len(got))
	}

	if ready := restarted.tick(context.Background()); len(ready) != 1 {
		t.Errorf("the first tick found %d deals ready, want the armed one", len(ready))
	}
}

// Without a subscription the evaluator is the tick, as it was.
func TestWithoutASubscriptionTheTickEvaluatesAlone(t *testing.T) {
	f := newOfferedFixture()
	f.setOffer("20")
	e := newArmedEvaluator(f.a.tr)
	e.open = func(context.Context) channelSubscription { return nil }
	ticks := make(chan time.Time)
	e.ticks = ticks

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.run(ctx) }()

	ticks <- time.Now()
	select {
	case d := <-f.a.tr.armed.ready:
		if d.ID != f.a.deal.ID {
			t.Errorf("handed over %s, want %s", d.ID, f.a.deal.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the tick never handed the deal over")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}

// When the subscription ends the tick goes on alone.
func TestWhenTheSubscriptionEndsTheTickGoesOn(t *testing.T) {
	f := newOfferedFixture()
	f.setOffer("20")
	e := newArmedEvaluator(f.a.tr)
	messages := make(chan *goredis.Message)
	e.open = func(context.Context) channelSubscription { return endingFeed{f.feed, messages} }
	ticks := make(chan time.Time)
	e.ticks = ticks

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.run(ctx) }()

	close(messages)
	ticks <- time.Now()
	select {
	case <-f.a.tr.armed.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the tick never handed the deal over after the subscription ended")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("run returned %v", err)
	}
}

// endingFeed is a subscription whose messages a test ends.
type endingFeed struct {
	*fakeQuotes
	messages chan *goredis.Message
}

func (e endingFeed) Channel(...goredis.ChannelOption) <-chan *goredis.Message { return e.messages }
