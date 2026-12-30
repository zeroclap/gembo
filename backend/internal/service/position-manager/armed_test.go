package positionmanager

// These tests are for issue #216: armed entry. The order path table
// (order_guard_test.go) runs it under every mode, the kill switch, its switch, a
// stale feed and a thin book; here is what is particular to it.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/positionfeed"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// ---------------------------------------------------------------------------
// The store of armed deals, on the mock position store
// ---------------------------------------------------------------------------

var _ store.ArmedDealStore = (*mockPositionStore)(nil)

func (m *mockPositionStore) ListArmedDeals(context.Context) ([]domain.Deal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Deal
	for _, d := range m.deals {
		if d.State == domain.DealStateArmed && !slices.ContainsFunc(m.works,
			func(w *domain.WorkOrder) bool { return w.DealID == d.ID }) {
			out = append(out, *d)
		}
	}
	return out, nil
}

// armedByID is the deal with this id while it is armed, else nil.
func (m *mockPositionStore) armedByID(id string) *domain.Deal {
	for _, d := range m.deals {
		if d.ID == id && d.State == domain.DealStateArmed {
			return d
		}
	}
	return nil
}

func (m *mockPositionStore) ExpireDeal(_ context.Context, _, id string, expired domain.DealEvent) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.armedByID(id)
	if d == nil || d.ExpiresAt.After(expired.At) {
		return false, nil
	}
	d.State, d.EndReason = domain.DealStateExpired, "expired"
	for _, w := range m.works {
		if w.DealID == id && w.State != domain.WorkEnded {
			w.State, w.EndReason, w.EntryEndReason = domain.WorkEnded, domain.WorkExpired, domain.WorkExpired
		}
	}
	m.record([]domain.DealEvent{expired})
	return true, nil
}

func (m *mockPositionStore) EnterArmedDeal(_ context.Context, deal *domain.Deal, p *domain.Position, triggered domain.DealEvent) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.armedByID(deal.ID)
	if d == nil || !d.ExpiresAt.After(triggered.At) {
		return false, nil
	}
	d.State, d.OfferAtCreate = domain.DealStateEntering, deal.OfferAtCreate
	p.ID, p.DealID = "position-of-"+d.ID, d.ID
	d.PositionID = p.ID
	stored := *p
	m.positions[p.ID] = &stored
	m.written[p.ID] = p.Status
	triggered.PositionID = p.ID
	m.record([]domain.DealEvent{triggered})
	return true, nil
}

func (m *mockPositionStore) AppendEventsOfDeals(_ context.Context, events ...domain.DealEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record(events)
	return nil
}

