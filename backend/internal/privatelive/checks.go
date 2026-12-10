// Package privatelive makes every private call of a venue's adapter on its CI
// test account, with one real order, and leaves the account flat (issue #73).
// See README.md.
//
// It is run by the tests with the build tag private_integration in the Bybit,
// Binance and OKX packages, and by nothing else.
package privatelive

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/accountflat"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

const (
	// leverage and marginMode are what the one position is held at. Isolated,
	// because margin can only be added to an isolated position.
	leverage   = 2
	marginMode = "isolated"
	// marginAdd is the margin added to the position, in USDT. It returns to the
	// wallet when the position closes.
	marginAdd = 0.5
	// cleanupTime is what the closing of a leftover has, however the checks ended.
	cleanupTime = 3 * time.Minute
)

// minFreeUSDT is what the derivatives wallet needs for a run to start (owner
// decision of 2026-12-05). It is compared, never printed.
var minFreeUSDT = decimal.NewFromInt(10)

// ErrNotRun marks a check that could not be made because an earlier one failed.
// It is not a pass.
var ErrNotRun = errors.New("not run: a check it depends on failed")

// Market is the contract the checks trade and the size of their one order.
type Market struct {
	Symbol       string
	Contracts    decimal.Decimal
	ContractSize decimal.Decimal
}

// Account is a venue's test account as the checks use it.
type Account struct {
	// Client is the adapter behind a live order guard.
	Client base.PrivateExchange
	// Approve asks the guard for what is about to open exposure on m: setting
	// the leverage, and one order for each of orders, which may be none.
	Approve func(ctx context.Context, m Market, orders ...decimal.Decimal) (context.Context, error)
	// FundingHistory is one read of what the adapter's funding history stream
	// polls.
	FundingHistory func(ctx context.Context) ([]base.FundingHistoryEntry, error)
	// Pick chooses the market to trade.
	Pick func(ctx context.Context) (Market, error)
	// Settings reads the margin mode and leverage a position is held at, for a
	// venue whose position does not state both. Nil reads them off the position.
	Settings func(ctx context.Context, p base.ExchangePosition) (mode string, leverage decimal.Decimal, err error)
}

// Timing is how long a venue is given for what it does not show at once.
type Timing struct {
	Poll         time.Duration // between two reads
	Venue        time.Duration // for an order, a position or a trade to show
	StreamWarmup time.Duration // for the position stream to subscribe before the order
	Stream       time.Duration // for the stream to report the position
	Ledger       time.Duration // for the ledger rows of the fills
	Settle       accountflat.Options
}

// DefaultTiming is used against the venues.
func DefaultTiming() Timing {
	return Timing{
		Poll:         2 * time.Second,
		Venue:        30 * time.Second,
		StreamWarmup: 10 * time.Second,
		Stream:       30 * time.Second,
		Ledger:       4 * time.Minute,
	}
}

// Step runs one named check and records its outcome: nil is a pass, ErrNotRun a
// check that was not made, anything else a failure.
type Step func(name string, check func() error)

// Run makes the checks in order. It sends nothing to an account that is short of
// money or not flat. Once it has sent anything, it ends by closing whatever the
// account holds and checking that it holds nothing.
func Run(ctx context.Context, a Account, tm Timing, step Step) {
	r := &run{ctx: orderguard.WithPath(ctx, orderguard.PathOperator), a: a, tm: tm, step: step}
	r.checks()
}

type run struct {
	ctx  context.Context
	a    Account
	tm   Timing
	step Step
}

// check makes one check, unless what it needs did not pass, and reports whether
// it passed.
func (r *run) check(name string, needs bool, fn func() error) bool {
	passed := false
	r.step(name, func() error {
		if !needs {
			return ErrNotRun
		}
		err := fn()
		passed = err == nil
		return err
	})
	return passed
}

// eventually repeats try until it succeeds or within has passed.
func (r *run) eventually(within time.Duration, try func() error) error {
	deadline := time.Now().Add(within)
	for {
		err := try()
		if err == nil {
			return nil
		}
		if !time.Now().Before(deadline) || r.ctx.Err() != nil {
			return fmt.Errorf("after %s: %w", within, err)
		}
		r.pause(r.tm.Poll)
	}
}

func (r *run) pause(d time.Duration) {
	select {
	case <-r.ctx.Done():
	case <-time.After(d):
	}
}

