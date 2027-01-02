package orderguard

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/guardusage"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
)

// Positions is where the guard reads what Gembo holds open.
type Positions = guardusage.Positions

// Prices is where the guard reads what a venue's contract is worth.
type Prices = guardusage.Prices

// State is what the guard keeps across restarts.
type State interface {
	KillSwitch(ctx context.Context) (domain.KillSwitch, error)
	// HaltByGuard halts for the guard's own reason; detail is what it found.
	HaltByGuard(ctx context.Context, detail string) error
	AddRealizedPnL(ctx context.Context, r domain.RealizedPnL) error
	RealizedPnLSince(ctx context.Context, since time.Time) (decimal.Decimal, error)
	// TradingPause is when the user paused their own trading, nil when they have
	// not (issue #398).
	TradingPause(ctx context.Context, userID string) (*time.Time, error)
}

// Guard decides what may be sent. A nil Guard allows nothing.
type Guard struct {
	settings    Settings
	state       State
	positions   Positions
	prices      Prices
	maxPriceAge time.Duration
	// topUps says what automatic top-ups sent; without it none is approved.
	topUps TopUpSpend
	now    func() time.Time
	logger *slog.Logger
}

// Option is a functional option for New.
type Option func(*Guard)

// WithMaxPriceAge refuses an order whose venue's ticker is older than this, or
// does not say when the venue quoted it. Zero accepts any age.
func WithMaxPriceAge(d time.Duration) Option {
	return func(g *Guard) { g.maxPriceAge = d }
}

// WithClock replaces time.Now.
func WithClock(now func() time.Time) Option {
	return func(g *Guard) { g.now = now }
}

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option {
	return func(g *Guard) { g.logger = l }
}

// New returns a Guard enforcing settings.
func New(settings Settings, state State, positions Positions, prices Prices, opts ...Option) *Guard {
	g := &Guard{
		settings:  settings,
		state:     state,
		positions: positions,
		prices:    prices,
		now:       time.Now,
		logger:    slog.Default(),
	}
	for _, o := range opts {
		o(g)
	}
	return g
}

// NewCloseOnly returns a Guard in live mode that lets a reduce-only close
// through and nothing that opens or increases exposure. It has no state to check
// the kill switch or the caps against, so Approve always refuses, and it needs
// no database. It is for the commands that flatten an account with nothing but
// the venue's own keys (internal/accountflat, issue #74): a caller names
// PathOperator, because someone asked for it.
func NewCloseOnly(env config.Env) *Guard {
	return &Guard{settings: Settings{Env: env, Mode: ModeLive}, now: time.Now, logger: slog.Default()}
}

// Leg is what a request sends to one venue.
type Leg struct {
	Name         string // "long" or "short": which side of the position this is
	Venue        string
	Side         domain.OrderSide
	ContractSize decimal.Decimal
	Orders       []decimal.Decimal // contracts; each is sent as one market order
}

// Request is everything that goes out together to open or increase a position.
type Request struct {
	UserID      string // whose request it is: their pause refuses it (issue #398)
	PositionID  string // an opening, open or partially open position
	Symbol      string
	Leverage    int  // the leverage the legs are held at
	NewPosition bool // it opens a position, so it counts against their number
	Margin      bool // it also sets the margin mode and leverage on each venue
	Legs        []Leg
}

func (req Request) describe() string {
	var parts []string
	for _, leg := range req.Legs {
		amounts := make([]string, len(leg.Orders))
		for i, o := range leg.Orders {
			amounts[i] = o.String()
		}
		parts = append(parts, fmt.Sprintf("%s %s contracts of %s on %s",
			leg.Side, strings.Join(amounts, "+"), req.Symbol, leg.Venue))
	}
	return fmt.Sprintf("%s at leverage %d", strings.Join(parts, " and "), req.Leverage)
}

// switches checks what applies to every call: the mode being off, and the paths
// ctx comes from.
func (g *Guard) switches(ctx context.Context) error {
	if g == nil {
		return refuse(RuleReadOnly, "this process only reads: it has no order guard")
	}
	if g.settings.Mode != ModeLive && g.settings.Mode != ModeDryRun {
		return refuse(RuleModeOff, "the order guard mode is off")
	}
	paths := pathsFrom(ctx)
	if len(paths) == 0 {
		return refuse(RulePathUnknown, "the call does not say what sends it")
	}
	for _, p := range paths {
		if !g.settings.enabled(p) {
			return refuse(RulePathOff, "the automatic path %s is switched off", p)
		}
	}
	return nil
}

