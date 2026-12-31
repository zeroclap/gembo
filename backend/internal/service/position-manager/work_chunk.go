package positionmanager

// One chunk of a work order: its size, its orders, what they filled and what
// that makes of the order. Both sides of an order use these.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// What made a chunk go out.
const (
	triggerRule     = domain.ChunkByRule
	triggerStopLoss = domain.ChunkByStopLoss
	triggerMaxHold  = domain.ChunkByMaxHold
)

// errRemainderSmall is that what is left of an order is below the venues'
// smallest order.
var errRemainderSmall = errors.New("what is left is below the venues' smallest order")

// workTag is carried by the context of a chunk, so that its orders are stored
// with the order and the chunk they belong to, and logged.
type workTag struct {
	order     domain.WorkOrder
	chunk     int
	decidedAt time.Time
	// exit is the decision on an exit, whose prices its close orders are logged
	// with: the rows of orders that close hold none.
	exit *execlog.Chunk
}

type workTagKey struct{}

// withWork is ctx for the orders of a chunk of o.
func withWork(ctx context.Context, o *domain.WorkOrder, chunk int, decidedAt time.Time) context.Context {
	return context.WithValue(ctx, workTagKey{}, workTag{order: *o, chunk: chunk, decidedAt: decidedAt})
}

// withExit adds to the context of an exit the decision it was made on.
func withExit(ctx context.Context, decided execlog.Chunk) context.Context {
	tag, ok := workOf(ctx)
	if !ok {
		return ctx
	}
	tag.exit = &decided
	return context.WithValue(ctx, workTagKey{}, tag)
}

func workOf(ctx context.Context) (workTag, bool) {
	tag, ok := ctx.Value(workTagKey{}).(workTag)
	return tag, ok
}

// clock is the time now, by the work orders' clock where there is one.
func (t *Trader) clock() time.Time {
	if t.work != nil {
		return t.work.now().UTC()
	}
	return time.Now().UTC()
}

// logWorkOrder records an order of a chunk as it is handed to the venue, and
// returns what records how it ended. Both do nothing for an order of no chunk.
func (t *Trader) logWorkOrder(ctx context.Context, rec *domain.ExchangeOrder, contracts, base decimal.Decimal,
	reduceOnly bool) (done func(error)) {
	tag, ok := workOf(ctx)
	if !ok {
		return func(error) {}
	}
	record := func(stage, outcome string, sentAt, doneAt *time.Time) {
		r := t.record(&tag.order, execlog.KindOrder)
		r.Chunk, r.Venue, r.ClientOrderID, r.PositionID = tag.chunk, rec.ExchangeID, rec.ClientOrderID, rec.PositionID
		order := execlog.Order{
			Stage: stage, Outcome: outcome, Leg: rec.Leg, Side: string(rec.Side), ReduceOnly: reduceOnly,
			Contracts: contracts, BaseQty: base, FilledBase: rec.FilledBaseQty,
			Expected: rec.PredictedPrice, Quoted: rec.QuotedPrice,
			DecidedAt: &tag.decidedAt, SentAt: sentAt, DoneAt: doneAt,
		}
		if d := tag.exit; d != nil && reduceOnly {
			// Coming out, the long leg sells at its bid and the short buys at its ask.
			leg, quoted := d.Long, d.Long.Bid
			if rec.Leg == "short" {
				leg, quoted = d.Short, d.Short.Ask
			}
			order.Expected, order.Quoted = leg.BookOut, quoted
		}
		if rec.AveragePrice.IsPositive() {
			order.Price = decimal.NewNullDecimal(rec.AveragePrice)
		}
		if stage == execlog.StageDone {
			order.Fee = decimal.NewNullDecimal(rec.FeeCost)
		}
		r.Order = &order
		t.executions.Write(r)
	}
	sent := t.clock()
	record(execlog.StageSent, "", &sent, nil)
	return func(err error) {
		outcome := execlog.OutcomeFilled
		switch {
		case err == nil:
		case unresolved(rec.Status):
			outcome = execlog.OutcomeUnknown
		default:
			outcome = execlog.OutcomeRejected
			if _, byGuard := orderguard.AsRefusal(err); byGuard {
				outcome = execlog.OutcomeNotSent
			}
		}
		ended := t.clock()
		record(execlog.StageDone, outcome, &sent, &ended)
	}
}