func (r *run) checks() {
	c := r.a.Client

	funded := r.check("FetchBalance", true, func() error {
		balances, err := c.FetchBalance(r.ctx)
		if err != nil {
			return err
		}
		return checkBalance(balances)
	})
	flat := r.check("FetchPositions_flat_at_start", true, func() error {
		open, err := c.FetchPositions(r.ctx)
		if err != nil {
			return err
		}
		if len(open) != 0 {
			return fmt.Errorf("the account holds %d positions that this run did not open; nothing was sent or closed", len(open))
		}
		return nil
	})
	if !funded || !flat {
		return
	}

	var m Market
	if !r.check("select_market", true, func() (err error) {
		m, err = r.a.Pick(r.ctx)
		return err
	}) {
		return
	}

	r.check("FetchPosition_none_open", true, func() error {
		p, err := c.FetchPosition(r.ctx, m.Symbol)
		if err != nil {
			return err
		}
		if p != nil {
			return errors.New("a position was returned for a flat account")
		}
		return nil
	})
	start := time.Now().UTC()
	runID := "private-integration-" + c.ID() + "-" + strconv.FormatInt(start.UnixNano(), 10)
	r.check("FetchOrderByClientID_unknown", true, func() error {
		_, err := c.FetchOrderByClientID(r.ctx, clientorder.ID(runID, "long", "open", 99), m.Symbol)
		if errors.Is(err, base.ErrOrderNotFound) {
			return nil
		}
		return fmt.Errorf("want ErrOrderNotFound for an order that was never sent, got %w", orElse(err, "no error"))
	})

	// From here the run changes the account, and whatever happens it ends flat.
	defer r.endFlat()
	r.trade(m, runID, start)

	r.check("FetchFundingHistory", true, func() error {
		rows, err := r.a.FundingHistory(r.ctx)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Timestamp.IsZero() || row.Currency == "" {
				return errors.New("a funding payment has no time or no currency")
			}
		}
		return nil
	})
}

