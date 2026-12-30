package e2eprivate

// The world's work orders: what position-manager does with a deal's rules, the
// commands of gembo that read and change them, and the execution log.

import (
	"context"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/dealtrace"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
)

// ruleOrder is a work order and the pair and size its deal asked for.
type ruleOrder struct {
	domain.WorkOrder
	req OpenRequest
}

// ruleFlagSet are the flags of the commands that state rules.
type ruleFlagSet struct {
	enter, exit []domain.Rule
	chunk       *string
	exitChunk   *string
	atMaxHold   *string
	side        *string
}

func (f *ruleFlagSet) register(fs *flag.FlagSet) {
	rules := func(into *[]domain.Rule, all bool) func(string) error {
		return func(s string) error {
			rule := domain.Rule{AllAtOnce: all}
			for _, part := range strings.Split(s, " and ") {
				var figure, op, limit string
				if _, err := fmt.Sscan(part, &figure, &op, &limit); err != nil {
					return fmt.Errorf("%q is not a condition: %w", part, err)
				}
				rule.Conditions = append(rule.Conditions, domain.Condition{
					Figure: domain.Figure(figure), Op: domain.RuleOp(op), Limit: decimal.RequireFromString(limit),
				})
			}
			*into = append(*into, rule)
			return nil
		}
	}
	fs.Func("enter", "", rules(&f.enter, false))
	fs.Func("exit", "", rules(&f.exit, false))
	fs.Func("exit-all", "", rules(&f.exit, true))
	f.chunk, f.exitChunk = fs.String("chunk", "", ""), fs.String("exit-chunk", "", "")
	f.atMaxHold, f.side = fs.String("at-max-hold", "", ""), fs.String("side", "", "")
	_ = fs.Duration("confirm-for", 0, "") // the world has a rule hold at once
}

func amount(s string) decimal.Decimal {
	if s == "" {
		return decimal.Zero
	}
	return decimal.RequireFromString(s)
}

// exitTerms are the exit terms the flags state, over what there was.
func (f *ruleFlagSet) exitTerms(was *domain.ExitTerms, stop string, maxHold time.Duration) *domain.ExitTerms {
	out := domain.ExitTerms{SizeType: domain.SizeTypeQuantity}
	if was != nil {
		out = *was
	}
	if len(f.exit) > 0 {
		out.Rules = f.exit
	}
	if *f.exitChunk != "" {
		out.ChunkSize = amount(*f.exitChunk)
	}
	if stop != "" {
		out.StopLossSpreadPct = amount(stop)
	}
	if maxHold > 0 {
		out.MaxHoldMs = maxHold.Milliseconds()
	}
	if *f.atMaxHold != "" {
		out.AtMaxHold = domain.MaxHoldAction(*f.atMaxHold)
	}
	if len(out.Rules) == 0 {
		return nil
	}
	return &out
}

// ---- what gembo asks ----------------------------------------------------------------

func (w *world) armByRules(req OpenRequest, f *ruleFlagSet, stop string, maxHold, expiresIn time.Duration) (
	domain.Deal, domain.WorkOrder) {
	dealID := fmt.Sprintf("deal-rules-%d", len(w.work)+1)
	d := &domain.DealTrace{Deal: domain.Deal{ID: dealID, State: domain.DealStateArmed}}
	w.deals[dealID] = d
	o := &ruleOrder{req: req, WorkOrder: domain.WorkOrder{
		ID: fmt.Sprintf("work-%d", len(w.work)+1), DealID: dealID, Symbol: req.Symbol,
		LongExchangeID: req.Long, ShortExchangeID: req.Short, Strategy: domain.ArbitrageTypeFunding,
		Phase: domain.WorkEntry, State: domain.WorkWaiting, CreatedAt: w.now,
		Entry: &domain.EntryTerms{Rules: f.enter, ChunkSize: amount(*f.chunk), MaxImpactPct: req.MaxImpact,
			ExpiresAt: w.now.Add(expiresIn)},
		Exit: f.exitTerms(nil, stop, maxHold),
	}}
	figures := w.figures(o, domain.WorkEntry)
	o.Baseline = domain.WorkBaseline{
		EntrySpread: figures[domain.FigureSpread].Value, FundingAPR: figures[domain.FigureFundingAPR].Value,
	}
	w.work = append(w.work, o)
	return d.Deal, o.WorkOrder
}

