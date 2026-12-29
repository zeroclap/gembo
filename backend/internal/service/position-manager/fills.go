package positionmanager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// This file records the venue trades behind each position and stores the P&L
// computed from them (issue #69). It only reads from the venues, through clients
// of its own that can send nothing, so a slow trade list holds up no order.
//
// A position is looked at shortly after it changes, again while its P&L is
// incomplete, and by a periodic sweep that covers changes this process missed.

const (
	// fillSyncDelay is how long after a change a position is looked at: a venue
	// lists a trade a moment after the order fills.
	fillSyncDelay = 2 * time.Second
	// fillSweepInterval is how often positions with unfinished P&L are retried.
	fillSweepInterval = 5 * time.Minute
	// fillSweepWindow is how long after a position last changed the sweep still
	// asks for its trades. Binance and Bybit answer for seven days at a time.
	fillSweepWindow = 7 * 24 * time.Hour
	// tradeLookback is how far back the venue-side closes of a leg are searched,
	// just under what one request covers.
	tradeLookback = fillSweepWindow - time.Hour
	// orderClockSkew allows for a venue clock behind ours.
	orderClockSkew = time.Minute
	// feePriceMaxAge is how far from a fill a ticker may be and still price the
	// currency its fee was charged in.
	feePriceMaxAge = 10 * time.Minute
)

// fillRetryDelays are the waits between looks at a position whose P&L is still
// incomplete. After the last, the sweep takes over.
var fillRetryDelays = []time.Duration{5 * time.Second, 15 * time.Second, time.Minute}

type fillJob struct {
	due     time.Time
	attempt int
}

// runFillSync keeps fills and P&L up to date until ctx is cancelled.
func (t *Trader) runFillSync(ctx context.Context) error {
	pubsub := t.redis.PSubscribe(ctx, rediskey.UserPositionUpdatesPattern())
	defer func() { _ = pubsub.Close() }()
	ch := pubsub.Channel()

	jobs := map[domain.PositionRef]fillJob{}
	sweep := func() {
		refs, err := t.pnl.PositionsNeedingPnL(ctx, time.Now().Add(-fillSweepWindow))
		if err != nil {
			t.logger.Warn("fill sync: list positions", "error", err)
			return
		}
		for _, ref := range refs {
			if _, queued := jobs[ref]; !queued {
				// One look: the next sweep is the retry.
				jobs[ref] = fillJob{due: time.Now(), attempt: len(fillRetryDelays)}
			}
		}
	}
	sweep()

	sweepTick := time.NewTicker(fillSweepInterval)
	defer sweepTick.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			ref := domain.PositionRef{UserID: rediskey.UserIDFromChannel(msg.Channel), PositionID: msg.Payload}
			if ref.UserID != "" && ref.PositionID != "" {
				jobs[ref] = fillJob{due: time.Now().Add(fillSyncDelay)}
			}
		case <-sweepTick.C:
			sweep()
		case now := <-tick.C:
			t.checkSuspects(ctx, now)
			for ref, job := range jobs {
				if now.Before(job.due) || ctx.Err() != nil {
					continue
				}
				delete(jobs, ref)
				report, err := t.syncPnL(ctx, ref)
				if err != nil {
					t.logger.Warn("fill sync", "position_id", ref.PositionID, "error", err)
				}
				if (err != nil || (report != nil && !report.Complete)) && job.attempt < len(fillRetryDelays) {
					jobs[ref] = fillJob{due: time.Now().Add(fillRetryDelays[job.attempt]), attempt: job.attempt + 1}
				}
			}
		}
	}
}