// trade opens one position of the smallest size, reads it every way the adapter
// can, closes it, and reads what the venue recorded.
func (r *run) trade(m Market, runID string, start time.Time) {
	c := r.a.Client
	contracts := m.Contracts.InexactFloat64()

	var openCtx context.Context
	approved := r.check("order_guard_approves", true, func() (err error) {
		openCtx, err = r.a.Approve(r.ctx, m, m.Contracts)
		return err
	})
	r.check("SetMarginMode", approved, func() error {
		return c.SetMarginMode(openCtx, m.Symbol, marginMode, leverage)
	})
	r.check("SetMarginMode_already_set", approved, func() error {
		again, err := r.a.Approve(r.ctx, m)
		if err != nil {
			return err
		}
		return c.SetMarginMode(again, m.Symbol, marginMode, leverage)
	})

	// Subscribed before the order, so that the order is a change the stream has
	// to report.
	watchCtx, stopWatching := context.WithCancel(r.ctx)
	defer stopWatching()
	var stream *watched
	var watchErr error
	if approved {
		stream, watchErr = watch(watchCtx, c, m)
		r.pause(r.tm.StreamWarmup)
	}

	openID := clientorder.ID(runID, "long", "open", 1)
	var opened *domain.ExchangeOrder
	sent := r.check("CreateOrder_market", approved, func() error {
		o, err := c.CreateMarketOrder(openCtx, m.Symbol, domain.OrderSideBuy, contracts, openID)
		if err != nil {
			return err
		}
		if o.ExchangeOrderID == "" {
			return errors.New("the reply holds no order ID")
		}
		opened = o
		return nil
	})

	r.check("FetchOrder_by_id", sent, func() error {
		return r.eventually(r.tm.Venue, func() error {
			o, err := c.FetchOrder(r.ctx, opened.ExchangeOrderID, m.Symbol)
			if err != nil {
				return err
			}
			return checkFilled(o, opened.ExchangeOrderID, openID, m)
		})
	})
	r.check("FetchOrderByClientID", sent, func() error {
		return r.eventually(r.tm.Venue, func() error {
			o, err := c.FetchOrderByClientID(r.ctx, openID, m.Symbol)
			if err != nil {
				return err
			}
			return checkFilled(o, opened.ExchangeOrderID, openID, m)
		})
	})

	var position *base.ExchangePosition
	held := r.check("FetchPosition_open", sent, func() error {
		return r.eventually(r.tm.Venue, func() error {
			p, err := c.FetchPosition(r.ctx, m.Symbol)
			if err != nil {
				return err
			}
			if p == nil {
				return errors.New("no position yet")
			}
			position = p
			return checkPosition(*p, m)
		})
	})
	r.check("SetMarginMode_in_force", held, func() error {
		mode, lev := position.MarginMode, position.Leverage
		if r.a.Settings != nil {
			var err error
			if mode, lev, err = r.a.Settings(r.ctx, *position); err != nil {
				return err
			}
		}
		if mode != marginMode || !lev.Equal(decimal.NewFromInt(leverage)) {
			return fmt.Errorf("the position is %q at leverage %s, want %q at %d", mode, lev, marginMode, leverage)
		}
		return nil
	})
	r.check("FetchPositions_open", held, func() error {
		open, err := c.FetchPositions(r.ctx)
		if err != nil {
			return err
		}
		if len(open) != 1 {
			return fmt.Errorf("%d positions listed, want the one that is open", len(open))
		}
		return checkPosition(open[0], m)
	})
	r.check("TransferIsolatedMargin_add", held, func() error {
		return c.TransferIsolatedMargin(r.ctx, m.Symbol, domain.PositionSideLong, marginAdd)
	})
	// After the margin, which is a second change for the stream to report: of
	// updates that arrive together, as those of an order filled in parts do, CCXT
	// delivers only the first, which shows part of the position. The REST read
	// beside the stream is what makes that up (internal/pkg/positionfeed).
	r.check("WatchPositions", sent, func() error {
		if watchErr != nil {
			return watchErr
		}
		select {
		case <-stream.seen:
			return nil
		case <-time.After(r.tm.Stream):
			return fmt.Errorf("the stream did not report the position within %s: %w", r.tm.Stream, stream.last())
		case <-r.ctx.Done():
			return r.ctx.Err()
		}
	})

	closeID := clientorder.ID(runID, "long", "close", 1)
	var closing *domain.ExchangeOrder
	closed := r.check("CloseOrder_reduce_only", sent, func() error {
		o, err := c.CloseMarketOrder(r.ctx, m.Symbol, domain.OrderSideSell, contracts, closeID)
		if err != nil {
			return err
		}
		if o.ExchangeOrderID == "" {
			return errors.New("the reply holds no order ID")
		}
		closing = o
		return r.eventually(r.tm.Venue, func() error {
			p, err := c.FetchPosition(r.ctx, m.Symbol)
			if err != nil {
				return err
			}
			if p != nil {
				return errors.New("the position is still open")
			}
			return nil
		})
	})
	r.check("CloseOrder_nothing_to_close", closed, func() error {
		_, err := c.CloseMarketOrder(r.ctx, m.Symbol, domain.OrderSideSell, contracts,
			clientorder.ID(runID, "long", "close", 2))
		if errors.Is(err, base.ErrPositionAlreadyClosed) {
			return nil
		}
		return fmt.Errorf("want ErrPositionAlreadyClosed, got %w", orElse(err, "no error"))
	})
	r.check("FetchTrades", closed, func() error {
		for _, o := range []struct {
			id   string
			side domain.OrderSide
		}{{opened.ExchangeOrderID, domain.OrderSideBuy}, {closing.ExchangeOrderID, domain.OrderSideSell}} {
			if err := r.eventually(r.tm.Venue, func() error {
				trades, err := c.FetchTrades(r.ctx, base.TradeQuery{
					Symbol: m.Symbol, OrderID: o.id, Since: start.Add(-time.Minute),
				})
				if err != nil {
					return err
				}
				return checkTrades(trades, o.id, o.side, m)
			}); err != nil {
				return fmt.Errorf("trades of the %s order: %w", o.side, err)
			}
		}
		return nil
	})
	r.check("FetchLedger", closed, func() error {
		return r.eventually(r.tm.Ledger, func() error {
			page, err := c.FetchLedger(r.ctx, base.LedgerQuery{Since: start.Add(-time.Minute)})
			if err != nil {
				return err
			}
			return checkLedger(page.Entries, m)
		})
	})
}

// endFlat closes whatever the account still holds, with time of its own, and
// fails if it is not shown to hold nothing.
func (r *run) endFlat() {
	r.check("flat_at_end", true, func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), cleanupTime)
		defer cancel()
		res := accountflat.Flatten(ctx, r.a.Client, r.tm.Settle)
		switch {
		case !res.Flat():
			return fmt.Errorf("NOT FLAT: run private-flatten (%d found, %d left): %w",
				res.Found, res.Left, orElse(errors.Join(res.ReadErr, res.CloseErr), "still open"))
		case res.Found > 0:
			return fmt.Errorf("the checks left %d positions open; they have been closed", res.Found)
		}
		return nil
	})
}

// watched is what the position stream has said about the market.
type watched struct {
	seen chan struct{} // closed once it reports the position

	mu    sync.Mutex
	wrong error // why its latest report of the market was not the position
}

// last says what the stream reported instead of the position.
func (w *watched) last() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.wrong == nil {
		return errors.New("it reported nothing for the market")
	}
	return fmt.Errorf("its latest report of the market: %w", w.wrong)
}