// AllowReduce reports whether a reduce-only close, or an addition of margin, may
// be sent. The kill switch, a user's pause and the caps do not apply to either.
// Call it before the first leg of a pair, so that neither is sent when it
// refuses.
func (g *Guard) AllowReduce(ctx context.Context) error {
	return g.sendable(ctx)
}

// Mode is what the guard does with what it approves, off without a guard.
func (g *Guard) Mode() Mode {
	if g == nil {
		return ModeOff
	}
	return g.settings.Mode
}

// sendable is whether any call at all may leave: the switches, in live mode.
func (g *Guard) sendable(ctx context.Context) error {
	if err := g.switches(ctx); err != nil {
		return err
	}
	if g.settings.Mode == ModeDryRun {
		return refuse(RuleDryRun, "nothing was sent")
	}
	return nil
}

// Precheck says why Approve would refuse to open a position that is not stored
// yet, and returns nil when it would not (issue #216). It asks what Approve asks,
// with the new position holding nothing, so that what has to wait for the guard
// can wait without making a position. It approves nothing and reserves nothing:
// Approve still has to be asked once the position is stored, and may answer
// otherwise by then. req.PositionID is not looked at.
func (g *Guard) Precheck(ctx context.Context, req Request) error {
	if err := g.switches(ctx); err != nil {
		return err
	}
	req.PositionID, req.NewPosition = "", true
	if err := g.check(ctx, req, &domain.Position{}); err != nil {
		return err
	}
	if g.settings.Mode == ModeDryRun {
		return refuse(RuleDryRun, "nothing was sent; would %s", req.describe())
	}
	return nil
}

// Approve checks every call of the request, and approves all of them or none.
// The returned context carries the approval: pass it to the Client methods that
// send them. A refusal names the rule and the numbers.
func (g *Guard) Approve(ctx context.Context, req Request) (context.Context, error) {
	if err := g.switches(ctx); err != nil {
		return ctx, err
	}
	if err := g.check(ctx, req, nil); err != nil {
		return ctx, err
	}
	if g.settings.Mode == ModeDryRun {
		return ctx, refuse(RuleDryRun, "nothing was sent; would %s", req.describe())
	}

	p := &permit{guard: g}
	for _, leg := range req.Legs {
		for _, contracts := range leg.Orders {
			p.orders = append(p.orders, approvedOrder{
				venue: leg.Venue, symbol: req.Symbol, side: leg.Side, amount: contracts.InexactFloat64(),
			})
		}
		if req.Margin {
			p.margins = append(p.margins, approvedMargin{venue: leg.Venue, symbol: req.Symbol, leverage: req.Leverage})
		}
	}
	return context.WithValue(ctx, permitKey{}, p), nil
}