func (w *world) order(id string) *ruleOrder {
	for _, o := range w.work {
		if o.ID == id {
			return o
		}
	}
	return nil
}

func (w *world) addRules(positionID string, f *ruleFlagSet, stop string, maxHold time.Duration) (domain.WorkOrder, error) {
	p, ok := w.positions[positionID]
	if !ok || p.Status != domain.PositionStatusOpen {
		return domain.WorkOrder{}, &APIError{Status: 409, Code: "invalid_status"}
	}
	exit := f.exitTerms(nil, stop, maxHold)
	if exit == nil || exit.MaxHoldMs <= 0 || exit.AtMaxHold == "" {
		return domain.WorkOrder{}, &APIError{Status: 400, Code: "invalid_max_hold"}
	}
	o := &ruleOrder{WorkOrder: domain.WorkOrder{
		ID: fmt.Sprintf("work-%d", len(w.work)+1), DealID: p.DealID, PositionID: p.ID, Symbol: p.Symbol,
		LongExchangeID: p.LongExchangeID, ShortExchangeID: p.ShortExchangeID, Strategy: p.ArbitrageType,
		Phase: domain.WorkExit, State: domain.WorkWaiting, CreatedAt: w.now, Exit: exit,
	}}
	o.Baseline.FundingAPR = w.figures(o, domain.WorkExit)[domain.FigureFundingAPR].Value
	w.work = append(w.work, o)
	return o.WorkOrder, nil
}

func (w *world) changeRules(id string, f *ruleFlagSet, stop string, maxHold time.Duration) (domain.WorkOrder, error) {
	o := w.order(id)
	switch {
	case o == nil:
		return domain.WorkOrder{}, &APIError{Status: 404, Code: "not_found"}
	case o.State == domain.WorkEnded:
		return domain.WorkOrder{}, &APIError{Status: 409, Code: "work_order_ended"}
	case len(f.enter) > 0 && o.Phase != domain.WorkEntry:
		return domain.WorkOrder{}, &APIError{Status: 409, Code: "entry_over"}
	}
	if len(f.enter) > 0 {
		entry := *o.Entry
		entry.Rules = f.enter
		o.Entry = &entry
	}
	if len(f.exit) > 0 || *f.exitChunk != "" {
		o.Exit = f.exitTerms(o.Exit, stop, maxHold)
	}
	return o.WorkOrder, nil
}

func (w *world) cancelRules(id, side string) (domain.WorkOrder, error) {
	o := w.order(id)
	switch {
	case o == nil:
		return domain.WorkOrder{}, &APIError{Status: 404, Code: "not_found"}
	case o.State == domain.WorkEnded:
		return domain.WorkOrder{}, &APIError{Status: 409, Code: "work_order_ended"}
	}
	if w.f.ruleCancelKeeps {
		return o.WorkOrder, nil
	}
	switch {
	case side == "entry" && o.PositionID != "" && o.Exit != nil:
		o.Phase, o.EntryEndReason = domain.WorkExit, domain.WorkCancelled
	default:
		if o.Phase == domain.WorkEntry {
			o.EntryEndReason = domain.WorkCancelled
		}
		w.endWork(o, domain.WorkCancelled)
		if o.PositionID == "" {
			w.deals[o.DealID].Deal.State = domain.DealStateCancelled
		}
	}
	return o.WorkOrder, nil
}

// CancelRules is the API asked directly, as the cleanup does.
func (w *world) CancelRules(_ context.Context, id string) error {
	w.events = append(w.events, "cancel rules")
	_, err := w.cancelRules(id, "all")
	return err
}

// dealTrace is a deal as deals show prints it: with what its rules did, told
// from its work orders as the API tells it.
func (w *world) dealTrace(id string) (domain.DealTrace, bool) {
	deal, ok := w.deals[id]
	if !ok {
		return domain.DealTrace{}, false
	}
	out := *deal
	var orders []domain.WorkOrder
	for _, o := range w.work {
		if o.DealID == id {
			orders = append(orders, o.WorkOrder)
		}
	}
	if len(orders) > 0 && !w.f.traceLosesRules {
		out.Rules = dealtrace.Assemble(domain.DealRecord{Deal: out.Deal, WorkOrders: orders}).Rules
	}
	return out, true
}