func (m *mockPositionStore) ListUnsentArmedPositions(context.Context) ([]domain.Position, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Position
	for _, p := range m.positions {
		if p.Status != domain.PositionStatusPending {
			continue
		}
		for _, d := range m.deals {
			if d.ID == p.DealID && d.ExpiresAt != nil {
				m.see(p)
				out = append(out, *p)
			}
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func offerKey(kind domain.ArbitrageType, symbol, a, b string) string {
	if b < a {
		a, b = b, a
	}
	return string(kind) + "|" + symbol + "|" + a + "|" + b
}

// fundingOffer is an opportunity long bybit and short okx at netAPR after fees,
// with quotes of now and 100,000 USD at them.
func fundingOffer(netAPR string) domain.Arbitrage {
	quote := domain.QuoteTimes{SourceTime: time.Now(), ReceivedAt: time.Now()}
	return domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding, Symbol: limitsSymbol, ExchangeA: "bybit", ExchangeB: "okx",
		Version: "v1:offer-" + netAPR,
		Funding: &domain.FundingArbitrage{
			Long:        domain.ArbitrageLeg{ExchangeID: "bybit", Quote: quote},
			Short:       domain.ArbitrageLeg{ExchangeID: "okx", Quote: quote},
			Fees:        domain.ArbitrageFees{NetAPRAfterFees: dec(netAPR)},
			EntryTopUSD: decimal.NewNullDecimal(dec("100000")),
		},
	}
}

func spreadOffer(netSpread string) domain.Arbitrage {
	quote := domain.QuoteTimes{SourceTime: time.Now(), ReceivedAt: time.Now()}
	return domain.Arbitrage{
		Type: domain.ArbitrageTypeSpread, Symbol: limitsSymbol, ExchangeA: "bybit", ExchangeB: "okx",
		Version: "v1:spread",
		Spread: &domain.SpreadArbitrage{
			BuyExchangeID: "bybit", SellExchangeID: "okx", BuyQuote: quote, SellQuote: quote,
			NetSpreadPct: dec(netSpread), EntryTopUSD: decimal.NewNullDecimal(dec("100000")),
		},
	}
}

// armedDeal is a deal that asks for the open p describes, armed for an hour, at
// a net APR of 10 % at least and a max impact of 0.5 %.
func armedDeal(p *domain.Position, edit ...func(*domain.DealRequest, *domain.DealBounds)) *domain.Deal {
	kind := p.ArbitrageType
	if kind == "" {
		kind = domain.ArbitrageTypeFunding
	}
	request := domain.DealRequest{
		Symbol: p.Symbol, LongExchangeID: p.LongExchangeID, LongCredentialID: "cred-long",
		ShortExchangeID: p.ShortExchangeID, ShortCredentialID: "cred-short",
		SizeType: p.SizeType, RequestedSize: p.RequestedSize, PortionSize: p.PortionSize,
		Leverage: p.Leverage, MaxImpactPct: dec("0.5"),
	}
	least := dec("10")
	bounds := domain.DealBounds{MinNetAPR: &least}
	for _, f := range edit {
		f(&request, &bounds)
	}
	expires := time.Now().Add(time.Hour)
	raw, err := json.Marshal(request)
	if err != nil {
		panic(err)
	}
	b, err := json.Marshal(bounds)
	if err != nil {
		panic(err)
	}
	return &domain.Deal{
		ID: "deal-" + p.ID, UserID: "test-user-id", Strategy: kind, Origin: domain.DealOriginOperator,
		OpportunityKey: domain.OpportunityKey(kind, p.Symbol, p.LongExchangeID, p.ShortExchangeID),
		State:          domain.DealStateArmed, Request: raw, Bounds: b, ExpiresAt: &expires,
	}
}

// armFor arms a deal for the open p describes on tr, with an offer that meets
// it and books deep enough for it.
func armFor(tr *Trader, ps *mockPositionStore, p *domain.Position, edit ...func(*domain.DealRequest, *domain.DealBounds)) *domain.Deal {
	d := armedDeal(p, edit...)
	ps.deals = append(ps.deals, d)
	tr.armed = newArmedEntries(ps)
	offer := fundingOffer("20")
	if err := tr.marketStore.SetArbitrage(context.Background(), offer); err != nil {
		panic(err)
	}
	tr.depthReaders = books{deepBook(), deepBook()}.readers()
	return d
}

// runArmed is one evaluation and what the executor does with its answer.
func runArmed(_ *testing.T, tr *Trader, _ *domain.Position) {
	ctx := context.Background()
	for _, d := range tr.checkArmed(ctx) {
		tr.enterArmed(ctx, d)
	}
}

// lastNotSent is the detail of the last not_sent event.
func lastNotSent(events []domain.DealEvent) string {
	for i := len(events) - 1; i >= 0; i-- {
		var e domain.NotSentEvent
		if events[i].Kind == domain.EventNotSent && json.Unmarshal(events[i].Payload, &e) == nil {
			return e.Detail
		}
	}
	return ""
}

// armed is a trader with one armed deal for 0.01 on each leg, which is tried on
// every evaluation however it was held.
type armedTrader struct {
	tr    *Trader
	ps    *mockPositionStore
	v     venues
	deal  *domain.Deal
	state *guardState
}

func newArmedTrader(edit ...func(*domain.DealRequest, *domain.DealBounds)) *armedTrader {
	ps, v := newMockPositionStore(), newVenues()
	tr, state := guardedTrader(ps, v, openSettings())
	d := armFor(tr, ps, pendingPosition("armed", domain.SizeTypeQuantity, "0.01", "", 0), edit...)
	tr.armed.backoff = 0
	return &armedTrader{tr: tr, ps: ps, v: v, deal: d, state: state}
}

func (a *armedTrader) tick() { runArmed(nil, a.tr, nil) }

// waiting fails the test unless the deal is armed, with nothing sent and no
// position.
func (a *armedTrader) waiting(t *testing.T) {
	t.Helper()
	if got := a.v.received(); len(got) != 0 {
		t.Errorf("the venues received %v", got)
	}
	if a.deal.State != domain.DealStateArmed || len(a.ps.positions) != 0 {
		t.Errorf("deal %s, %d positions; want it to wait", a.deal.State, len(a.ps.positions))
	}
}

func (a *armedTrader) kinds() []domain.DealEventKind { return a.ps.kinds() }

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// The deal records the offer it acted on, and every event of the entry is the
// strategy's.
func TestATriggeredDealRecordsWhatItActedOn(t *testing.T) {
	a := newArmedTrader()
	a.tick()

	if got := a.v.received(); len(got) == 0 {
		t.Fatalf("nothing sent; it says %q", lastNotSent(a.ps.events))
	}
	if a.deal.State != domain.DealStateEntering || a.deal.OfferAtCreate.Version != "v1:offer-20" ||
		a.deal.OfferAtCreate.Arbitrage == nil || a.deal.OfferAtCreate.ReadAt.IsZero() {
		t.Errorf("deal %+v", a.deal)
	}
	p := a.ps.positions["position-of-deal-armed"]
	if p == nil || p.Status != domain.PositionStatusOpen || p.MaxImpactPct.String() != "0.5" {
		t.Fatalf("position %+v", p)
	}
	for _, e := range a.ps.events {
		if e.Actor.Kind != domain.ActorStrategy || e.Actor.Path != string(orderguard.PathArmedEntry) {
			t.Errorf("%s by %+v", e.Kind, e.Actor)
		}
	}
	var triggered domain.TriggeredEvent
	if err := json.Unmarshal(a.ps.events[0].Payload, &triggered); err != nil {
		t.Fatal(err)
	}
	if triggered.OfferVersion != "v1:offer-20" || !triggered.NetAPRPct.Decimal.Equal(dec("20")) || triggered.NetSpreadPct.Valid {
		t.Errorf("triggered %+v", triggered)
	}
	// It entered once: the next evaluation finds nothing.
	a.tick()
	if got := a.v.received(); len(got) != 4 { // two margin settings and two orders
		t.Errorf("the venues received %v", got)
	}
}

// What the offer does not meet is what the deal waits for, and nothing is
// written of it.
func TestAnOfferThatDoesNotMeetTheDealIsWaitedFor(t *testing.T) {
	stale := fundingOffer("20")
	old := domain.QuoteTimes{SourceTime: time.Now().Add(-time.Minute)}
	stale.Funding.Long.Quote = old
	reversed := fundingOffer("20")
	reversed.Funding.Long.ExchangeID, reversed.Funding.Short.ExchangeID = "okx", "bybit"
	unsized := fundingOffer("20")
	unsized.Funding.EntryTopUSD = decimal.NullDecimal{}

	for name, tt := range map[string]struct {
		offer  *domain.Arbitrage
		bounds func(*domain.DealRequest, *domain.DealBounds)
	}{
		"none listed":    {},
		"below the edge": {offer: new(fundingOffer("9.99"))},
		// The deal asks no age: the quality policy's ten seconds apply.
		"old quotes":       {offer: &stale},
		"the other way":    {offer: &reversed},
		"older than asked": {offer: new(fundingOffer("20")), bounds: func(_ *domain.DealRequest, b *domain.DealBounds) { b.MaxOfferAgeMs = 1 }},
		"too little at the top": {offer: new(fundingOffer("20")), bounds: func(_ *domain.DealRequest, b *domain.DealBounds) {
			b.MinTopUSD = new(dec("100001"))
		}},
		"unknown size at the top": {offer: &unsized, bounds: func(_ *domain.DealRequest, b *domain.DealBounds) { b.MinTopUSD = new(dec("1")) }},
	} {
		t.Run(name, func(t *testing.T) {
			var edit []func(*domain.DealRequest, *domain.DealBounds)
			if tt.bounds != nil {
				edit = append(edit, tt.bounds)
			}
			a := newArmedTrader(edit...)
			ms := newMockMarketStore()
			ms.fallback = a.tr.marketStore.(*mockMarketStore).fallback
			a.tr.marketStore = ms
			if tt.offer != nil {
				_ = ms.SetArbitrage(context.Background(), *tt.offer)
			}
			time.Sleep(2 * time.Millisecond)

			a.tick()

			a.waiting(t)
			if got := a.kinds(); len(got) != 0 {
				t.Errorf("events %v, want none", got)
			}
		})
	}
}

// A reason that holds a deal is said once, and when it goes the deal enters.
func TestAHeldDealSaysWhyOnceAndEntersWhenItCan(t *testing.T) {
	for name, tt := range map[string]struct {
		hold, clear func(*armedTrader)
		rule        domain.NotSentRule
		says        string
	}{
		"kill switch": {
			hold: func(a *armedTrader) {
				a.state.kill = domain.KillSwitch{Halted: true, Reason: "test", Since: time.Now()}
			},
			clear: func(a *armedTrader) { a.state.kill = domain.KillSwitch{} },
			rule:  domain.RuleOrderGuard, says: string(orderguard.RuleKillSwitch),
		},
		"no cap": {
			hold: func(a *armedTrader) {
				s := openSettings()
				s.Caps.MaxOrderNotional = decimal.Zero
				a.state = setGuard(a.tr, s)
			},
			clear: func(a *armedTrader) { a.state = setGuard(a.tr, openSettings()) },
			rule:  domain.RuleOrderGuard, says: string(orderguard.RuleCapNotSet),
		},
		"over a cap": {
			hold: func(a *armedTrader) {
				s := openSettings()
				s.Caps.MaxOrderNotional = dec("1")
				a.state = setGuard(a.tr, s)
			},
			clear: func(a *armedTrader) { a.state = setGuard(a.tr, openSettings()) },
			rule:  domain.RuleOrderGuard, says: string(orderguard.RuleOrderNotional),
		},
		"thin book": {
			hold:  func(a *armedTrader) { a.tr.depthReaders = books{thinBook(), deepBook()}.readers() },
			clear: func(a *armedTrader) { a.tr.depthReaders = books{deepBook(), deepBook()}.readers() },
			rule:  domain.RuleDepth, says: "bybit long leg",
		},
		"order limits": {
			hold: func(a *armedTrader) { a.tr.marketStore.(*mockMarketStore).fallback.MinAmount = dec("1") },
			clear: func(a *armedTrader) {
				a.tr.marketStore.(*mockMarketStore).fallback.MinAmount = dec("0.001")
			},
			rule: domain.RuleOrderLimits, says: "order size rejected",
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newArmedTrader()
			tt.hold(a)
			a.tick()
			a.tick()
			a.tick()

			a.waiting(t)
			if got := a.kinds(); !slices.Equal(got, []domain.DealEventKind{domain.EventNotSent}) {
				t.Fatalf("events %v, want one not_sent", got)
			}
			var notSent domain.NotSentEvent
			if err := json.Unmarshal(a.ps.events[0].Payload, &notSent); err != nil {
				t.Fatal(err)
			}
			if notSent.Rule != tt.rule || notSent.What != "open" || !containsAll(notSent.Detail, tt.says) {
				t.Errorf("not sent %+v, want %s saying %q", notSent, tt.rule, tt.says)
			}

			tt.clear(a)
			a.tick()
			if len(a.v.received()) == 0 {
				t.Errorf("not entered once cleared; it says %q", lastNotSent(a.ps.events))
			}
		})
	}
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

// A deal whose credential is gone cannot be entered, and says so.
func TestADealWithoutItsCredentialWaits(t *testing.T) {
	a := newArmedTrader()
	a.tr.registry = base.NewPrivateExchangeRegistry() // the stored credential decides
	a.tick()

	a.waiting(t)
	if said := lastNotSent(a.ps.events); !strings.Contains(said, "cred-long not found") {
		t.Errorf("it says %q", said)
	}
}

// A feed that stops holds the deal and one that is back releases it, each said
// once on the deal.
func TestAStaleFeedHoldsAnArmedDeal(t *testing.T) {
	a := newArmedTrader()
	stale := staleFeeds(a.tr.logger)
	current := a.tr.feeds
	a.tr.feeds = stale
	a.tick()
	a.tick()
	a.waiting(t)

	a.tr.feeds = current
	a.tick()

	want := []domain.DealEventKind{
		domain.EventFeedHeld, domain.EventFeedHeld, domain.EventFeedReleased, domain.EventFeedReleased,
		domain.EventTriggered, domain.EventOpening, domain.EventStep, domain.EventOpened,
	}
	if got := a.kinds(); !slices.Equal(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
}

// A held deal is not asked about again until its backoff has passed.
func TestAHeldDealIsLeftForAWhile(t *testing.T) {
	a := newArmedTrader()
	a.tr.armed.backoff = 500 * time.Millisecond
	book := thinBook()
	a.tr.depthReaders = books{book, deepBook()}.readers()

	a.tick()
	a.tick()
	if got := book.readCount(); got != 1 {
		t.Errorf("%d reads of the book, want 1 within the backoff", got)
	}
	time.Sleep(a.tr.armed.backoff)
	a.tick()
	if got := book.readCount(); got != 2 {
		t.Errorf("%d reads of the book, want 2 after the backoff", got)
	}
}

// An expired deal is ended and not entered, whatever its offer, the switch and
// the kill switch.
func TestAnExpiredDealIsNotEntered(t *testing.T) {
	a := newArmedTrader()
	settings := openSettings()
	settings.Automatic.ArmedEntry = false
	a.state = setGuard(a.tr, settings)
	expires := time.Now().Add(-time.Second)
	a.deal.ExpiresAt = &expires

	a.tick()
	a.tick()

	if a.deal.State != domain.DealStateExpired || len(a.v.received()) != 0 || len(a.ps.positions) != 0 {
		t.Errorf("deal %s, venues %v", a.deal.State, a.v.received())
	}
	if got := a.kinds(); !slices.Equal(got, []domain.DealEventKind{domain.EventExpired}) {
		t.Errorf("events %v, want one expired", got)
	}
}

// One that expired while it waited for the executor is not entered either, nor
// is one that was cancelled.
func TestADealThatEndedWhileItWaitedForTheExecutorIsNotEntered(t *testing.T) {
	for name, end := range map[string]func(*armedTrader, *domain.Deal){
		"cancelled": func(a *armedTrader, _ *domain.Deal) { a.deal.State = domain.DealStateCancelled },
		"expired": func(a *armedTrader, queued *domain.Deal) {
			expires := time.Now().Add(-time.Second)
			queued.ExpiresAt, a.deal.ExpiresAt = &expires, &expires
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newArmedTrader()
			ready := a.tr.checkArmed(context.Background())
			if len(ready) != 1 {
				t.Fatalf("ready %d", len(ready))
			}
			end(a, &ready[0])

			a.tr.enterArmed(context.Background(), ready[0])

			if len(a.v.received()) != 0 || len(a.ps.positions) != 0 {
				t.Errorf("venues %v, %d positions", a.v.received(), len(a.ps.positions))
			}
		})
	}
}

// After a restart every armed deal is evaluated again from the store, and none
// is opened twice.
func TestARestartEvaluatesAgainAndOpensNothingTwice(t *testing.T) {
	a := newArmedTrader()
	ctx := context.Background()
	// The first process stops between its evaluation and its executor.
	queued := a.tr.checkArmed(ctx)
	if len(queued) != 1 {
		t.Fatalf("ready %d", len(queued))
	}
	restart := func() *Trader {
		tr, _ := guardedTrader(a.ps, a.v, openSettings())
		tr.marketStore, tr.depthReaders = a.tr.marketStore, a.tr.depthReaders
		tr.armed = newArmedEntries(a.ps)
		return tr
	}

	second := restart()
	runArmed(t, second, nil)
	if got := a.v.received(); len(got) != 4 {
		t.Fatalf("the venues received %v, want one open", got)
	}

	// The same deal handed over again, by the first process's queue or after
	// another restart, is claimed by nobody.
	second.enterArmed(ctx, queued[0])
	third := restart()
	third.failUnsentArmedOpens(ctx)
	runArmed(t, third, nil)
	if got := a.v.received(); len(got) != 4 {
		t.Errorf("the venues received %v, want no second open", got)
	}
}

// A position that was claimed and not sent before a stop is failed at the next
// start, and nothing is sent. An operator's pending position is left alone.
func TestAnUnsentArmedOpenIsFailedAtStartup(t *testing.T) {
	a := newArmedTrader()
	ctx := context.Background()
	p, _, err := armedPosition(a.deal)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := a.ps.EnterArmedDeal(ctx, a.deal, p, domain.DealEvent{Kind: domain.EventTriggered, At: time.Now()}); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	mine := pendingPosition("mine", domain.SizeTypeQuantity, "0.01", "", 0)
	mine.UserID = "test-user-id"
	a.ps.positions[mine.ID] = mine

	a.tr.failUnsentArmedOpens(ctx)
	runArmed(t, a.tr, nil)

	if got := a.v.received(); len(got) != 0 {
		t.Errorf("the venues received %v", got)
	}
	got := a.ps.positions[p.ID]
	if got.Status != domain.PositionStatusFailed || !strings.Contains(got.ErrorMessage, "stopped before the first order") {
		t.Errorf("status %s, %q", got.Status, got.ErrorMessage)
	}
	if mine.Status != domain.PositionStatusPending {
		t.Errorf("an operator's position became %s", mine.Status)
	}
	want := []domain.DealEventKind{domain.EventTriggered, domain.EventNotSent, domain.EventFailed}
	if kinds := a.kinds(); !slices.Equal(kinds, want) {
		t.Errorf("events %v, want %v", kinds, want)
	}
}

// Each portion of a stepped armed open is held to the deal: the first that the
// offer or the feed no longer allows is not sent, and what is open stays.
func TestASteppedArmedOpenStopsWhenItsConditionsGo(t *testing.T) {
	for name, change := range map[string]struct {
		change func(*Trader)
		rule   domain.NotSentRule
		says   string
	}{
		"the edge went": {
			change: func(tr *Trader) { _ = tr.marketStore.SetArbitrage(context.Background(), fundingOffer("1")) },
			rule:   domain.RuleOffer, says: "below min_net_apr 10",
		},
		"the offer went": {
			change: func(tr *Trader) { tr.marketStore.(*mockMarketStore).offers = map[string]domain.Arbitrage{} },
			rule:   domain.RuleOffer, says: "not listed any more",
		},
		"the feed stopped": {
			change: func(tr *Trader) {
				tr.feeds.source = feedFunc(func(context.Context, string, string) (positionfeed.Heartbeat, bool, error) {
					return positionfeed.Heartbeat{}, false, nil
				})
			},
			rule: domain.RuleFeed, says: "bybit and okx",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ps, v := newMockPositionStore(), newVenues()
			var tr *Trader
			// The change happens once the first portion is on its way.
			done := false
			long := beforeOrderExchange{v.bybit, func() error {
				if !done {
					done = true
					change.change(tr)
				}
				return nil
			}}
			tr = newTestTrader(ps, long, v.okx)
			armFor(tr, ps, pendingPosition("steps", domain.SizeTypeQuantity, "0.02", "0.01", 2))

			runArmed(t, tr, nil)

			wantAmounts(t, "bybit", v.bybit.orderAmounts(), 0.01)
			wantAmounts(t, "okx", v.okx.orderAmounts(), 0.01)
			got := ps.positions["position-of-deal-steps"]
			if got.Status != domain.PositionStatusOpen || got.StepsCompleted != 1 || got.StopReason != domain.StopReasonConditions {
				t.Errorf("status %s, steps %d, stop reason %q: %s", got.Status, got.StepsCompleted, got.StopReason, got.ErrorMessage)
			}
			var notSent domain.NotSentEvent
			for _, e := range ps.events {
				if e.Kind == domain.EventNotSent {
					_ = json.Unmarshal(e.Payload, &notSent)
				}
			}
			if notSent.Rule != change.rule || notSent.What != "step 2" || !strings.Contains(notSent.Detail, change.says) {
				t.Errorf("not sent %+v, want %s saying %q", notSent, change.rule, change.says)
			}
		})
	}
}

// A spread deal waits while its target or stop-loss is already met, and enters
// at its net spread.
func TestAnArmedSpreadDeal(t *testing.T) {
	ps, v := newMockPositionStore(), newVenues()
	tr, _ := guardedTrader(ps, v, openSettings())
	p := pendingPosition("spread", domain.SizeTypeQuantity, "0.01", "", 0)
	p.ArbitrageType = domain.ArbitrageTypeSpread
	d := armFor(tr, ps, p, func(r *domain.DealRequest, b *domain.DealBounds) {
		r.TargetSpreadPct, r.StopLossSpreadPct = dec("0.1"), dec("2")
		least := dec("0.5")
		b.MinNetAPR, b.MinNetSpread = nil, &least
	})
	tr.armed.backoff = 0
	ms := tr.marketStore.(*mockMarketStore)
	_ = ms.SetArbitrage(context.Background(), spreadOffer("0.8"))
	// The exit spread, short ask less long bid over their middle, is past the
	// stop-loss.
	ms.setTicker("bybit", limitsSymbol, dec("49000"), dec("49001"))
	ms.setTicker("okx", limitsSymbol, dec("50999"), dec("51000"))

	runArmed(t, tr, nil)
	if d.State != domain.DealStateArmed || !strings.Contains(lastNotSent(ps.events), "stop_loss is already met") {
		t.Fatalf("deal %s, it says %q", d.State, lastNotSent(ps.events))
	}

	ms.setTicker("bybit", limitsSymbol, dec("49999"), dec("50000"))
	ms.setTicker("okx", limitsSymbol, dec("50400"), dec("50401"))
	runArmed(t, tr, nil)

	position := ps.positions["position-of-deal-spread"]
	if position == nil || position.Status != domain.PositionStatusOpen || position.ArbitrageType != domain.ArbitrageTypeSpread ||
		!position.TargetSpreadPct.Equal(dec("0.1")) {
		t.Fatalf("position %+v; it says %q", position, lastNotSent(ps.events))
	}
}

// A size in money is converted at the stored prices to be checked, and sized by
// the open as any is.
func TestAnArmedSizeInMoney(t *testing.T) {
	a := newArmedTrader(func(r *domain.DealRequest, _ *domain.DealBounds) {
		r.SizeType, r.RequestedSize = domain.SizeTypePrice, dec("500")
	})
	ms := a.tr.marketStore.(*mockMarketStore)
	ms.setPrice("bybit", limitsSymbol, dec("50000"))
	ms.setPrice("okx", limitsSymbol, dec("50000"))

	a.tick()

	wantAmounts(t, "bybit", a.v.bybit.orderAmounts(), 0.01)
}

// A deal with no minimum edge or no max impact is not one the API stores: it is
// never entered.
func TestADealWithoutItsLimitsIsNotEntered(t *testing.T) {
	for name, edit := range map[string]func(*domain.DealRequest, *domain.DealBounds){
		"no edge":       func(_ *domain.DealRequest, b *domain.DealBounds) { b.MinNetAPR = nil },
		"no max impact": func(r *domain.DealRequest, _ *domain.DealBounds) { r.MaxImpactPct = decimal.Zero },
	} {
		t.Run(name, func(t *testing.T) {
			a := newArmedTrader(edit)
			a.tick()
			a.waiting(t)
		})
	}
}

// A close that was asked for goes before an armed open that is waiting for the
// executor.
func TestARequestGoesBeforeAnArmedOpen(t *testing.T) {
	a := newArmedTrader()
	held := heldPosition(domain.PositionStatusClosing)
	a.ps.positions[held.ID] = held
	ready := a.tr.checkArmed(context.Background())
	if len(ready) != 1 {
		t.Fatalf("ready %d", len(ready))
	}
	ch := make(chan *goredis.Message, 1)
	ch <- &goredis.Message{Channel: rediskey.UserPositionClosing(held.UserID), Payload: held.ID}

	if !a.tr.enterAfterRequests(context.Background(), ch, ready[0]) {
		t.Fatal("the channel is open")
	}

	// The close of both legs, then the armed open's margin settings and orders.
	got := a.v.received()
	var order []string
	for _, call := range a.v.bybit.createdOrders {
		order = append(order, string(call.side))
	}
	if !slices.Equal(order, []string{"sell", "buy"}) {
		t.Errorf("bybit was sent %v, want the close's sell before the open's buy (%v)", order, got)
	}
	if a.ps.positions[held.ID].Status != domain.PositionStatusClosed {
		t.Errorf("the close left it %s", a.ps.positions[held.ID].Status)
	}

	closed := make(chan *goredis.Message)
	close(closed)
	if a.tr.enterAfterRequests(context.Background(), closed, ready[0]) {
		t.Error("a closed channel")
	}
}
