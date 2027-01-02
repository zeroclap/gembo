package e2eprivate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/accountflat"
	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2epublic"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/depth"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// world is a fake of everything a run talks to, with a clock that only moves when
// the run waits. It behaves as a working system does; each test breaks one thing
// and checks that the run says so, and that the accounts end flat. Its gembo is
// in gembo_world_test.go.
type world struct {
	now time.Time

	// the stack
	mode    orderguard.Mode
	halted  bool
	capUSD  decimal.Decimal
	capLeg  decimal.Decimal
	started time.Time

	// the work orders, oldest first, and the execution log
	work    []*ruleOrder
	execLog []execlog.Record
	// resendNext is that position-manager forgot the leg cap when it started.
	resendNext bool

	// the automatic top-ups asked for and sent
	topUps       map[string]*topUpOpt
	closeLevels  map[string]decimal.Decimal // the positions opted into closing in time
	transfers    map[string][]domain.MarginTransfer
	sentAfterOff bool

	positions map[string]*domain.Position
	deals     map[string]*domain.DealTrace // by deal ID
	armed     map[string]ArmRequest        // what each armed deal asked for
	orders    map[string][]domain.ExchangeOrder
	held      map[string][]base.ExchangePosition
	free      map[string]decimal.Decimal
	seq       int
	closedAt  map[string]time.Time
	openedAt  map[string]time.Time
	// openedTooSoon is set by a position asked for before position-manager would
	// have recorded the balances of one that had just closed.
	openedTooSoon bool

	snap  Snapshot
	books map[string]base.OrderBook

	// settleIn is when both venues settle funding, from the start of the run.
	settleIn time.Duration
	// lowVolume lists the venues where the good contract trades too little.
	lowVolume map[string]bool
	// widened is that the bid-ask spread has grown since the run started.
	widened bool

	f faults

	// clock is what gembo waits with: the world, unless a test wraps it.
	clock Clock

	// what the run did, for the tests to look at
	restarts []orderguard.Mode
	creates  []OpenRequest // by gembo and past it
	venueOps []string
	// commands are the gembo commands that ran, like "positions show".
	commands []string
	// apiCreates and apiCloses count what was asked of the API past gembo.
	apiCreates, apiCloses int
	// events is what changed the stack or an account, in order.
	events []string
}

// faults are the things a test breaks.
type faults struct {
	noVenueHold      string // an open that leaves nothing on this venue
	noOrderID        bool
	closeLeaves      string // a close that leaves the position on this venue
	flattenLeaves    string // a flatten that cannot close this venue
	pnlIncomplete    bool
	reconDiffers     bool
	reconNever       bool
	monitorOff       bool // the spread monitor never closes
	monitorReason    domain.CloseReason
	autoCloseOff     bool
	guardAllowsAll   bool // the guard refuses nothing
	resumeFails      bool
	resumeFailsOnce  bool
	restartFails     orderguard.Mode
	thresholdMetOnce bool // the market widens under the first spread open
	capOver          bool // the stack's cap differs from the run's rules
	autoPathsOff     bool
	noFundingPay     bool
	impactIgnored    bool // an open over its max impact is taken
	noPrediction     bool // position-manager records no predicted fill
	predictsAlways   bool // position-manager reads books with no max impact
	accountsDiffer   bool
	noEquityRecords  bool // no balance is recorded, so no account is judged
	listenNever      bool
	balanceReadFails bool

	// of gembo
	gemboFails             string // this command exits 1 and does nothing
	gemboExitsZero         string // this command exits 0 whatever it prints
	gemboExitsOne          string // this command exits 1 whatever it prints
	gemboLosesOpenReply    bool   // an open stores the position, and then fails
	gemboSaysClosed        bool   // a close does nothing and is reported as done
	gemboListsNothing      bool
	gemboIgnoresKillSwitch bool // an open is asked for with the kill switch on

	// of the deals
	dealLosesClose   bool // no close_requested event is recorded
	dealHoldsAnother bool // the stored offer is not the one that was sent

	// of entry and exit by rules
	exitSwitchedOff  bool // position-manager has the exit_order path off
	rulesNeverEnter  bool
	rulesEnterAnyway bool // a rule that does not hold sends a chunk
	rulesNeverExit   bool
	legCapIgnored    bool // the chunk that is over the cap is sent
	restartResends   bool // a restart sends the chunk the cap held
	ruleCancelKeeps  bool // a cancel is answered and the order goes on
	expiryIgnored    bool
	stopLossIgnored  bool
	maxHoldIgnored   bool
	wrongExitRule    bool   // the order says another rule fired
	wrongEndReason   string // an order that would end so says it failed
	logDropsOrder    string // no record of how "open long" and the like ended
	logNoEnd         bool
	traceLosesRules  bool

	// of automatic margin top-up
	topUpSwitchedOff bool // position-manager has the margin_topup path off
	topUpNever       bool // an opted-in leg is given nothing
	topUpNotAtVenue  bool // a transfer is recorded that the venue does not show
	topUpOverCap     bool // a transfer over the cap of one is sent
	topUpOverLegDay  bool // a leg is given more than its day's cap
	topUpIgnoresOff  bool // one more is sent after it is switched off
	topUpNeverAsks   bool // switching on with a leg under its trigger is not refused
	topUpNotTold     bool // the deal does not tell the transfer

	// of closing in time
	closeSwitchedOff bool // position-manager has the margin_close path off
	closeNever       bool // an opted-in leg at its level closes nothing
	closeWrongReason bool // it is closed as asked for by an operator
	closeNoTrigger   bool // the deal does not say what the close was decided on
	closeNeverAsks   bool // switching on with a leg at its level is not refused

	// of armed entry
	armedNeverEnters bool
	armedIgnoresEdge bool // a deal is entered whatever edge it waits for
	armedCancelKeeps bool // a cancel is answered and the deal stays armed
	armedByOperator  bool // the entry is recorded as an operator's
	armedSwitchedOff bool // position-manager has armed entry off
}