// chunkSize is the next chunk of a position when remaining is left, both in the
// unit of the position's size and as a quantity in base units. A remainder that
// would be too small to send by itself goes with it. A quantity is never
// rounded; a size in money is floored to a step of both venues, as an open's is.
func (t *Trader) chunkSize(ctx context.Context, p *domain.Position, remaining, chunk decimal.Decimal) (
	size, base decimal.Decimal, problem error) {
	if !p.LongContractSize.IsPositive() || !p.ShortContractSize.IsPositive() {
		longCS, shortCS, err := t.resolveLegContractSizes(ctx, p)
		if err != nil {
			return size, base, fmt.Errorf("resolve contract sizes: %w", err)
		}
		p.LongContractSize, p.ShortContractSize = longCS, shortCS
	}
	limits, err := t.loadOrderLimits(ctx, p, p.LongContractSize, p.ShortContractSize)
	if err != nil {
		return size, base, fmt.Errorf("load order limits: %w", err)
	}
	var price decimal.Decimal
	if p.SizeType == domain.SizeTypePrice {
		var sum, n decimal.Decimal
		for _, venue := range []string{p.LongExchangeID, p.ShortExchangeID} {
			if tk := t.limitTicker(ctx, venue, p.Symbol); tk != nil {
				if at := ordersize.PriceOf(tk); at.IsPositive() {
					sum, n = sum.Add(at), n.Add(decimal.NewFromInt(1))
				}
			}
		}
		if n.IsZero() {
			return size, base, fmt.Errorf("no price for %s, so a size in money cannot be converted", p.Symbol)
		}
		price = sum.Div(n)
	}
	quantity := func(of decimal.Decimal) decimal.Decimal {
		if p.SizeType == domain.SizeTypePrice {
			return ordersize.FloorToStep(of.Div(price), limits.step())
		}
		return of
	}
	// tooSmall reports whether an order of qty is under a venue's minimum, as
	// opposed to some other limit it breaks.
	tooSmall := func(qty decimal.Decimal) bool {
		if !qty.IsPositive() {
			return true
		}
		violations := ordersize.CheckPlan([]decimal.Decimal{qty},
			ordersize.NewLeg(limits.long, t.limitTicker(ctx, p.LongExchangeID, p.Symbol)),
			ordersize.NewLeg(limits.short, t.limitTicker(ctx, p.ShortExchangeID, p.Symbol)))
		if len(violations) == 0 {
			return false
		}
		for _, v := range violations {
			switch v.Code {
			case ordersize.CodeMinContracts, ordersize.CodeMinCost, ordersize.CodeMinNotional:
			default:
				return false
			}
		}
		return true
	}

	size = remaining
	if chunk.IsPositive() && chunk.LessThan(remaining) {
		size = chunk
		if tooSmall(quantity(remaining.Sub(chunk))) {
			size = remaining
		}
	}
	base = quantity(size)
	if size.Equal(remaining) && tooSmall(base) {
		return size, base, errRemainderSmall
	}
	if !base.IsPositive() {
		return size, base, errors.New("the chunk is less than one step of the venues")
	}
	if err := t.checkOrders(ctx, p, limits, base); err != nil {
		return size, base, err
	}
	return size, base, nil
}

// chunkLegs is the two orders of a chunk of base units, with their clients,
// before anything is sent. action is "open" or "close".
func (t *Trader) chunkLegs(ctx context.Context, p *domain.Position, action string, base decimal.Decimal) ([]*resizeLeg, error) {
	legs := []*resizeLeg{{name: "long"}, {name: "short"}}
	for _, l := range legs {
		var err error
		if l.exch, err = t.tradingExchangeForLeg(ctx, p, l.name); err != nil {
			return nil, fmt.Errorf("%s exchange: %w", l.name, err)
		}
		l.contracts = baseQtyToContracts(base, legContractSize(p, l.name))
		l.record = orderIntent(p, l.name, action, l.contracts)
		l.record.Unapplied = true
	}
	return legs, nil
}