// check applies the kill switch, the user's pause and the caps. unstored stands
// for the position of a request whose position is not stored yet; it is nil for
// one that is, which is then looked up.
//
// A refusal is read by the user whose request it is: it goes on their position,
// their deal and their inbox. The caps are counted over all users, so a refusal
// never quotes what is counted, and the figures go to the log, which the
// operator reads (issue #398).
func (g *Guard) check(ctx context.Context, req Request, unstored *domain.Position) error {
	if g.state == nil || g.positions == nil || g.prices == nil {
		return refuse(RuleStateUnavailable, "this guard has no state to check the kill switch and the caps against: it only allows a close")
	}
	ks, err := g.state.KillSwitch(ctx)
	if err != nil {
		return refuse(RuleStateUnavailable, "cannot read the kill switch: %v", err)
	}
	if ks.Halted {
		// The halt is what refuses. A pause of the user's own is named beside it,
		// since it still holds once the halt ends; one that cannot be read is left
		// out, as the request is refused either way.
		own := ""
		if req.UserID != "" {
			if paused, err := g.state.TradingPause(ctx, req.UserID); err == nil && paused != nil {
				own = " (your own trading is paused too)"
			}
		}
		return refuse(RuleKillSwitch, "the platform is halted since %s: %s%s",
			ks.Since.UTC().Format(time.RFC3339), ks.Reason, own)
	}
	if req.UserID == "" {
		return refuse(RuleStateUnavailable, "the request does not say whose it is, so a pause of theirs cannot be checked")
	}
	paused, err := g.state.TradingPause(ctx, req.UserID)
	if err != nil {
		return refuse(RuleStateUnavailable, "cannot read whether the user paused their trading: %v", err)
	}
	if paused != nil {
		return refuse(RuleTradingPaused, "you paused your own trading at %s", paused.UTC().Format(time.RFC3339))
	}

	caps := g.settings.Caps
	if missing := MissingCaps(caps); len(missing) > 0 {
		return refuse(RuleCapNotSet, "no value in the %q profile for %v", g.settings.Env, missing)
	}

	pnl, err := g.state.RealizedPnLSince(ctx, guardusage.StartOfDay(g.now()))
	if err != nil {
		return refuse(RuleStateUnavailable, "cannot read today's realized P&L: %v", err)
	}
	if loss := pnl.Neg(); loss.GreaterThanOrEqual(caps.MaxDailyRealizedLoss) {
		g.logPlatformCap(RuleDailyLoss, "realized_loss", loss, "cap", caps.MaxDailyRealizedLoss)
		return refuse(RuleDailyLoss, "the platform's daily loss cap of %s is reached", caps.MaxDailyRealizedLoss)
	}

	if req.Leverage <= 0 || req.Leverage > caps.MaxLeverage {
		return refuse(RuleLeverage, "leverage %d, the cap is %d", req.Leverage, caps.MaxLeverage)
	}

	active, err := guardusage.Active(ctx, g.positions)
	if err != nil {
		return refuse(RuleStateUnavailable, "cannot list the open positions: %v", err)
	}
	self := unstored
	others := make([]domain.Position, 0, len(active))
	for i := range active {
		if unstored == nil && active[i].ID == req.PositionID {
			self = &active[i]
			continue
		}
		others = append(others, active[i])
	}
	if self == nil {
		return refuse(RuleStateUnavailable, "position %q is not opening or open", req.PositionID)
	}
	if req.NewPosition && len(others)+1 > caps.MaxOpenPositions {
		g.logPlatformCap(RuleOpenPositions, "open_positions", len(others), "cap", caps.MaxOpenPositions)
		return refuse(RuleOpenPositions, "the platform holds as many positions as its cap of %d allows", caps.MaxOpenPositions)
	}

	// What each venue would hold afterwards: the other positions, plus what this
	// one holds, plus what the request sends.
	gross, unpriced := guardusage.Exposure(ctx, g.prices, others)
	held := guardusage.Held(self)
	prices := make(map[string]decimal.Decimal)
	for _, leg := range req.Legs {
		price, err := g.orderPrice(ctx, leg.Venue, req.Symbol)
		if err != nil {
			return err
		}
		prices[leg.Venue] = price
	}
	for _, leg := range held {
		if price, ok := prices[leg.Venue]; ok {
			gross[leg.Venue] = gross[leg.Venue].Add(leg.BaseQty.Mul(price))
		}
	}

	for _, leg := range req.Legs {
		if !leg.ContractSize.IsPositive() {
			return refuse(RuleNoPrice, "no contract size for %s on %s, so the order has no notional", req.Symbol, leg.Venue)
		}
		price := prices[leg.Venue]
		planned := decimal.Zero
		for _, contracts := range leg.Orders {
			notional := contracts.Mul(leg.ContractSize).Mul(price)
			if !notional.IsPositive() {
				return refuse(RuleNoPrice, "order of %s contracts on %s has no notional", contracts, leg.Venue)
			}
			if notional.GreaterThan(caps.MaxOrderNotional) {
				return refuse(RuleOrderNotional, "order on %s is %s (%s contracts x %s x %s), the cap is %s",
					leg.Venue, notional, contracts, leg.ContractSize, price, caps.MaxOrderNotional)
			}
			planned = planned.Add(notional)
		}

		current := held[leg.Name].BaseQty.Mul(price)
		if total := current.Add(planned); total.GreaterThan(caps.MaxLegNotional) {
			return refuse(RuleLegNotional, "%s leg on %s would be %s (%s held, %s added), the cap is %s",
				leg.Name, leg.Venue, total, current, planned, caps.MaxLegNotional)
		}

		if symbols := unpriced[leg.Venue]; len(symbols) > 0 {
			g.logPlatformCap(RuleNoPrice, "venue", leg.Venue, "unpriced", symbols)
			return refuse(RuleNoPrice, "exposure already open on %s cannot be valued, so its cap cannot be checked", leg.Venue)
		}
		gross[leg.Venue] = gross[leg.Venue].Add(planned)
		if gross[leg.Venue].GreaterThan(caps.MaxVenueGrossNotional) {
			g.logPlatformCap(RuleVenueGross, "venue", leg.Venue, "would_hold", gross[leg.Venue], "cap", caps.MaxVenueGrossNotional)
			return refuse(RuleVenueGross, "this order would take what the platform holds on %s over its cap of %s",
				leg.Venue, caps.MaxVenueGrossNotional)
		}
	}
	return nil
}