// ---- what position-manager does ----------------------------------------------------

// figures are what a rule compares, from the quotes of now.
func (w *world) figures(o *ruleOrder, phase domain.WorkPhase) domain.Figures {
	snap := w.snapshot()
	long, short := snap.View(o.LongExchangeID, o.Symbol), snap.View(o.ShortExchangeID, o.Symbol)
	per8h, _ := domain.Funding8hPct(long.Funding.FundingRate, short.Funding.FundingRate)
	spread := domain.SpreadInOf(long.Ticker.Ask, short.Ticker.Bid).Decimal
	if phase == domain.WorkExit {
		spread = exitSpread(long.Ticker.Ticker, short.Ticker.Ticker)
	}
	return domain.Figures{
		domain.FigureFundingAPR: domain.Known(domain.FundingAPRPct(per8h)),
		domain.FigureSpread:     domain.Known(spread),
	}
}

func (w *world) workTick() {
	for _, o := range w.work {
		if o.State == domain.WorkEnded {
			continue
		}
		p := w.positions[o.PositionID]
		if p != nil && p.Status == domain.PositionStatusClosing {
			if o.Exit != nil {
				o.Phase = domain.WorkExit
			}
			continue
		}
		if p != nil && p.Status == domain.PositionStatusClosed {
			// Whatever closed the position ended its order.
			w.endWork(o, string(p.CloseReason))
			continue
		}
		switch {
		case p != nil && o.Exit != nil && w.limitReached(o, p):
		case o.Phase == domain.WorkEntry:
			w.enterChunk(o, p)
		default:
			w.exitChunk(o, p)
		}
	}
}

func (w *world) limitReached(o *ruleOrder, p *domain.Position) bool {
	stop := o.Exit.StopLossSpreadPct
	if stop.IsPositive() && !w.f.stopLossIgnored &&
		w.figures(o, domain.WorkExit)[domain.FigureSpread].Value.Decimal.GreaterThanOrEqual(stop) {
		w.exit(o, p, p.LongFilledBaseQty, domain.CloseReasonExitStopLoss, "stop_loss", 0)
		return true
	}
	held := w.now.Sub(w.openedAt[p.ID])
	if o.Exit.MaxHoldMs > 0 && o.Exit.AtMaxHold == domain.AtMaxHoldClose && !w.f.maxHoldIgnored &&
		held >= time.Duration(o.Exit.MaxHoldMs)*time.Millisecond {
		w.exit(o, p, p.LongFilledBaseQty, domain.CloseReasonExitMaxHold, "max_hold", 0)
		return true
	}
	return false
}