// sendChunk stores both orders of a chunk and then sends them at once. ctx is
// for the records, sendCtx for the calls: with the guard's approval for an
// open. The orders that could not be stored together are not sent.
func (t *Trader) sendChunk(ctx, sendCtx context.Context, p *domain.Position, legs []*resizeLeg, base decimal.Decimal,
	increase bool) (sent bool) {
	for i, l := range legs {
		if err := t.storeOrder(ctx, &l.record); err != nil {
			t.logger.Error("work order: store a chunk's order, nothing was sent", "position_id", p.ID, "error", err)
			for _, stored := range legs[:i] {
				t.markOrder(ctx, &stored.record, orderFailed)
			}
			return false
		}
	}
	// One leg failing must not cancel the other's context.
	var g errgroup.Group
	for _, l := range legs {
		g.Go(func() error {
			send := t.placeAndPoll
			if !increase {
				send = t.closeAndPoll
			}
			l.filled, l.err = send(sendCtx, l.exch, p.Symbol, l.record.Side, l.contracts,
				base, l.record.ContractSize, &l.record)
			return nil
		})
	}
	_ = g.Wait()
	return true
}

// chunkOutcome is what a chunk was sent for.
type chunkOutcome struct {
	phase   domain.WorkPhase
	rule    int
	trigger string
	size    decimal.Decimal // of an entry, what it asked for, in the request's unit
}

// settleChunk counts what the orders of a chunk filled, cuts back a leg that
// filled more than the other, and writes the position and the order together.
// An order whose result is unknown ends the whole order: nothing more is sent on
// a position nobody can state.
func (t *Trader) settleChunk(ctx context.Context, o *domain.WorkOrder, p *domain.Position, legs []*resizeLeg,
	outcome chunkOutcome) {
	ctx = context.WithoutCancel(ctx)
	increase := outcome.phase == domain.WorkEntry
	var (
		fills   []legFill
		records []*domain.ExchangeOrder
		filled  [2]decimal.Decimal
		unknown bool
	)
	for i, l := range legs {
		records = append(records, &l.record)
		if unresolved(l.record.Status) {
			unknown = true
			continue
		}
		filled[i] = l.record.FilledBaseQty
		if l.record.FilledQty.IsPositive() {
			fills = append(fills, legFill{leg: l.name, increase: increase, order: &l.record, record: &l.record})
			if !increase {
				t.recordRealized(ctx, p, l.name, legEntryPrice(p, l.name), &l.record)
			}
		}
	}

	note := ""
	switch {
	case unknown:
		note = "an order's result is unknown: check the venues"
	case !filled[0].Equal(filled[1]):
		// Going in, the leg that filled more holds more; coming out, the one that
		// filled less does.
		larger := 0
		if filled[1].GreaterThan(filled[0]) {
			larger = 1
		}
		if !increase {
			larger = 1 - larger
		}
		record, sentUnknown, problem := t.cutBack(ctx, o, p, legs[larger], filled[0].Sub(filled[1]).Abs())
		unknown = sentUnknown
		note = fmt.Sprintf("the legs filled unequally: %s", problem)
		if record != nil {
			records = append(records, record)
			if record.FilledQty.IsPositive() {
				fills = append(fills, legFill{leg: legs[larger].name, order: record, record: record})
				entry := legEntryPrice(p, legs[larger].name)
				if increase && legs[larger].record.AveragePrice.IsPositive() {
					entry = legs[larger].record.AveragePrice
				}
				t.recordRealized(ctx, p, legs[larger].name, entry, record)
			}
		}
	}
	matched := decimal.Min(filled[0], filled[1])
	if !unknown && note == "" && matched.IsZero() {
		note = "neither leg filled"
		for _, l := range legs {
			if l.err != nil {
				t.logger.Warn("work order: a leg of a chunk did not fill", "work_order_id", o.ID, "leg", l.name, "error", l.err)
			}
		}
	}

	held, err := t.store.GetPosition(ctx, o.UserID, p.ID)
	if err != nil || held == nil {
		t.logger.Error("work order: read the position after a chunk, left for the next start",
			"work_order_id", o.ID, "error", err)
		return
	}
	asked, requested := held.RequestedBaseQty, held.RequestedSize
	for _, f := range fills {
		applyFill(held, f)
	}
	change := matched
	if !increase {
		change = change.Neg()
	}
	held.RequestedBaseQty = decimal.Max(decimal.Zero, asked.Add(change))
	switch {
	case held.SizeType == domain.SizeTypeQuantity:
		held.RequestedSize = decimal.Max(decimal.Zero, requested.Add(change))
	case increase && matched.IsPositive():
		held.RequestedSize = requested.Add(outcome.size)
	}
	if held.Status == domain.PositionStatusOpen || held.Status == domain.PositionStatusPartiallyOpen {
		held.Status = heldStatus(held)
	}
	if note == "" {
		held.ErrorMessage = ""
	} else {
		held.ErrorMessage = fmt.Sprintf("entry or exit order, chunk %d: %s", o.Chunks, note)
	}
	equalLegs := legBaseQty(held, "long").Equal(legBaseQty(held, "short"))

	var events []domain.DealEvent
	if matched.IsPositive() || len(fills) > 0 {
		action := domain.SizeActionIncrease
		if !increase {
			action = domain.SizeActionReduce
		}
		events = append(events, t.event(ctx, held, domain.EventSizeChanged,
			domain.SizeEvent{Action: action, BaseQty: matched}))
	}
	if unknown {
		sent := make([]sentOrder, 0, len(legs))
		for _, l := range legs {
			sent = append(sent, sentOrder{&l.record, l.err})
		}
		events = append(events, t.unknownOrders(ctx, held, sent...)...)
	}

	now := t.work.now().UTC()
	row, err := t.work.store.ApplyWorkFills(ctx, o.UserID, held, appliedOrders(fills, records), o.ID,
		t.settle(ctx, func(row *domain.WorkOrder) string {
			phase := row.Phase
			if increase {
				countEntry(row, held, outcome.rule, outcome.size, matched, matched,
					legs[0].record.AveragePrice, legs[1].record.AveragePrice, now)
			} else {
				countExit(row, matched, legs[0].record.AveragePrice, legs[1].record.AveragePrice)
			}
			// A close that was asked for meanwhile has already moved or ended it.
			if row.State != domain.WorkSending || phase != outcome.phase {
				return ""
			}
			switch {
			case unknown:
				if phase == domain.WorkEntry {
					row.EntryEndReason = domain.WorkUnknownOrder
				}
				endOrder(row, domain.WorkUnknownOrder)
				return domain.WorkUnknownOrder
			case note != "":
				if phase == domain.WorkEntry {
					endEntry(row, domain.WorkLegFailed, holdsContracts(held.Status) && equalLegs, now)
				} else {
					endOrder(row, domain.WorkLegFailed)
				}
				return domain.WorkLegFailed
			}
			row.State = domain.WorkWaiting
			if phase == domain.WorkEntry && entryComplete(row) {
				endEntry(row, domain.WorkComplete, true, now)
				return domain.WorkComplete
			}
			return ""
		}), events...)
	t.settled(ctx, o.ID, row, err)
	if t.redis != nil {
		t.redis.Publish(ctx, rediskey.UserPositionUpdates(held.UserID), held.ID)
	}
	t.noteSpreadPosition(held)
}

