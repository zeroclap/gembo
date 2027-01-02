package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/exchanges"
	asterex "github.com/zeroclap/gembo/internal/exchanges/aster"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	binanceex "github.com/zeroclap/gembo/internal/exchanges/binance"
	bybitex "github.com/zeroclap/gembo/internal/exchanges/bybit"
	hyperliquidex "github.com/zeroclap/gembo/internal/exchanges/hyperliquid"
	okxex "github.com/zeroclap/gembo/internal/exchanges/okx"
	whitebitex "github.com/zeroclap/gembo/internal/exchanges/whitebit"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// Who took a leg away.
const (
	byVenue = "venue" // it was gone without the probe closing it
	byProbe = "probe" // the probe closed it
)

// venue is what the probe uses of a private adapter.
type venue interface {
	FetchBalance(ctx context.Context) ([]base.Balance, error)
	FetchPositions(ctx context.Context) ([]base.ExchangePosition, error)
	FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error)
	SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error
	CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error)
	CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error)
	FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error)
	FetchOrder(ctx context.Context, orderID, symbol string) (*domain.ExchangeOrder, error)
}

type capturer interface{ take(phase string) []reply }

type publicVenue interface {
	Markets(ctx context.Context) ([]domain.Market, error)
	FetchOrderBook(ctx context.Context, symbol string, limit int) (base.OrderBook, error)
}

type timing struct {
	poll     time.Duration // between reads of a position
	progress time.Duration // between progress lines
	settle   time.Duration // after a close, before reading again
	fillPoll time.Duration // between reads of the trade list
	fillWait time.Duration // how long a closing trade is waited for
}

func defaultTiming() timing {
	return timing{
		poll: 3 * time.Second, progress: time.Minute, settle: 2 * time.Second,
		fillPoll: 5 * time.Second, fillWait: 90 * time.Second,
	}
}

type app struct {
	o      options
	in     *bufio.Reader
	out    io.Writer
	timing timing

	// Replaced by tests.
	public     func(id string) (publicVenue, error)
	private    func(domain.ExchangeCredential, *orderguard.Guard) (venue, capturer, error)
	startStack stackStarter
}

func (a *app) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(a.out, format+"\n", args...)
}

func publicAdapter(id string) (publicVenue, error) {
	logger := slog.New(slog.DiscardHandler)
	switch id {
	case "aster":
		return asterex.New(logger), nil
	case "bybit":
		return bybitex.New(logger), nil
	case "binance":
		return binanceex.New(logger), nil
	case "hyperliquid":
		return hyperliquidex.New(logger), nil
	case "okx":
		return okxex.New(logger), nil
	case "whitebit":
		return whitebitex.New(logger), nil
	}
	return nil, fmt.Errorf("unknown venue %q", id)
}

// privateAdapter builds the adapter the way Gembo's services do, behind guard,
// with a recorder on its requests.
func privateAdapter(cred domain.ExchangeCredential, guard *orderguard.Guard) (venue, capturer, error) {
	c, err := exchanges.NewPrivateExchangeFromCredential(slog.New(slog.DiscardHandler), cred, guard)
	if err != nil {
		return nil, nil, err
	}
	rec, err := install(c)
	if err != nil {
		return nil, nil, err
	}
	return c, rec, nil
}

func (a *app) dispatch(ctx context.Context, getenv func(string) string) error {
	if a.public == nil {
		a.public = publicAdapter
	}
	if a.private == nil {
		a.private = privateAdapter
	}
	if a.o.command == "plan" {
		return a.plan(ctx)
	}
	creds, err := credentials(a.o, getenv)
	if err != nil {
		return err
	}
	switch a.o.command {
	case "run":
		return a.run(ctx, creds)
	case "collect":
		return a.collectOnly(ctx, creds)
	case "close":
		return a.closeOnly(ctx, creds)
	case "gembo":
		return a.throughGembo(ctx, creds)
	}
	return fmt.Errorf("unknown command %q", a.o.command)
}

// ---- sizing -------------------------------------------------------------

type legPlan struct {
	legSpec
	Contracts    decimal.Decimal
	ContractSize decimal.Decimal
	Price        decimal.Decimal
	Notional     decimal.Decimal
}