const fakeSymbol = "SOL/USDT:USDT"

// worldVenues are the venues of the fake world: the ones with a test account.
var worldVenues = slices.Clone(ciaccounts.Venues)

func newWorld() *world {
	w := &world{
		now:    time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
		mode:   orderguard.ModeLive,
		capUSD: decimal.NewFromInt(12),
		// Two orders of the world's contract, at about $8, fit under it.
		capLeg:    decimal.NewFromInt(20),
		positions: map[string]*domain.Position{},
		topUps:    map[string]*topUpOpt{},

		closeLevels: map[string]decimal.Decimal{},

		transfers: map[string][]domain.MarginTransfer{},
		deals:     map[string]*domain.DealTrace{},
		armed:     map[string]ArmRequest{},
		orders:    map[string][]domain.ExchangeOrder{},
		held:      map[string][]base.ExchangePosition{},
		free:      map[string]decimal.Decimal{},
		closedAt:  map[string]time.Time{},
		openedAt:  map[string]time.Time{},
		books:     map[string]base.OrderBook{},
		settleIn:  30 * time.Minute,
	}
	w.started = w.now
	w.clock = w
	for _, v := range worldVenues {
		w.free[v] = decimal.NewFromInt(50)
	}
	return w
}

// snapshot builds what the stores hold: fifty fillers per venue that fail the
// rules, and one good contract, listed on every venue at nearly one price.
func (w *world) snapshot() Snapshot {
	prices := map[string]string{"bybit": "8.000", "binance": "8.010", "okx": "8.020", "aster": "8.030", "hyperliquid": "8.040", "whitebit": "8.050"}
	snap := Snapshot{Now: w.now, Venues: map[string]map[string]*VenueView{}}
	for _, v := range worldVenues {
		views := map[string]*VenueView{}
		mk := func(symbol string, price string, volume string) *VenueView {
			p := decimal.RequireFromString(price)
			half := decimal.RequireFromString("0.001")
			if w.widened {
				half = decimal.RequireFromString("0.002")
			}
			return &VenueView{
				Market: domain.Market{
					ExchangeID: v, Symbol: symbol, BaseAsset: strings.SplitN(symbol, "/", 2)[0],
					QuoteAsset: "USDT", SettleAsset: "USDT", MarketType: domain.MarketTypePerpetual,
					Active: true, TradingStatus: domain.TradingStatusTrading, NativeID: strings.ReplaceAll(symbol, "/", ""),
					BaseID: strings.SplitN(symbol, "/", 2)[0], AssetClass: domain.AssetClassCrypto,
					ListedAt: w.now.AddDate(-1, 0, 0), TakerFee: decimal.RequireFromString("0.0005"),
					ContractSize: decimal.NewFromInt(1), MinAmount: decimal.NewFromInt(1), AmountStep: decimal.NewFromInt(1),
				},
				Ticker: e2epublic.TickerView{
					Ticker: domain.Ticker{
						ExchangeID: v, Symbol: symbol, Price: p, Bid: p.Sub(half), Ask: p.Add(half),
						Volume24h: decimal.RequireFromString(volume),
					},
					Usable: true, Valid: true,
				},
				Funding: &e2epublic.FundingView{FundingRate: domain.FundingRate{
					ExchangeID: v, Symbol: symbol, Rate: decimal.RequireFromString("0.0001"),
					NextFundingTime: w.started.Add(w.settleIn), IntervalHours: 8,
				}},
			}
		}
		for i := range 50 {
			sym := fmt.Sprintf("F%02d/USDT:USDT", i)
			views[sym] = mk(sym, "8.000", "1") // no volume: fails the rules
		}
		volume := "500000"
		if w.lowVolume[v] {
			volume = "1"
		}
		views[fakeSymbol] = mk(fakeSymbol, prices[v], volume)
		snap.Venues[v] = views
	}
	return snap
}