// cutBack reduces by qty the leg that holds more than the other after a chunk
// filled unequally. It returns the order it sent, whether its result is unknown,
// and what to say of it.
func (t *Trader) cutBack(ctx context.Context, o *domain.WorkOrder, p *domain.Position, l *resizeLeg,
	qty decimal.Decimal) (sent *domain.ExchangeOrder, unknown bool, note string) {
	limits, err := t.loadOrderLimits(ctx, p, p.LongContractSize, p.ShortContractSize)
	if err != nil {
		return nil, false, "the legs are unequal and the larger was not cut back: " + err.Error()
	}
	market := limits.long
	if l.name == "short" {
		market = limits.short
	}
	step := market.AmountStep.Mul(legContractSize(p, l.name))
	floored := ordersize.FloorToStep(qty, step)
	contracts := baseQtyToContracts(floored, legContractSize(p, l.name))
	if !contracts.IsPositive() {
		return nil, false, fmt.Sprintf("by less than a step of %s", l.exch.ID())
	}
	if err := t.guard.AllowReduce(ctx); err != nil {
		return nil, false, "the legs are unequal and the larger was not cut back: " + err.Error()
	}
	record := orderIntent(p, l.name, "close", contracts)
	record.Unapplied = true
	if err := t.storeOrder(ctx, &record); err != nil {
		return nil, false, "the legs are unequal and the larger was not cut back: " + err.Error()
	}
	if _, err := t.closeAndPoll(ctx, l.exch, p.Symbol, record.Side, contracts, floored, record.ContractSize,
		&record); err != nil {
		t.logger.Error("work order: cut back the larger leg", "work_order_id", o.ID, "leg", l.name, "error", err)
		return &record, unresolved(record.Status), "the legs are unequal and the larger was not cut back: check the venue"
	}
	return &record, false, fmt.Sprintf("the %s leg was cut back", l.name)
}