// syncPnL records the trades a position still lacks and stores its P&L. The P&L
// is stored even when a venue could not be asked: it then says what it misses.
// The report is nil for a position that has none to compute.
func (t *Trader) syncPnL(ctx context.Context, ref domain.PositionRef) (*domain.PositionPnL, error) {
	p, err := t.store.GetPosition(ctx, ref.UserID, ref.PositionID)
	if err != nil {
		return nil, fmt.Errorf("get position: %w", err)
	}
	if p == nil {
		return nil, nil
	}
	orders, err := t.store.ListOrdersByPosition(ctx, p.UserID, p.ID)
	if err != nil {
		return nil, fmt.Errorf("list orders: %w", err)
	}
	if !pnl.Sent(orders) {
		return nil, nil
	}
	fills, err := t.pnl.ListFills(ctx, p.UserID, p.ID)
	if err != nil {
		return nil, fmt.Errorf("list fills: %w", err)
	}

	var failed []error
	var found []domain.Fill
	for _, o := range orders {
		if !pnl.Missing(o, fills).IsPositive() {
			continue
		}
		got, err := t.orderFills(ctx, p, o)
		if err != nil {
			failed = append(failed, fmt.Errorf("%s %s order %s: %w", o.Leg, o.Action, o.ExchangeOrderID, err))
		}
		found = append(found, got...)
	}
	// Fills read before keep what they hold, and gain a fee price they lacked.
	for _, f := range fills {
		if needsFeePrice(p.Symbol, f) {
			if t.priceFee(ctx, &f); f.FeePrice.IsPositive() {
				found = append(found, f)
			}
		}
	}
	if fills, err = t.saveFills(ctx, p, found); err != nil {
		return nil, errors.Join(append(failed, err)...)
	}

	// A size change leaves the position "open" while it runs, and its fills would
	// look like contracts that left the venue. Once none holds the position, it is
	// read again, so that it is as new as the fills.
	if _, resizing := t.held.Load(p.ID); !resizing {
		fresh, err := t.store.GetPosition(ctx, ref.UserID, ref.PositionID)
		if err != nil {
			return nil, errors.Join(append(failed, fmt.Errorf("get position: %w", err))...)
		}
		if fresh == nil {
			return nil, nil
		}
		if p = fresh; pnl.Settled(p.Status) {
			closes, err := t.venueCloses(ctx, p, orders, fills)
			if err != nil {
				failed = append(failed, err)
			}
			if len(closes) > 0 {
				if fills, err = t.saveFills(ctx, p, closes); err != nil {
					return nil, errors.Join(append(failed, err)...)
				}
				// No order of Gembo's took these: the venue may have (issue #221).
				for _, f := range closes {
					gone := p.Status == domain.PositionStatusClosed || p.Status == domain.PositionStatusFailed ||
						!legContracts(p, f.Leg).IsPositive()
					t.suspectLeg(p, f.Leg, settledLeft, gone)
				}
			}
		}
	}

	funding, err := t.store.ListFundingPayments(ctx, p.UserID, p.ID)
	if err != nil {
		return nil, errors.Join(append(failed, fmt.Errorf("list funding payments: %w", err))...)
	}
	offer, err := t.pnl.PositionOffer(ctx, p.UserID, p.ID)
	if err != nil {
		return nil, errors.Join(append(failed, fmt.Errorf("read offer: %w", err))...)
	}
	report := pnl.Compute(pnl.Input{Position: p, Offer: offer, Orders: orders, Fills: fills, Funding: funding, Now: time.Now()})
	if err := t.pnl.SavePositionPnL(ctx, p.UserID, &report); err != nil {
		return nil, errors.Join(append(failed, fmt.Errorf("save pnl: %w", err))...)
	}
	return &report, errors.Join(failed...)
}

// saveFills stores the fills and returns all the position then has.
func (t *Trader) saveFills(ctx context.Context, p *domain.Position, found []domain.Fill) ([]domain.Fill, error) {
	for i := range found {
		if err := t.pnl.SaveFill(ctx, &found[i]); err != nil {
			return nil, fmt.Errorf("save fill: %w", err)
		}
	}
	fills, err := t.pnl.ListFills(ctx, p.UserID, p.ID)
	if err != nil {
		return nil, fmt.Errorf("list fills: %w", err)
	}
	return fills, nil
}

// orderFills asks the venue for one order's trades.
func (t *Trader) orderFills(ctx context.Context, p *domain.Position, o domain.ExchangeOrder) ([]domain.Fill, error) {
	exch, err := t.readingExchangeForLeg(ctx, p, o.Leg)
	if err != nil {
		return nil, err
	}
	q := base.TradeQuery{Symbol: o.Symbol, OrderID: o.ExchangeOrderID}
	if !o.CreatedAt.IsZero() {
		q.Since = o.CreatedAt.Add(-orderClockSkew)
	}
	trades, err := exch.FetchTrades(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Fill, 0, len(trades))
	for _, tr := range trades {
		if tr.OrderID != o.ExchangeOrderID {
			continue
		}
		f := fillOf(p, o.Leg, o.Action, tr)
		f.OrderID = o.ID
		if o.ContractSize.IsPositive() {
			f.ContractSize = o.ContractSize
		}
		t.priceFee(ctx, &f)
		out = append(out, f)
	}
	return out, nil
}