// logPlatformCap records what a refusal by a figure over all users was judged
// on, which the refusal itself does not say.
func (g *Guard) logPlatformCap(rule Rule, args ...any) {
	g.logger.Warn("order guard: refused on a figure over all users", append([]any{"rule", rule}, args...)...)
}

// orderPrice is the price a new order on a venue is valued at.
func (g *Guard) orderPrice(ctx context.Context, venue, symbol string) (decimal.Decimal, error) {
	t, err := g.prices.GetTicker(ctx, venue, symbol)
	if err != nil {
		return decimal.Zero, refuse(RuleNoPrice, "cannot read the ticker of %s on %s: %v", symbol, venue, err)
	}
	price := ordersize.PriceOf(t)
	if !price.IsPositive() {
		return decimal.Zero, refuse(RuleNoPrice, "no price for %s on %s", symbol, venue)
	}
	if g.maxPriceAge > 0 {
		if t.SourceTime.IsZero() {
			return decimal.Zero, refuse(RuleNoPrice, "the ticker of %s on %s does not say when it was quoted", symbol, venue)
		}
		if age := g.now().Sub(t.SourceTime); age > g.maxPriceAge {
			return decimal.Zero, refuse(RuleNoPrice, "the ticker of %s on %s is %s old, the limit is %s",
				symbol, venue, age.Round(time.Second), g.maxPriceAge)
		}
	}
	return price, nil
}

// RecordRealized counts the price P&L of a reduce-only fill, and sets the kill
// switch when the day's realized loss reaches its cap.
func (g *Guard) RecordRealized(ctx context.Context, r domain.RealizedPnL) error {
	if g == nil || g.state == nil {
		return nil
	}
	if r.At.IsZero() {
		r.At = g.now().UTC()
	}
	if err := g.state.AddRealizedPnL(ctx, r); err != nil {
		return fmt.Errorf("record realized pnl: %w", err)
	}
	limit := g.settings.Caps.MaxDailyRealizedLoss
	if !limit.IsPositive() {
		return nil
	}
	pnl, err := g.state.RealizedPnLSince(ctx, guardusage.StartOfDay(r.At))
	if err != nil {
		return fmt.Errorf("read realized pnl: %w", err)
	}
	loss := pnl.Neg()
	if loss.LessThan(limit) {
		return nil
	}
	ks, err := g.state.KillSwitch(ctx)
	if err != nil {
		return fmt.Errorf("read kill switch: %w", err)
	}
	if ks.Halted {
		return nil
	}
	reason := fmt.Sprintf("%s: realized loss today is %s, the cap is %s", RuleDailyLoss, loss, limit)
	g.logger.Error("order guard: kill switch set", "reason", reason)
	if err := g.state.HaltByGuard(ctx, reason); err != nil {
		return fmt.Errorf("set kill switch: %w", err)
	}
	return nil
}

type permitKey struct{}

type approvedOrder struct {
	venue, symbol string
	side          domain.OrderSide
	amount        float64
}

type approvedMargin struct {
	venue, symbol string
	leverage      int
}

// permit is what one Approve allows, each call once.
type permit struct {
	guard *Guard

	mu      sync.Mutex
	orders  []approvedOrder
	margins []approvedMargin
	topUps  []approvedTopUp
}

func (g *Guard) takeOrder(ctx context.Context, venue, symbol string, side domain.OrderSide, amount float64) error {
	p, _ := ctx.Value(permitKey{}).(*permit)
	if p != nil && p.guard == g && amount > 0 {
		p.mu.Lock()
		defer p.mu.Unlock()
		for i, o := range p.orders {
			if o.venue == venue && o.symbol == symbol && o.side == side && amount <= o.amount {
				p.orders = append(p.orders[:i], p.orders[i+1:]...)
				return nil
			}
		}
	}
	return refuse(RuleNotApproved, "no approval for a %s order of %g contracts of %s on %s", side, amount, symbol, venue)
}

func (g *Guard) takeMargin(ctx context.Context, venue, symbol string, leverage int) error {
	p, _ := ctx.Value(permitKey{}).(*permit)
	if p != nil && p.guard == g {
		p.mu.Lock()
		defer p.mu.Unlock()
		for i, m := range p.margins {
			if m.venue == venue && m.symbol == symbol && m.leverage == leverage {
				p.margins = append(p.margins[:i], p.margins[i+1:]...)
				return nil
			}
		}
	}
	return refuse(RuleNotApproved, "no approval to set leverage %d for %s on %s", leverage, symbol, venue)
}