func (p legPlan) baseQty() decimal.Decimal { return p.Contracts.Mul(p.ContractSize) }

func findMarket(markets []domain.Market, symbol string) (domain.Market, bool) {
	i := slices.IndexFunc(markets, func(m domain.Market) bool {
		return m.Symbol == symbol && m.MarketType == domain.MarketTypePerpetual
	})
	if i < 0 {
		return domain.Market{}, false
	}
	return markets[i], true
}

// sizeLeg is the smallest order the venue takes of a market at a price, with a
// tenth to spare over its cost floor so that a moving price does not undo it.
func sizeLeg(spec legSpec, m domain.Market, price decimal.Decimal) (legPlan, error) {
	p := legPlan{legSpec: spec, ContractSize: m.ContractSize, Price: price}
	if !m.AmountStep.IsPositive() || !m.ContractSize.IsPositive() || !price.IsPositive() {
		return p, fmt.Errorf("%s: %s states no amount step, contract size or price", spec.Venue, m.Symbol)
	}
	floor := decimal.Max(m.MinCost, m.MinNotional).Mul(decimal.RequireFromString("1.1"))
	want := decimal.Max(m.MinAmount, m.AmountStep, floor.Div(price.Mul(m.ContractSize)))
	p.Contracts = want.Div(m.AmountStep).Ceil().Mul(m.AmountStep)
	p.Notional = p.baseQty().Mul(price)
	if p.Notional.GreaterThan(decimal.NewFromInt(maxLegNotionalUSD)) {
		return p, fmt.Errorf("%s: the smallest order of %s is worth $%s, over the $%d limit: pick a cheaper -symbol",
			spec.Venue, m.Symbol, p.Notional.StringFixed(2), maxLegNotionalUSD)
	}
	return p, nil
}

func (a *app) market(ctx context.Context, venueID string) (domain.Market, decimal.Decimal, error) {
	pub, err := a.public(venueID)
	if err != nil {
		return domain.Market{}, decimal.Zero, err
	}
	markets, err := pub.Markets(ctx)
	if err != nil {
		return domain.Market{}, decimal.Zero, fmt.Errorf("%s: read the markets: %w", venueID, err)
	}
	m, ok := findMarket(markets, a.o.symbol)
	if !ok {
		return m, decimal.Zero, fmt.Errorf("%s has no perpetual %s", venueID, a.o.symbol)
	}
	book, err := pub.FetchOrderBook(ctx, a.o.symbol, 50)
	if err != nil {
		return m, decimal.Zero, fmt.Errorf("%s: read the price: %w", venueID, err)
	}
	if len(book.Bids) == 0 || len(book.Asks) == 0 {
		return m, decimal.Zero, fmt.Errorf("%s: the book of %s is empty", venueID, a.o.symbol)
	}
	return m, book.Bids[0].Price.Add(book.Asks[0].Price).Div(decimal.NewFromInt(2)), nil
}

func (a *app) planLeg(ctx context.Context, spec legSpec) (legPlan, error) {
	m, price, err := a.market(ctx, spec.Venue)
	if err != nil {
		return legPlan{}, err
	}
	return sizeLeg(spec, m, price)
}

func (a *app) describe(p legPlan) {
	margin := p.Notional.Div(decimal.NewFromInt(int64(a.o.leverage)))
	a.printf("  %-7s %-5s %s: %s contracts (%s base) at about %s, worth $%s, %s margin $%s at %dx",
		p.Venue, p.Side, a.o.symbol, p.Contracts, p.baseQty(), p.Price, p.Notional.StringFixed(2),
		marginModeOf(p.Venue), margin.StringFixed(3), a.o.leverage)
}

func (a *app) plan(ctx context.Context) error {
	var plans []legPlan
	for _, spec := range a.o.legs {
		p, err := a.planLeg(ctx, spec)
		if err != nil {
			return err
		}
		plans = append(plans, p)
	}
	for _, p := range plans {
		a.describe(p)
	}
	a.printf("A liquidation is less than %.1f%% from the entry (1/leverage, less the maintenance rate). Nothing was sent.",
		100/float64(a.o.leverage))
	return nil
}

func (a *app) confirm(what string) bool {
	a.printf("\n%s\nThis sends REAL orders with REAL money. Type send to go on:", what)
	line, _ := a.in.ReadString('\n')
	return strings.TrimSpace(line) == "send"
}