// venueCloses looks for the trades behind contracts that left a leg without an
// order of Gembo's: closed by hand, by a stop at the venue, or before Gembo's
// own close reached it. Only closing trades made before the position closed that
// no position holds yet are taken, and no more of them than the leg is short of.
//
// A venue keeps one position per symbol, so a trade made there for another
// reason cannot be told apart from one that closed this leg.
func (t *Trader) venueCloses(
	ctx context.Context,
	p *domain.Position,
	orders []domain.ExchangeOrder,
	fills []domain.Fill,
) ([]domain.Fill, error) {
	var out []domain.Fill
	var failed []error
	for _, leg := range []string{"long", "short"} {
		short := pnl.Unaccounted(p, fills, leg)
		if !short.IsPositive() || awaitingFills(orders, fills, leg) {
			continue // the trades of Gembo's own order may be among them
		}
		since := firstOpening(fills, leg)
		if since.IsZero() {
			continue
		}
		if earliest := time.Now().Add(-tradeLookback); since.Before(earliest) {
			since = earliest
		}
		exchangeID := p.LongExchangeID
		closing := domain.OrderSideSell
		if leg == "short" {
			exchangeID, closing = p.ShortExchangeID, domain.OrderSideBuy
		}

		exch, err := t.readingExchangeForLeg(ctx, p, leg)
		if err != nil {
			failed = append(failed, fmt.Errorf("%s leg: %w", leg, err))
			continue
		}
		trades, err := exch.FetchTrades(ctx, base.TradeQuery{Symbol: p.Symbol, Since: since})
		if err != nil {
			failed = append(failed, fmt.Errorf("%s leg: %w", leg, err))
			continue
		}
		orderIDs, tradeIDs, err := t.pnl.ClaimedTrades(ctx, p.UserID, exchangeID, p.Symbol)
		if err != nil {
			failed = append(failed, fmt.Errorf("%s leg: %w", leg, err))
			continue
		}
		for _, tr := range trades {
			if !short.IsPositive() {
				break
			}
			if tr.Side != closing || tr.Timestamp.Before(since) || tradeIDs[tr.ID] || orderIDs[tr.OrderID] ||
				(p.ClosedAt != nil && tr.Timestamp.After(p.ClosedAt.Add(orderClockSkew))) {
				continue
			}
			f := fillOf(p, leg, "close", tr)
			if f.Qty.GreaterThan(short) {
				// Part of a larger trade: the same part of its fee.
				f.FeeCost = f.FeeCost.Mul(short).Div(f.Qty)
				f.Qty = short
			}
			short = short.Sub(f.Qty)
			t.priceFee(ctx, &f)
			out = append(out, f)
		}
	}
	return out, errors.Join(failed...)
}

func awaitingFills(orders []domain.ExchangeOrder, fills []domain.Fill, leg string) bool {
	for _, o := range orders {
		if o.Leg == leg && pnl.Missing(o, fills).IsPositive() {
			return true
		}
	}
	return false
}

func firstOpening(fills []domain.Fill, leg string) time.Time {
	var first time.Time
	for _, f := range fills {
		if f.Leg == leg && f.Action == "open" && (first.IsZero() || f.FilledAt.Before(first)) {
			first = f.FilledAt
		}
	}
	return first
}

// fillOf is a venue trade as a fill of one leg of a position.
func fillOf(p *domain.Position, leg, action string, tr base.Trade) domain.Fill {
	exchangeID, contractSize := p.LongExchangeID, p.LongContractSize
	if leg == "short" {
		exchangeID, contractSize = p.ShortExchangeID, p.ShortContractSize
	}
	if !contractSize.IsPositive() {
		contractSize = decimal.NewFromInt(1)
	}
	return domain.Fill{
		UserID:          p.UserID,
		PositionID:      p.ID,
		ExchangeID:      exchangeID,
		ExchangeOrderID: tr.OrderID,
		TradeID:         tr.ID,
		Symbol:          p.Symbol,
		Side:            tr.Side,
		Leg:             leg,
		Action:          action,
		Price:           tr.Price,
		Qty:             tr.Amount,
		ContractSize:    contractSize,
		FeeCost:         tr.FeeCost,
		FeeCurrency:     tr.FeeCurrency,
		Liquidity:       tr.Liquidity,
		FilledAt:        tr.Timestamp,
		Raw:             tr.Raw,
	}
}

func needsFeePrice(symbol string, f domain.Fill) bool {
	return !f.FeeCost.IsZero() && !f.FeePrice.IsPositive() &&
		f.FeeCurrency != "" && f.FeeCurrency != pnl.SettleCurrency(f.ExchangeID, symbol)
}

// priceFee records what the fee's currency was worth in the settle currency,
// from the same venue's market for it, when the ticker held is from around the
// time of the fill. A fee left unpriced is named in the position's P&L.
func (t *Trader) priceFee(ctx context.Context, f *domain.Fill) {
	if t.marketStore == nil || !needsFeePrice(f.Symbol, *f) {
		return
	}
	settle := pnl.SettleCurrency(f.ExchangeID, f.Symbol)
	market := f.FeeCurrency + "/" + settle + ":" + settle
	ticker, err := t.marketStore.GetTicker(ctx, f.ExchangeID, market)
	if err != nil {
		t.logger.Warn("fill sync: fee price", "exchange", f.ExchangeID, "symbol", market, "error", err)
		return
	}
	if ticker == nil || !ticker.Price.IsPositive() {
		return
	}
	at := ticker.ReceivedAt
	if at.IsZero() {
		at = ticker.UpdatedAt
	}
	if at.IsZero() || at.Sub(f.FilledAt).Abs() > feePriceMaxAge {
		return
	}
	f.FeePrice = ticker.Price
	f.FeePriceSource = fmt.Sprintf("%s %s last price at %s", f.ExchangeID, market, at.UTC().Format(time.RFC3339))
}