func (w *world) book(venue, symbol string) base.OrderBook {
	v := w.snapshot().Venues[venue][symbol]
	bid, ask := v.Ticker.Bid, v.Ticker.Ask
	one := decimal.RequireFromString("0.001")
	amount := decimal.NewFromInt(100000)
	return base.OrderBook{
		Symbol: symbol,
		Bids:   []base.BookLevel{{Price: bid, Amount: amount}, {Price: bid.Sub(one), Amount: amount}},
		Asks:   []base.BookLevel{{Price: ask, Amount: amount}, {Price: ask.Add(one), Amount: amount}},
	}
}

// ---- Clock ---------------------------------------------------------------------

func (w *world) Now() time.Time { return w.now }

func (w *world) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.now = w.now.Add(d)
	w.tick()
	return nil
}

// fakeNetAPR is the net APR after fees of every opportunity the world lists.
var fakeNetAPR = decimal.NewFromInt(10)

// enterArmed is position-manager entering each armed deal whose edge is met.
func (w *world) enterArmed() {
	for _, id := range slices.Sorted(maps.Keys(w.armed)) {
		req, d := w.armed[id], w.deals[id]
		if d.Deal.State != domain.DealStateArmed || w.f.armedNeverEnters || w.halted || w.mode != orderguard.ModeLive ||
			(req.MinNetAPR.GreaterThan(fakeNetAPR) && !w.f.armedIgnoresEdge) {
			continue
		}
		for _, at := range w.closedAt {
			if w.now.Sub(at) < 10*time.Second {
				w.openedTooSoon = true
			}
		}
		p := &domain.Position{
			ID: fmt.Sprintf("pos-%d", len(w.positions)+1), DealID: id, Symbol: req.Symbol, Status: domain.PositionStatusPending,
			ArbitrageType: domain.ArbitrageTypeFunding, RequestedSize: req.Quantity,
			LongExchangeID: req.Long, ShortExchangeID: req.Short, Leverage: req.Leverage, MaxImpactPct: req.MaxImpact,
		}
		w.positions[p.ID] = p
		version := offeredVersion(req.OpenRequest)
		d.Deal.PositionID = p.ID
		d.Deal.OfferAtCreate = domain.Offer{Schema: domain.OfferSchemaV1, Version: version}
		actor := domain.ActorStrategy
		if w.f.armedByOperator {
			actor = domain.ActorOperator
		}
		w.record(p, domain.EventTriggered, actor, domain.TriggeredEvent{OfferVersion: version})
	}
}

// arm stores an armed deal, as the API does.
func (w *world) arm(req ArmRequest) domain.Deal {
	id := fmt.Sprintf("deal-armed-%d", len(w.armed)+1)
	w.armed[id] = req
	w.deals[id] = &domain.DealTrace{
		Deal: domain.Deal{ID: id, State: domain.DealStateArmed},
		Events: []domain.DealEvent{{Kind: domain.EventArmed, At: w.now, Payload: json.RawMessage(`{}`),
			Actor: domain.Actor{Kind: domain.ActorOperator}}},
	}
	return w.deals[id].Deal
}

func (w *world) CancelDeal(_ context.Context, id string) error {
	d, ok := w.deals[id]
	if !ok {
		return &APIError{Status: 404, Code: "not_found"}
	}
	if d.Deal.State != domain.DealStateArmed {
		return &APIError{Status: 409, Code: "invalid_status"}
	}
	if !w.f.armedCancelKeeps {
		d.Deal.State = domain.DealStateCancelled
	}
	return nil
}