// ---- the account ---------------------------------------------------------

// checkAccount refuses an account that is not a throwaway one with nothing open:
// what bounds the loss if anything here is wrong is how little it holds.
func checkAccount(ctx context.Context, id string, v venue, maxWallet, margin decimal.Decimal) error {
	balances, err := v.FetchBalance(ctx)
	if err != nil {
		return fmt.Errorf("%s: read the balance (check the key, its permissions and its IP list): %w", id, err)
	}
	settle := e2eprivate.SettleCoin(id)
	free := decimal.Zero
	for _, b := range balances {
		if b.Currency == settle {
			free = b.Free
		}
	}
	if free.GreaterThan(maxWallet) {
		return fmt.Errorf("%s: the account has more than $%s of free %s: use a throwaway sub-account (or raise -max-wallet)", id, maxWallet, settle)
	}
	if free.LessThan(margin.Mul(decimal.NewFromInt(2))) {
		return fmt.Errorf("%s: not enough free %s in the derivatives wallet for $%s of margin and the fees", id, settle, margin.StringFixed(3))
	}
	positions, err := v.FetchPositions(ctx)
	if err != nil {
		return fmt.Errorf("%s: read the positions: %w", id, err)
	}
	if len(positions) > 0 {
		return fmt.Errorf("%s: the account already holds a position: close it, or use another account", id)
	}
	return nil
}

// ---- the guard -----------------------------------------------------------

// The probe has its own caps: Gembo's allow 2x, which is liquidated only by a
// move of half the price. Everything else is tighter than the ci profile, and
// every order still passes the guard.
type memState struct{}

// probeUser stands for whoever runs the probe, which has no users, so that it
// has no pause of theirs to read.
const probeUser = "liquidation-probe"

func (memState) TradingPause(context.Context, string) (*time.Time, error) { return nil, nil }

func (memState) KillSwitch(context.Context) (domain.KillSwitch, error) {
	return domain.KillSwitch{}, nil
}
func (memState) HaltByGuard(context.Context, string) error                { return nil }
func (memState) AddRealizedPnL(context.Context, domain.RealizedPnL) error { return nil }
func (memState) RealizedPnLSince(context.Context, time.Time) (decimal.Decimal, error) {
	return decimal.Zero, nil
}

// thisRun is the one position there is: the one this run is opening.
type thisRun string

func (r thisRun) ListPositions(context.Context, domain.PositionFilter) ([]domain.Position, error) {
	return []domain.Position{{ID: string(r), Status: domain.PositionStatusOpening}}, nil
}

type priceBook map[string]decimal.Decimal

func (b priceBook) GetTicker(_ context.Context, venueID, symbol string) (*domain.Ticker, error) {
	price, ok := b[venueID]
	if !ok {
		return nil, fmt.Errorf("no price for %s on %s", symbol, venueID)
	}
	return &domain.Ticker{ExchangeID: venueID, Symbol: symbol, Price: price}, nil
}

func newGuard(runID string, leverage int, prices priceBook) *orderguard.Guard {
	limit := decimal.NewFromInt(maxLegNotionalUSD)
	return orderguard.New(orderguard.Settings{
		Env:  config.EnvCI,
		Mode: orderguard.ModeLive,
		Caps: config.OrderCaps{
			MaxOrderNotional: limit, MaxLegNotional: limit, MaxVenueGrossNotional: limit,
			MaxDailyRealizedLoss: limit, MaxOpenPositions: 1, MaxLeverage: leverage,
		},
	}, memState{}, thisRun(runID), prices, orderguard.WithLogger(slog.New(slog.DiscardHandler)))
}

func openSide(s domain.PositionSide) domain.OrderSide {
	if s == domain.PositionSideShort {
		return domain.OrderSideSell
	}
	return domain.OrderSideBuy
}

func closeSide(s domain.PositionSide) domain.OrderSide {
	if s == domain.PositionSideShort {
		return domain.OrderSideBuy
	}
	return domain.OrderSideSell
}

// ---- run -------------------------------------------------------------------