func (w *world) enterChunk(o *ruleOrder, p *domain.Position) {
	if !w.now.Before(o.Entry.ExpiresAt) && !w.f.expiryIgnored {
		o.EntryEndReason = domain.WorkExpired
		if p != nil && o.Exit != nil {
			o.Phase = domain.WorkExit
			return
		}
		w.endWork(o, domain.WorkExpired)
		if p == nil {
			w.deals[o.DealID].Deal.State = domain.DealStateExpired
		}
		return
	}
	rule := domain.FirstMet(o.Entry.Rules, w.figures(o, domain.WorkEntry))
	if rule < 0 && w.f.rulesEnterAnyway {
		rule = 0
	}
	if rule < 0 || w.halted || w.mode != "live" || w.f.rulesNeverEnter {
		return
	}
	size := o.req.Quantity.Sub(o.Progress.EntryBaseQty)
	if o.Entry.ChunkSize.IsPositive() {
		size = decimal.Min(size, o.Entry.ChunkSize)
	}
	price := w.snapshot().View(o.LongExchangeID, o.Symbol).Ticker.Price
	if o.Progress.EntryBaseQty.Add(size).Mul(price).GreaterThan(w.capLeg) && !w.f.legCapIgnored && !w.resendNext {
		o.HoldReason = "order_guard/max_leg_notional_usd"
		return
	}
	w.resendNext = false

	if p == nil {
		for _, at := range w.closedAt {
			if w.now.Sub(at) < 10*time.Second {
				w.openedTooSoon = true
			}
		}
		p = &domain.Position{
			ID: fmt.Sprintf("pos-%d", len(w.positions)+1), DealID: o.DealID, Symbol: o.Symbol,
			Status: domain.PositionStatusOpen, ArbitrageType: domain.ArbitrageTypeFunding,
			LongExchangeID: o.LongExchangeID, ShortExchangeID: o.ShortExchangeID, Leverage: o.req.Leverage,
			MaxImpactPct: o.req.MaxImpact,
		}
		w.positions[p.ID] = p
		w.openedAt[p.ID] = w.now
		o.PositionID = p.ID
		w.deals[o.DealID].Deal.PositionID = p.ID
		w.record(p, domain.EventTriggered, domain.ActorStrategy, domain.TriggeredEvent{})
		now := w.now
		o.Progress.FirstFillAt = &now
		o.Baseline.FundingAPRAtFill = w.figures(o, domain.WorkEntry)[domain.FigureFundingAPR].Value
	}
	o.Chunks, o.HoldReason = o.Chunks+1, ""
	w.logChunk(o)
	w.sendLegs(o, p, "open", size)

	p.RequestedSize = p.RequestedSize.Add(size)
	p.LongFilledBaseQty, p.ShortFilledBaseQty = p.LongFilledBaseQty.Add(size), p.ShortFilledBaseQty.Add(size)
	long, short := w.prices(o, "open")
	pr := &o.Progress
	pr.EntryBaseQty, pr.EntryChunks, pr.EntryRule = pr.EntryBaseQty.Add(size), pr.EntryChunks+1, rule+1
	pr.EntryLongValue = pr.EntryLongValue.Add(long.Mul(size))
	pr.EntryShortValue = pr.EntryShortValue.Add(short.Mul(size))
	if pr.EntryBaseQty.Equal(o.req.Quantity) {
		o.EntryEndReason = domain.WorkComplete
		if o.Exit != nil {
			o.Phase = domain.WorkExit
		} else {
			w.endWork(o, domain.WorkComplete)
		}
	}
}

func (w *world) exitChunk(o *ruleOrder, p *domain.Position) {
	rule := domain.FirstMet(o.Exit.Rules, w.figures(o, domain.WorkExit))
	if rule < 0 || w.f.rulesNeverExit {
		return
	}
	size := p.LongFilledBaseQty
	if !o.Exit.Rules[rule].AllAtOnce && o.Exit.ChunkSize.IsPositive() {
		size = decimal.Min(size, o.Exit.ChunkSize)
	}
	number := rule + 1
	if w.f.wrongExitRule {
		number++
	}
	w.exit(o, p, size, domain.CloseReasonExitRule, "rule", number)
}

// exit closes size of each leg by an order's rules.
func (w *world) exit(o *ruleOrder, p *domain.Position, size decimal.Decimal, reason domain.CloseReason, trigger string,
	rule int) {
	if o.Phase == domain.WorkEntry {
		o.Phase = domain.WorkExit
	}
	o.Chunks++
	w.logChunk(o)
	w.sendLegs(o, p, "close", size)
	p.LongFilledBaseQty, p.ShortFilledBaseQty = p.LongFilledBaseQty.Sub(size), p.ShortFilledBaseQty.Sub(size)
	long, short := w.prices(o, "close")
	pr := &o.Progress
	pr.ExitBaseQty, pr.ExitChunks = pr.ExitBaseQty.Add(size), pr.ExitChunks+1
	pr.ExitLongValue = pr.ExitLongValue.Add(long.Mul(size))
	pr.ExitShortValue = pr.ExitShortValue.Add(short.Mul(size))
	pr.ExitRule, pr.ExitTrigger = rule, trigger
	if p.LongFilledBaseQty.IsPositive() {
		return
	}
	p.Status, p.CloseReason = domain.PositionStatusClosed, reason
	w.closedAt[p.ID] = w.now
	w.record(p, domain.EventClosed, domain.ActorStrategy, domain.ClosedEvent{CloseReason: reason})
	w.endWork(o, string(reason))
}