// opportunities are the funding opportunities the world lists: one for each pair
// of venues, short on the alphabetically first, which is not the direction the
// selection works out for equal rates.
func (w *world) opportunities() []domain.Arbitrage {
	var out []domain.Arbitrage
	venues := slices.Sorted(slices.Values(worldVenues))
	for i, a := range venues {
		for _, b := range venues[i+1:] {
			out = append(out, domain.Arbitrage{
				Type: domain.ArbitrageTypeFunding, Symbol: fakeSymbol, ExchangeA: a, ExchangeB: b,
				Funding: &domain.FundingArbitrage{
					Long: domain.ArbitrageLeg{ExchangeID: b}, Short: domain.ArbitrageLeg{ExchangeID: a},
					Fees: domain.ArbitrageFees{NetAPRAfterFees: fakeNetAPR},
				},
			})
		}
	}
	return out
}

// tick moves every position on by what the stack would have done in the meantime.
func (w *world) tick() {
	w.enterArmed()
	defer w.workTick()
	ids := make([]string, 0, len(w.positions))
	for id := range w.positions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := w.positions[id]
		switch p.Status {
		case domain.PositionStatusPending:
			w.process(p)
		case domain.PositionStatusClosing:
			w.finishClose(p, domain.CloseReasonNormal, true)
		case domain.PositionStatusOpen:
			w.topUpTick(p)
			if !w.marginCloseTick(p) {
				w.watch(p)
			}
		}
	}
}

func (w *world) refusal(p *domain.Position) string {
	if w.f.guardAllowsAll {
		return ""
	}
	switch {
	case w.mode != orderguard.ModeLive:
		return "order guard refused (" + string(orderguard.RuleDryRun) + "): mode is " + string(w.mode)
	case w.halted:
		return "order guard refused (" + string(orderguard.RuleKillSwitch) + "): halted"
	}
	price := w.snap.View(p.LongExchangeID, p.Symbol).Ticker.Price
	if p.RequestedSize.Mul(price).GreaterThan(w.capUSD) {
		return "order guard refused (" + string(orderguard.RuleOrderNotional) + "): over the cap"
	}
	return ""
}

func (w *world) process(p *domain.Position) {
	if msg := w.refusal(p); msg != "" {
		p.Status, p.ErrorMessage = domain.PositionStatusFailed, msg
		return
	}
	w.seq++
	qty := p.RequestedSize
	for _, leg := range []struct {
		name, venue string
		side        domain.PositionSide
		order       domain.OrderSide
	}{
		{"long", p.LongExchangeID, domain.PositionSideLong, domain.OrderSideBuy},
		{"short", p.ShortExchangeID, domain.PositionSideShort, domain.OrderSideSell},
	} {
		if w.f.noVenueHold != leg.venue {
			w.held[leg.venue] = append(w.held[leg.venue], base.ExchangePosition{Symbol: p.Symbol, Side: leg.side, Contracts: qty})
		}
		w.addOrder(p, leg.name, leg.venue, leg.order, "open", qty)
		if (p.MaxImpactPct.IsPositive() && !w.f.noPrediction) || w.f.predictsAlways {
			w.predict(p, leg.venue, leg.side, qty)
		}
	}
	p.Status, p.LongFilledBaseQty, p.ShortFilledBaseQty = domain.PositionStatusOpen, qty, qty
	w.marginFigures(p)
	w.openedAt[p.ID] = w.now
}

func (w *world) addOrder(p *domain.Position, leg, venue string, side domain.OrderSide, action string, qty decimal.Decimal) {
	id := fmt.Sprintf("%s-%s-%s-%d", venue, action, leg, len(w.orders[p.ID]))
	if w.f.noOrderID {
		id = ""
	}
	w.orders[p.ID] = append(w.orders[p.ID], domain.ExchangeOrder{
		PositionID: p.ID, ExchangeID: venue, ExchangeOrderID: id, Symbol: p.Symbol, Side: side, Leg: leg,
		// What position-manager records for a filled order: the venue's status.
		Action: action, FilledQty: qty, FilledBaseQty: qty, Status: "closed",
		ClientOrderID: fmt.Sprintf("cid-%s-%d", p.ID, len(w.orders[p.ID])),
	})
}