type legState struct {
	plan legPlan
	v    venue
	rec  capturer

	sent, opened, gone bool
	misses             int
	last               *base.ExchangePosition
	openedAt, goneAt   time.Time
	closedBy           string
	openReplies        []reply
	goneReplies        []reply
}

func (a *app) run(ctx context.Context, creds map[string]domain.ExchangeCredential) error {
	runID := "liq-" + time.Now().UTC().Format("20060102-150405")
	prices := priceBook{}
	guard := newGuard(runID, a.o.leverage, prices)

	var legs []*legState
	for _, spec := range a.o.legs {
		plan, err := a.planLeg(ctx, spec)
		if err != nil {
			return err
		}
		v, rec, err := a.private(creds[spec.Venue], guard)
		if err != nil {
			return err
		}
		margin := plan.Notional.Div(decimal.NewFromInt(int64(a.o.leverage)))
		if err := checkAccount(ctx, spec.Venue, v, a.o.maxWallet, margin); err != nil {
			return err
		}
		prices[spec.Venue] = plan.Price
		legs = append(legs, &legState{plan: plan, v: v, rec: rec})
	}
	for _, leg := range legs {
		a.describe(leg.plan)
	}
	if !a.confirm("Each position stays open until the venue liquidates one of them, then the rest are closed.") {
		return errors.New("not confirmed; nothing was sent")
	}

	runErr := a.openLegs(ctx, guard, runID, legs)
	ended := "the open failed"
	if runErr == nil {
		ended = a.watch(ctx, legs)
		a.printf("watching ended: %s", ended)
	}

	// Whatever ended it, including Ctrl-C, the rest has to run.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	var reports []legReport
	for _, leg := range legs {
		if leg.gone {
			leg.closedBy = byVenue
			reports = append(reports, a.collect(cctx, leg))
		}
	}
	for _, leg := range legs {
		if leg.gone {
			continue
		}
		closed, err := a.closeLeg(cctx, leg.plan.Venue, leg.v, runID)
		if err != nil {
			runErr = errors.Join(runErr, err)
		}
		if !leg.sent {
			continue
		}
		leg.closedBy = byProbe
		if !closed && err == nil && leg.opened {
			// Nothing was left to close: the venue had taken it.
			leg.closedBy, leg.goneAt = byVenue, time.Now().UTC()
		}
		reports = append(reports, a.collect(cctx, leg))
	}
	if len(reports) > 0 {
		if err := a.write(runID, ended, reports, creds); err != nil {
			runErr = errors.Join(runErr, err)
		}
	}
	return runErr
}

func (a *app) openLegs(ctx context.Context, guard *orderguard.Guard, runID string, legs []*legState) error {
	req := orderguard.Request{
		UserID: probeUser, PositionID: runID, Symbol: a.o.symbol, Leverage: a.o.leverage, NewPosition: true, Margin: true,
	}
	for _, leg := range legs {
		p := leg.plan
		req.Legs = append(req.Legs, orderguard.Leg{
			Name: string(p.Side), Venue: p.Venue, Side: openSide(p.Side),
			ContractSize: p.ContractSize, Orders: []decimal.Decimal{p.Contracts},
		})
	}
	ctx, err := guard.Approve(orderguard.WithPath(ctx, orderguard.PathOperator), req)
	if err != nil {
		return fmt.Errorf("the order guard: %w", err)
	}
	// Every setting first: a venue that refuses one stops the run before any order.
	for _, leg := range legs {
		mode := marginModeOf(leg.plan.Venue)
		if err := leg.v.SetMarginMode(ctx, a.o.symbol, mode, a.o.leverage); err != nil {
			return fmt.Errorf("%s: set %s %dx: %w", leg.plan.Venue, mode, a.o.leverage, err)
		}
	}
	for _, leg := range legs {
		p := leg.plan
		leg.sent, leg.openedAt = true, time.Now().UTC()
		if _, err := leg.v.CreateMarketOrder(ctx, a.o.symbol, openSide(p.Side), p.Contracts.InexactFloat64(),
			clientorder.ID(runID, string(p.Side), "open", 1)); err != nil {
			return fmt.Errorf("%s: open: %w", p.Venue, err)
		}
		if err := a.verify(ctx, leg); err != nil {
			return fmt.Errorf("%s: %w", p.Venue, err)
		}
		leg.opened = true
		a.printf("%s %s open: entry %s, liquidation %s (%s%% away)", p.Venue, p.Side,
			leg.last.EntryPrice, leg.last.LiquidationPrice, distance(leg.last.EntryPrice, leg.last.LiquidationPrice))
	}
	return nil
}