// watch subscribes to the position stream.
func watch(ctx context.Context, c base.PrivateExchange, m Market) (*watched, error) {
	updates, err := c.Positions(ctx)
	if err != nil {
		return nil, err
	}
	w := &watched{seen: make(chan struct{})}
	go func() {
		found := false
		// Read to the end, so that the adapter is never left blocked on a send.
		for positions := range updates {
			for _, p := range positions {
				if found || p.Symbol != m.Symbol {
					continue
				}
				if err := checkPosition(p, m); err != nil {
					w.mu.Lock()
					w.wrong = err
					w.mu.Unlock()
					continue
				}
				found = true
				close(w.seen)
			}
		}
	}()
	return w, nil
}

func orElse(err error, text string) error {
	if err != nil {
		return err
	}
	return errors.New(text)
}

// checkBalance never says what the balance is.
func checkBalance(balances []base.Balance) error {
	for _, b := range balances {
		if b.Currency != "USDT" {
			continue
		}
		if b.Free.IsNegative() || b.Total.LessThan(b.Free) {
			return errors.New("the USDT balance does not add up: free is negative or above the total")
		}
		if b.Free.LessThan(minFreeUSDT) {
			return fmt.Errorf("less than %s USDT is free in the derivatives wallet", minFreeUSDT)
		}
		return nil
	}
	return errors.New("the account has no USDT balance listed")
}

func checkFilled(o *domain.ExchangeOrder, id, clientID string, m Market) error {
	switch {
	case o.ExchangeOrderID != id:
		return errors.New("another order was returned")
	case o.ClientOrderID != clientID:
		return fmt.Errorf("client order ID %q, want %q", o.ClientOrderID, clientID)
	case o.Symbol != m.Symbol:
		return fmt.Errorf("symbol %q, want %q", o.Symbol, m.Symbol)
	case o.Side != domain.OrderSideBuy:
		return fmt.Errorf("side %q, want %q", o.Side, domain.OrderSideBuy)
	case !o.FilledQty.Equal(m.Contracts):
		return fmt.Errorf("filled %s contracts (status %q), want %s", o.FilledQty, o.Status, m.Contracts)
	case !o.AveragePrice.IsPositive():
		return errors.New("a filled order has no average price")
	}
	return nil
}

func checkPosition(p base.ExchangePosition, m Market) error {
	switch {
	case p.Symbol != m.Symbol:
		return fmt.Errorf("symbol %q, want %q", p.Symbol, m.Symbol)
	case p.Side != domain.PositionSideLong:
		return fmt.Errorf("side %q, want %q", p.Side, domain.PositionSideLong)
	case !p.Contracts.Equal(m.Contracts):
		return fmt.Errorf("%s contracts, want %s", p.Contracts, m.Contracts)
	case !p.EntryPrice.IsPositive():
		return errors.New("an open position has no entry price")
	}
	return nil
}

func checkTrades(trades []base.Trade, orderID string, side domain.OrderSide, m Market) error {
	total := decimal.Zero
	for _, t := range trades {
		switch {
		case t.OrderID != orderID:
			return errors.New("a trade of another order was returned")
		case t.Symbol != m.Symbol:
			return fmt.Errorf("symbol %q, want %q", t.Symbol, m.Symbol)
		case t.Side != side:
			return fmt.Errorf("side %q, want %q", t.Side, side)
		case !t.Price.IsPositive() || t.Timestamp.IsZero():
			return errors.New("a trade has no price or no time")
		case !t.FeeCost.IsPositive() || t.FeeCurrency == "":
			return fmt.Errorf("a taker trade with fee %s %q, want a positive fee", t.FeeCost, t.FeeCurrency)
		}
		total = total.Add(t.Amount)
	}
	if !total.Equal(m.Contracts) {
		return fmt.Errorf("the trades add up to %s contracts, want %s", total, m.Contracts)
	}
	return nil
}

// checkLedger wants the fee of the open and of the close, each taken from the
// balance.
func checkLedger(entries []base.LedgerEntry, m Market) error {
	fees := 0
	for _, e := range entries {
		if e.Symbol != m.Symbol || e.Fee.IsZero() {
			continue
		}
		switch {
		case !e.Fee.IsNegative():
			return fmt.Errorf("a %q row has a taker fee of %s, want a negative one", e.Type, e.Fee)
		case e.Key == "" || e.Currency == "" || e.Timestamp.IsZero():
			return fmt.Errorf("a %q row has no key, currency or time", e.Type)
		}
		fees++
	}
	if fees < 2 {
		return fmt.Errorf("%d fee rows for the market, want one for the open and one for the close", fees)
	}
	return nil
}