// fill walks the world's book of a venue as a market order opening a leg of this
// side and size would.
func (w *world) fill(venue, symbol string, side domain.PositionSide, qty decimal.Decimal) (best decimal.Decimal, res depth.Result) {
	book := w.book(venue, symbol)
	levels := book.Asks
	if side == domain.PositionSideShort {
		levels = book.Bids
	}
	one := decimal.NewFromInt(1)
	mid, _ := book.Depth(one).Mid()
	res, err := depth.Fill(levels, mid, one, qty)
	if err != nil {
		panic(err)
	}
	return levels[0].Price, res
}

// predict records on the last order what position-manager does with a book.
func (w *world) predict(p *domain.Position, venue string, side domain.PositionSide, qty decimal.Decimal) {
	best, res := w.fill(venue, p.Symbol, side, qty)
	o := &w.orders[p.ID][len(w.orders[p.ID])-1]
	o.QuotedPrice, o.PredictedPrice = decimal.NewNullDecimal(best), res.AvgPrice
}

// overLimit is why an open is over its max impact, as the API judges it.
func (w *world) overLimit(req OpenRequest) []string {
	if req.MaxImpact.IsZero() || w.f.impactIgnored {
		return nil
	}
	var out []string
	for _, leg := range []struct {
		venue string
		side  domain.PositionSide
	}{{req.Long, domain.PositionSideLong}, {req.Short, domain.PositionSideShort}} {
		if _, res := w.fill(leg.venue, req.Symbol, leg.side, req.Quantity); res.ImpactPct.Decimal.GreaterThan(req.MaxImpact) {
			out = append(out, fmt.Sprintf("%s %s leg: the impact going in is %s%%", leg.venue, leg.side, res.ImpactPct.Decimal.Round(6)))
		}
	}
	return out
}

// watch is what position-manager does to an open position by itself.
func (w *world) watch(p *domain.Position) {
	hasLeg := func(venue string) bool {
		return slices.ContainsFunc(w.held[venue], func(h base.ExchangePosition) bool { return h.Symbol == p.Symbol })
	}
	longGone, shortGone := !hasLeg(p.LongExchangeID), !hasLeg(p.ShortExchangeID)
	if longGone != shortGone && w.f.noVenueHold == "" && !w.f.autoCloseOff && !w.f.autoPathsOff {
		survivor, side := p.ShortExchangeID, domain.OrderSideBuy
		leg := "short"
		if shortGone {
			survivor, side, leg = p.LongExchangeID, domain.OrderSideSell, "long"
		}
		w.held[survivor] = slices.DeleteFunc(w.held[survivor], func(h base.ExchangePosition) bool { return h.Symbol == p.Symbol })
		w.addOrder(p, leg, survivor, side, "close", p.RequestedSize)
		p.Status, p.CloseReason = domain.PositionStatusClosed, domain.CloseReasonAutoClose
		w.closedAt[p.ID] = w.now
		w.record(p, domain.EventClosed, domain.ActorReactor, domain.ClosedEvent{CloseReason: p.CloseReason})
		return
	}
	if p.ArbitrageType == domain.ArbitrageTypeSpread && p.MaxHoldDuration > 0 && !w.f.monitorOff && !w.f.autoPathsOff &&
		w.now.Sub(w.openedAt[p.ID]) >= time.Duration(p.MaxHoldDuration)*time.Second {
		reason := domain.CloseReasonTimeout
		if w.f.monitorReason != "" {
			reason = w.f.monitorReason
		}
		w.finishClose(p, reason, true)
	}
}

func (w *world) finishClose(p *domain.Position, reason domain.CloseReason, sendOrders bool) {
	for _, leg := range []struct {
		name, venue string
		side        domain.OrderSide
	}{{"long", p.LongExchangeID, domain.OrderSideSell}, {"short", p.ShortExchangeID, domain.OrderSideBuy}} {
		if w.f.closeLeaves != leg.venue {
			w.held[leg.venue] = slices.DeleteFunc(w.held[leg.venue], func(h base.ExchangePosition) bool { return h.Symbol == p.Symbol })
		}
		if sendOrders {
			w.addOrder(p, leg.name, leg.venue, leg.side, "close", p.RequestedSize)
		}
	}
	p.Status, p.CloseReason = domain.PositionStatusClosed, reason
	w.closedAt[p.ID] = w.now
	w.record(p, domain.EventClosed, domain.ActorPositionManager, domain.ClosedEvent{CloseReason: reason})
}