func distance(from, to decimal.Decimal) string {
	if !from.IsPositive() {
		return "?"
	}
	return to.Sub(from).Abs().Div(from).Mul(decimal.NewFromInt(100)).StringFixed(2)
}

// marginModeOf is the margin mode a venue's position is opened in. WhiteBIT has
// cross margin only (issue #337): there the collateral the account holds is what
// stands behind the position, so the liquidation price is near the entry only
// while the account holds little more than the margin.
func marginModeOf(venue string) string {
	if venue == "whitebit" {
		return "cross"
	}
	return "isolated"
}

// verify reads the position back and checks that it is what was asked for: a
// liquidation price near the entry is what shows that the margin is isolated and
// small, on every venue. The margin mode a position states is not looked at: a
// Bybit unified account keeps the mode on the account, not on its positions.
func (a *app) verify(ctx context.Context, leg *legState) error {
	var pos *base.ExchangePosition
	var err error
	for range 10 {
		leg.rec.take("")
		if pos, err = leg.v.FetchPosition(ctx, a.o.symbol); err == nil && pos != nil {
			break
		}
		if !sleep(ctx, a.timing.poll) {
			return ctx.Err()
		}
	}
	if pos == nil {
		return errors.Join(errors.New("no position is listed after the order"), err)
	}
	leg.last, leg.openReplies = pos, leg.rec.take("open")
	return checkPosition(pos, leg.plan.Side, a.o.leverage)
}