// prices are what each leg of a chunk fills at.
func (w *world) prices(o *ruleOrder, action string) (long, short decimal.Decimal) {
	snap := w.snapshot()
	l, s := snap.View(o.LongExchangeID, o.Symbol).Ticker, snap.View(o.ShortExchangeID, o.Symbol).Ticker
	if action == "open" {
		return l.Ask, s.Bid
	}
	return l.Bid, s.Ask
}

// sendLegs sends both orders of a chunk: the venues hold what follows, and the
// orders are recorded and logged.
func (w *world) sendLegs(o *ruleOrder, p *domain.Position, action string, size decimal.Decimal) {
	long, short := w.prices(o, action)
	for _, leg := range []struct {
		name, venue string
		side        domain.PositionSide
		buy         bool
		price       decimal.Decimal
	}{
		{"long", o.LongExchangeID, domain.PositionSideLong, action == "open", long},
		{"short", o.ShortExchangeID, domain.PositionSideShort, action == "close", short},
	} {
		at := slices.IndexFunc(w.held[leg.venue], func(h base.ExchangePosition) bool { return h.Symbol == o.Symbol })
		switch {
		case action == "open" && at < 0:
			w.held[leg.venue] = append(w.held[leg.venue], base.ExchangePosition{Symbol: o.Symbol, Side: leg.side, Contracts: size})
		case action == "open":
			w.held[leg.venue][at].Contracts = w.held[leg.venue][at].Contracts.Add(size)
		case at >= 0 && w.f.closeLeaves != leg.venue:
			w.held[leg.venue][at].Contracts = w.held[leg.venue][at].Contracts.Sub(size)
			if !w.held[leg.venue][at].Contracts.IsPositive() {
				w.held[leg.venue] = slices.Delete(w.held[leg.venue], at, at+1)
			}
		}
		side := domain.OrderSideSell
		if leg.buy {
			side = domain.OrderSideBuy
		}
		w.addOrder(p, leg.name, leg.venue, side, action, size)
		sent := &w.orders[p.ID][len(w.orders[p.ID])-1]
		if action == "open" {
			w.predict(p, leg.venue, leg.side, size)
		}
		order := execlog.Order{Leg: leg.name, ReduceOnly: action == "close", BaseQty: size}
		order.Stage = execlog.StageSent
		w.log(o, execlog.Record{Kind: execlog.KindOrder, Chunk: o.Chunks, ClientOrderID: sent.ClientOrderID, Order: &order})
		if w.f.logDropsOrder == action+" "+leg.name {
			continue
		}
		done := order
		done.Stage, done.Outcome, done.FilledBase = execlog.StageDone, execlog.OutcomeFilled, size
		done.Price = decimal.NewNullDecimal(leg.price)
		w.log(o, execlog.Record{Kind: execlog.KindOrder, Chunk: o.Chunks, ClientOrderID: sent.ClientOrderID, Order: &done})
	}
}

func (w *world) log(o *ruleOrder, r execlog.Record) {
	r.V, r.At, r.OrderID, r.DealID, r.PositionID = execlog.SchemaVersion, w.now, o.ID, o.DealID, o.PositionID
	w.execLog = append(w.execLog, r)
}

func (w *world) logChunk(o *ruleOrder) {
	w.log(o, execlog.Record{Kind: execlog.KindChunk, Chunk: o.Chunks, Decided: &execlog.Chunk{Send: true}})
}

func (w *world) endWork(o *ruleOrder, reason string) {
	now := w.now
	if w.f.wrongEndReason != "" && reason == w.f.wrongEndReason {
		reason = domain.WorkFailed
	}
	o.State, o.EndReason, o.EndedAt = domain.WorkEnded, reason, &now
	if w.f.logNoEnd {
		return
	}
	filled := o.Progress.EntryBaseQty
	if o.Phase == domain.WorkExit {
		filled = o.Progress.ExitBaseQty
	}
	w.log(o, execlog.Record{Kind: execlog.KindEnd, End: &execlog.End{Reason: reason, Filled: filled, Chunks: o.Chunks}})
}

// executionLog is the records of the run, as the stack's log directory holds
// them.
func (w *world) executionLog() ([]execlog.Record, error) {
	return slices.Clone(w.execLog), nil
}