// ---- API -----------------------------------------------------------------------

// Create and Close are the API asked directly. What gembo asks goes to create and
// close.
func (w *world) Create(_ context.Context, req OpenRequest) (domain.Position, error) {
	w.apiCreates++
	if over := w.overLimit(req); len(over) > 0 {
		return domain.Position{}, &APIError{Status: 400, Code: "depth_limit", Message: strings.Join(over, "; ")}
	}
	return w.create(req)
}

func (w *world) create(req OpenRequest) (domain.Position, error) {
	if !req.Target.IsZero() {
		if w.f.thresholdMetOnce {
			w.f.thresholdMetOnce = false
			w.widened = true // while the request is on its way
		}
		// Refused as the API refuses it: by the rule of the spread monitor, on the
		// quotes of now.
		quotes := w.snapshot()
		exit := exitSpread(quotes.View(req.Long, req.Symbol).Ticker.Ticker, quotes.View(req.Short, req.Symbol).Ticker.Ticker)
		asked := domain.Position{TargetSpreadPct: req.Target, StopLossSpreadPct: req.StopLoss}
		if _, met := asked.SpreadCloseReason(exit); met {
			return domain.Position{}, &APIError{Status: 400, Code: "spread_threshold_met", Message: "already met"}
		}
	}
	w.creates = append(w.creates, req)
	for _, at := range w.closedAt {
		if w.now.Sub(at) < 10*time.Second {
			w.openedTooSoon = true
		}
	}
	id := fmt.Sprintf("pos-%d", len(w.positions)+1)
	p := &domain.Position{
		ID: id, Symbol: req.Symbol, Status: domain.PositionStatusPending, ArbitrageType: domain.ArbitrageTypeFunding,
		RequestedSize: req.Quantity, LongExchangeID: req.Long, ShortExchangeID: req.Short, Leverage: req.Leverage,
		TargetSpreadPct: req.Target, StopLossSpreadPct: req.StopLoss, MaxHoldDuration: int64(req.MaxHold / time.Second),
		MaxImpactPct: req.MaxImpact,
	}
	if !req.Target.IsZero() || !req.StopLoss.IsZero() {
		p.ArbitrageType = domain.ArbitrageTypeSpread
	}
	p.DealID = "deal-" + id
	offer := domain.Offer{Schema: domain.OfferSchemaV1, Version: offeredVersion(req)}
	if w.f.dealHoldsAnother {
		offer.Version = "v1:another"
	}
	w.deals[p.DealID] = &domain.DealTrace{Deal: domain.Deal{
		ID: p.DealID, PositionID: id, State: domain.DealStateEntering, OfferAtCreate: offer,
	}}
	w.record(p, domain.EventCreated, domain.ActorOperator, nil)
	w.positions[id] = p
	return *p, nil
}

func (w *world) Position(_ context.Context, id string) (domain.Position, error) {
	p, ok := w.positions[id]
	if !ok {
		return domain.Position{}, &APIError{Status: 404, Code: "not_found"}
	}
	return *p, nil
}

func (w *world) Active(context.Context) ([]domain.Position, error) {
	var out []domain.Position
	for _, p := range w.positions {
		switch p.Status {
		case domain.PositionStatusClosed, domain.PositionStatusFailed:
		default:
			out = append(out, *p)
		}
	}
	return out, nil
}

func (w *world) Close(_ context.Context, id string) error {
	w.apiCloses++
	return w.close(id)
}

func (w *world) close(id string) error {
	w.events = append(w.events, "close")
	p, ok := w.positions[id]
	if !ok {
		return &APIError{Status: 404, Code: "not_found"}
	}
	if p.Status == domain.PositionStatusOpen {
		p.Status = domain.PositionStatusClosing
		if !w.f.dealLosesClose {
			w.record(p, domain.EventCloseRequested, domain.ActorOperator, domain.CloseRequestedEvent{Reason: domain.CloseReasonNormal})
		}
	}
	return nil
}

// offeredVersion is the version of the opportunity the world lists for a
// request: the same for the same trade.
func offeredVersion(req OpenRequest) string {
	return "v1:" + req.Long + "-" + req.Short + "-" + req.Symbol
}