func checkPosition(pos *base.ExchangePosition, side domain.PositionSide, leverage int) error {
	switch {
	case pos.Side != side:
		return fmt.Errorf("the position is %s, not %s", pos.Side, side)
	case !pos.EntryPrice.IsPositive() || !pos.LiquidationPrice.IsPositive():
		return errors.New("the venue states no entry or liquidation price, so isolated margin cannot be checked")
	}
	away := pos.LiquidationPrice.Sub(pos.EntryPrice).Abs().Div(pos.EntryPrice)
	if most := decimal.NewFromInt(2).Div(decimal.NewFromInt(int64(leverage))); away.GreaterThan(most) {
		return fmt.Errorf("liquidation is %s%% from the entry: the position is not isolated, margin was added, the leverage is not %dx, or a cross-margin account holds more than the position needs",
			distance(pos.EntryPrice, pos.LiquidationPrice), leverage)
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// watch reads the positions until one is gone, and says why it stopped. A read
// that fails says nothing, and one empty read is read again.
func (a *app) watch(ctx context.Context, legs []*legState) string {
	start := time.Now()
	var said time.Time
	for {
		for _, leg := range legs {
			leg.rec.take("")
			pos, err := leg.v.FetchPosition(ctx, a.o.symbol)
			switch {
			case err != nil:
				if ctx.Err() == nil {
					a.printf("%s: cannot read the position: %v", leg.plan.Venue, err)
				}
			case pos == nil:
				leg.goneReplies = leg.rec.take("gone")
				if leg.misses++; leg.misses >= 2 {
					leg.gone, leg.goneAt = true, time.Now().UTC()
					a.printf("%s %s: the position is gone", leg.plan.Venue, leg.plan.Side)
				}
			default:
				leg.misses, leg.last, leg.openReplies = 0, pos, leg.rec.take("open")
			}
		}
		switch {
		case slices.ContainsFunc(legs, func(l *legState) bool { return l.gone }):
			return "a position is gone"
		case ctx.Err() != nil:
			return "interrupted"
		case time.Since(start) > a.o.maxWait:
			return "nothing was liquidated within -max-wait"
		}
		if time.Since(said) >= a.timing.progress {
			said = time.Now()
			for _, leg := range legs {
				a.printf("%s %s: price %s, liquidation %s (%s%% away); waiting %s, Ctrl-C closes everything",
					leg.plan.Venue, leg.plan.Side, leg.last.MarkPrice, leg.last.LiquidationPrice,
					distance(leg.last.MarkPrice, leg.last.LiquidationPrice), time.Since(start).Round(time.Second))
			}
		}
		sleep(ctx, a.timing.poll)
	}
}

// closeLeg closes what a venue holds of the symbol, reduce-only, and reports
// whether it closed anything.
func (a *app) closeLeg(ctx context.Context, id string, v venue, runID string) (closed bool, err error) {
	ctx = orderguard.WithPath(ctx, orderguard.PathOperator)
	var lastErr error
	for step := 1; step <= 4; step++ {
		pos, err := v.FetchPosition(ctx, a.o.symbol)
		switch {
		case err != nil:
			lastErr = err
		case pos == nil:
			return closed, nil
		case step < 4:
			_, err := v.CloseMarketOrder(ctx, a.o.symbol, closeSide(pos.Side), pos.Contracts.InexactFloat64(),
				clientorder.ID(runID, string(pos.Side), "close", step))
			switch {
			case err == nil:
				closed = true
				a.printf("%s: closed the %s leg", id, pos.Side)
			case !errors.Is(err, base.ErrPositionAlreadyClosed):
				lastErr = err
			}
		}
		sleep(ctx, a.timing.settle)
	}
	return closed, errors.Join(fmt.Errorf("NOT FLAT: %s may still hold %s on %s: close it in the venue's app", id, a.o.symbol, id), lastErr)
}

// ---- collect -----------------------------------------------------------------

type legReport struct {
	Venue    string              `json:"venue"`
	Side     domain.PositionSide `json:"side"`
	Symbol   string              `json:"symbol"`
	Leverage int                 `json:"leverage,omitempty"`
	ClosedBy string              `json:"closed_by,omitempty"`
	OpenedAt time.Time           `json:"opened_at,omitzero"`
	GoneAt   time.Time           `json:"gone_at,omitzero"`
	// Position is the last read that listed it.
	Position *base.ExchangePosition `json:"position,omitempty"`
	// Trades is what Gembo's own reading gives, forced marks included.
	Trades  []base.Trade `json:"gembo_trades"`
	Errors  []string     `json:"errors,omitempty"`
	Verdict string       `json:"verdict"`
	Replies []reply      `json:"replies"`
}

// collect reads the trades of a leg the way Gembo does, and the venue's orders
// behind the closing ones, keeping every reply.
func (a *app) collect(ctx context.Context, leg *legState) legReport {
	r := legReport{
		Venue: leg.plan.Venue, Side: leg.plan.Side, Symbol: a.o.symbol, Leverage: a.o.leverage,
		ClosedBy: leg.closedBy, OpenedAt: leg.openedAt, GoneAt: leg.goneAt, Position: leg.last,
	}
	r.Replies = append(append(r.Replies, leg.openReplies...), leg.goneReplies...)
	since := leg.openedAt.Add(-time.Minute)

	a.printf("%s: reading the trades", r.Venue)
	leg.rec.take("")
	var trades []base.Trade
	var err error
	for deadline := time.Now().Add(a.timing.fillWait); ; {
		trades, err = leg.v.FetchTrades(ctx, base.TradeQuery{Symbol: a.o.symbol, Since: since})
		done := err == nil && slices.ContainsFunc(trades, func(t base.Trade) bool { return t.Side == closeSide(r.Side) })
		if done || time.Now().After(deadline) || !sleep(ctx, a.timing.fillPoll) {
			break
		}
	}
	if err != nil {
		r.Errors = append(r.Errors, "read the trades: "+err.Error())
	}
	r.Replies = append(r.Replies, leg.rec.take("trades")...)

	var orders []string
	for _, t := range trades {
		t.Raw = nil // the replies hold it, redacted
		r.Trades = append(r.Trades, t)
		if t.Side == closeSide(r.Side) && !slices.Contains(orders, t.OrderID) {
			orders = append(orders, t.OrderID)
		}
	}
	for _, id := range orders {
		if _, err := leg.v.FetchOrder(ctx, id, a.o.symbol); err != nil {
			r.Errors = append(r.Errors, "read order "+id+": "+err.Error())
		}
	}
	r.Replies = append(r.Replies, leg.rec.take("orders")...)
	r.Verdict = verdict(r.ClosedBy, r.Side, r.Trades)
	return r
}

// verdict says whether Gembo's reading of the trades matches what happened.
func verdict(closedBy string, side domain.PositionSide, trades []base.Trade) string {
	var closing int
	var marks []string
	for _, t := range trades {
		if t.Forced != "" && t.Side != closeSide(side) {
			return fmt.Sprintf("WRONG: the opening trade %s is marked %s", t.ID, t.Forced)
		}
		if t.Side != closeSide(side) {
			continue
		}
		closing++
		if t.Forced != "" && !slices.Contains(marks, string(t.Forced)) {
			marks = append(marks, string(t.Forced))
		}
	}
	marked := strings.Join(marks, " and ")
	switch {
	case closing == 0:
		return "NO CLOSING TRADE was read"
	case closedBy == byVenue && marked == "":
		return "NOT MARKED: the venue took the leg and Gembo would take it for a close by hand"
	case closedBy == byVenue:
		return "OK: the venue's close is marked " + marked
	case (closedBy == byProbe || closedBy == byGembo) && marked != "":
		return "WRONG: a close by " + closedBy + " is marked " + marked
	case closedBy == byProbe || closedBy == byGembo:
		return "OK: the close by " + closedBy + " is not marked"
	case marked != "":
		return "closing trades marked " + marked
	}
	return "no closing trade is marked"
}

// write saves one file per venue and a summary. Nothing is written that holds a
// key.
func (a *app) write(runID, ended string, reports []legReport, creds map[string]domain.ExchangeCredential, notes ...string) error {
	dir := filepath.Join(a.o.outDir, runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	summary := fmt.Sprintf("run %s, %s: %s\n", runID, a.o.symbol, ended)
	for _, r := range reports {
		if err := writeJSON(filepath.Join(dir, r.Venue+".json"), r, creds); err != nil {
			return err
		}
		summary += fmt.Sprintf("%s %s (closed by %s): %s\n", r.Venue, r.Side, cmpOr(r.ClosedBy, "unknown"), r.Verdict)
		for _, e := range r.Errors {
			summary += "  error: " + e + "\n"
		}
	}
	for _, n := range notes {
		summary += n + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.txt"), []byte(summary), 0o644); err != nil {
		return fmt.Errorf("write results: %w", err)
	}
	a.printf("\n%s\nresults: %s", summary, dir)
	return nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func writeJSON(path string, v any, creds map[string]domain.ExchangeCredential) error {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := noSecrets(body, creds); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := os.WriteFile(path, append(body, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}

func noSecrets(body []byte, creds map[string]domain.ExchangeCredential) error {
	for _, c := range creds {
		for _, s := range []string{c.APIKey, c.APISecret, c.Passphrase} {
			if s != "" && bytes.Contains(body, []byte(s)) {
				return errors.New("it would hold a key; not written")
			}
		}
	}
	return nil
}

// ---- collect and close on their own ----------------------------------------

// collectOnly reads what already happened, for a liquidation of a position made
// by hand, or a run that could not finish. It sends nothing: the adapters have
// no order guard.
func (a *app) collectOnly(ctx context.Context, creds map[string]domain.ExchangeCredential) error {
	runID := "collect-" + time.Now().UTC().Format("20060102-150405")
	var reports []legReport
	for _, spec := range a.o.legs {
		v, rec, err := a.private(creds[spec.Venue], nil)
		if err != nil {
			return err
		}
		a.timing.fillWait = 0
		reports = append(reports, a.collect(ctx, &legState{
			plan: legPlan{legSpec: spec}, v: v, rec: rec,
			openedAt: time.Now().UTC().Add(-a.o.since + time.Minute),
		}))
	}
	return a.write(runID, "read only", reports, creds)
}

func (a *app) closeOnly(ctx context.Context, creds map[string]domain.ExchangeCredential) error {
	runID := "close-" + time.Now().UTC().Format("20060102-150405")
	var all error
	for _, spec := range a.o.legs {
		v, _, err := a.private(creds[spec.Venue], orderguard.NewCloseOnly(config.EnvCI))
		if err != nil {
			return err
		}
		closed, err := a.closeLeg(ctx, spec.Venue, v, runID)
		all = errors.Join(all, err)
		if !closed && err == nil {
			a.printf("%s: nothing to close", spec.Venue)
		}
	}
	return all
}