// record puts an event on the deal of p, and the state the position now has.
func (w *world) record(p *domain.Position, kind domain.DealEventKind, actor domain.ActorKind, payload any) {
	d := w.deals[p.DealID]
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	d.Events = append(d.Events, domain.DealEvent{Kind: kind, Actor: domain.Actor{Kind: actor}, At: w.now, Payload: raw})
	d.Deal.State = domain.DealStateOf(p.Status)
	if p.Status == domain.PositionStatusClosed {
		d.Deal.EndReason = string(p.CloseReason)
	}
}

func (w *world) fundingAt() time.Time { return w.started.Add(w.settleIn) }

// payments are the funding payments recorded for a position.
func (w *world) payments(id string) []domain.FundingPayment {
	p := w.positions[id]
	if p == nil || w.f.noFundingPay || w.now.Before(w.fundingAt().Add(20*time.Second)) || w.openedAt[id].After(w.fundingAt()) {
		return nil
	}
	return []domain.FundingPayment{
		{PositionID: id, Leg: "long", ExchangeID: p.LongExchangeID, Payment: decimal.RequireFromString("-0.0007")},
		{PositionID: id, Leg: "short", ExchangeID: p.ShortExchangeID, Payment: decimal.RequireFromString("0.0006")},
	}
}

// ---- what gembo reads ------------------------------------------------------------

func (w *world) pnl(id string) (domain.PositionPnL, error) {
	p, ok := w.positions[id]
	if !ok {
		return domain.PositionPnL{}, &APIError{Status: 404, Code: "not_found"}
	}
	if w.f.pnlIncomplete || p.Status != domain.PositionStatusClosed {
		return domain.PositionPnL{PositionID: id, Complete: false, Issues: []string{"a closing fill is missing"}}, nil
	}
	funding := map[string]decimal.Decimal{}
	for _, f := range w.payments(id) {
		funding[f.Leg] = funding[f.Leg].Add(f.Payment)
	}
	leg := func(name, venue string) domain.LegPnL {
		l := domain.LegPnL{
			Leg: name, ExchangeID: venue, OpenedBaseQty: p.RequestedSize, ClosedBaseQty: p.RequestedSize,
			PricePnL: decimal.RequireFromString("0.002"), Funding: funding[name], Fees: decimal.RequireFromString("0.008"),
		}
		l.Net = l.PricePnL.Add(l.Funding).Sub(l.Fees)
		return l
	}
	out := domain.PositionPnL{
		PositionID: id, Symbol: p.Symbol, Currency: "USDT", Status: p.Status, Complete: true,
		Long: leg("long", p.LongExchangeID), Short: leg("short", p.ShortExchangeID),
	}
	out.Net, out.Funding = out.Long.Net.Add(out.Short.Net), out.Long.Funding.Add(out.Short.Funding)
	for _, o := range w.orders[id] {
		if !o.PredictedPrice.Valid {
			continue
		}
		if out.Predicted == nil {
			out.Predicted = &domain.FillPrediction{}
		}
		leg := &domain.LegPrediction{
			BaseQty: o.FilledBaseQty, QuotedPrice: o.QuotedPrice.Decimal,
			PredictedPrice: o.PredictedPrice.Decimal, FilledPrice: o.PredictedPrice.Decimal,
		}
		if o.Leg == "long" {
			out.Predicted.Long = leg
		} else {
			out.Predicted.Short = leg
		}
	}
	return out, nil
}

func (w *world) reconciliation(id string) domain.PositionReconciliation {
	if w.f.reconNever || w.now.Sub(w.closedAt[id]) < 25*time.Second {
		return domain.PositionReconciliation{PositionID: id, Status: domain.ReconcileIncomplete, Issues: []string{"the ledger has not been read"}}
	}
	rec := domain.PositionReconciliation{PositionID: id, Status: domain.ReconcileMatches}
	if w.f.reconDiffers {
		rec.Status = domain.ReconcileDiffers
		rec.Legs = []domain.LegReconciliation{{ExchangeID: "bybit", Parts: []domain.ReconcilePart{
			{Part: "fees", Gembo: decimal.RequireFromString("-0.008"), Ledger: decimal.RequireFromString("-0.02"), Within: false},
		}}}
	}
	return rec
}

func (w *world) equity() domain.LedgerReconciliation {
	out := domain.LedgerReconciliation{}
	traded := map[string]int{}
	for _, p := range w.positions {
		if len(w.orders[p.ID]) > 0 {
			traded[p.LongExchangeID]++
			traded[p.ShortExchangeID]++
		}
	}
	for _, v := range worldVenues {
		if traded[v] == 0 {
			continue
		}
		acc := domain.AccountReconciliation{ExchangeID: v, Judged: w.now.Sub(w.started) > time.Minute, Status: domain.ReconcileMatches}
		if w.openedTooSoon {
			acc.Judged = false
			acc.Issues = []string{"1 position(s) were open at a snapshot"}
		}
		// position-manager records a balance with nothing open when a position
		// closes: after one position there is one such record.
		if traded[v] < 2 || w.f.noEquityRecords {
			acc.Judged, acc.Status = false, domain.ReconcileIncomplete
			acc.Issues = []string{"the period holds fewer than two equity snapshots of this account"}
		}
		if w.f.accountsDiffer {
			acc.Judged, acc.Status = true, domain.ReconcileDiffers
			acc.Unexplained = decimal.RequireFromString("0.5")
		}
		out.Accounts = append(out.Accounts, acc)
	}
	return out
}

func (w *world) Halt(context.Context, string) error {
	w.events = append(w.events, "halt")
	w.halted = true
	return nil
}

func (w *world) resume() error {
	if w.f.resumeFails || w.f.resumeFailsOnce {
		w.f.resumeFailsOnce = false
		return &APIError{Status: 403, Code: "staff_only"}
	}
	w.halted = false
	return nil
}

// ---- Restarter -------------------------------------------------------------------

func (w *world) RestartPositionManager(_ context.Context, mode orderguard.Mode) error {
	w.restarts = append(w.restarts, mode)
	if w.f.restartFails == mode {
		return errors.New("position-manager would not start")
	}
	w.resendNext = w.f.restartResends
	w.mode = mode
	return nil
}

// ---- Venues ----------------------------------------------------------------------

func (w *world) FreeUSD(_ context.Context, venue string) (decimal.Decimal, error) {
	if w.f.balanceReadFails {
		return decimal.Zero, errors.New("the venue did not answer")
	}
	return w.free[venue], nil
}

func (w *world) Open(_ context.Context, venue string) ([]base.ExchangePosition, error) {
	return slices.Clone(w.held[venue]), nil
}

func (w *world) CloseAt(_ context.Context, venue, symbol string) error {
	w.venueOps = append(w.venueOps, "close "+venue+" "+symbol)
	before := len(w.held[venue])
	w.held[venue] = slices.DeleteFunc(w.held[venue], func(h base.ExchangePosition) bool { return h.Symbol == symbol })
	if len(w.held[venue]) == before {
		return fmt.Errorf("%s holds nothing in %s", venue, symbol)
	}
	return nil
}

func (w *world) Flatten(_ context.Context, venue string) accountflat.Result {
	w.venueOps = append(w.venueOps, "flatten "+venue)
	w.events = append(w.events, "flatten")
	res := accountflat.Result{Venue: venue, Found: len(w.held[venue])}
	if w.f.flattenLeaves == venue {
		res.Left = len(w.held[venue])
		return res
	}
	w.held[venue] = nil
	return res
}

// ---- MarketData --------------------------------------------------------------------

// worldBooks reads one venue's order books.
type worldBooks struct {
	w     *world
	venue string
}

func (b worldBooks) FetchOrderBook(_ context.Context, symbol string, _ int) (base.OrderBook, error) {
	return b.w.book(b.venue, symbol), nil
}

// env returns the environment of a run against the world. The market data goes
// through gembo and PublicData, as in a real run.
func (w *world) env() Env {
	w.snap = w.snapshot()
	gembo := NewGemboCLI("gembo", "http://127.0.0.1:1", "/gembo-config", WithGemboExec(w.gembo), WithAdminCLI(fakeAdminBinary, fakeAdminURL))
	books := map[string]base.DepthReader{}
	for _, v := range worldVenues {
		books[v] = worldBooks{w, v}
	}
	data := NewPublicData(gembo, books)
	data.now = w.Now
	return Env{Gembo: gembo, API: w, Venues: w, Market: data, Stack: w, Clock: w, Commit: "test",
		ExecutionLog: w.executionLog}
}

func (w *world) allFlat() bool {
	for _, v := range worldVenues {
		if len(w.held[v]) > 0 {
			return false
		}
	}
	return true
}

func heldLeg(symbol string) base.ExchangePosition {
	return base.ExchangePosition{Symbol: symbol, Side: domain.PositionSideLong, Contracts: decimal.NewFromInt(1)}
}
