package positionmanager

// The risk watcher tells a user when a leg of a position of theirs is close to
// liquidation, or how close it is can no longer be said (issue #360, phase 2 of
// #348). Every riskCheckInterval it judges each leg of the open and partly open
// positions as the API judges it for "positions list" (marginrisk), asks
// internal/pkg/riskwatch whether that is news, and raises what is in the user's
// inbox, together with what it remembers of the leg.
//
// It only warns. It reads positions, quotes and the user's levels, and writes
// what it told; it holds nothing that could send an order or move margin, no
// order waits for it, and nothing is held back because of what it says. A check
// that fails is made again by the next one, and a warning it could not store is
// not remembered as told.
//
// What it does not see: a position that is opening or closing, whose figures the
// reactor does not update; and anything while position-manager is down, when
// nothing says so.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginrisk"
	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/pkg/riskwatch"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	// riskCheckInterval is how often the legs are judged. The venues' figures
	// are read about every 15 s, and a quote moves all the time.
	riskCheckInterval = 5 * time.Second
	// riskFaultEvery is how often a fault that lasts is logged again.
	riskFaultEvery = time.Minute
)

// WithRiskWatch sets where the risk watcher keeps what it told, and raises its
// warnings. Without one, or without a market store, nothing watches.
func WithRiskWatch(st store.RiskWatchStore) Option {
	return func(t *Trader) { t.risk = st }
}

// riskPositions is what the watcher reads of positions, and riskQuotes of the
// market.
type riskPositions interface {
	ListPositions(ctx context.Context, f domain.PositionFilter) ([]domain.Position, error)
}

type riskQuotes interface {
	GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error)
}

// riskWatcher has no exchange, guard or executor: it cannot send anything.
type riskWatcher struct {
	positions riskPositions
	quotes    riskQuotes
	store     store.RiskWatchStore
	quality   domain.QualityPolicy
	// leverage is what a position was opened with.
	leverage func(*domain.Position) int
	logger   *slog.Logger
	now      func() time.Time
	interval time.Duration
	// loggedAt is when each lasting fault was last logged. Only run's goroutine
	// touches it.
	loggedAt map[string]time.Time
}

func newRiskWatcher(t *Trader) *riskWatcher {
	return &riskWatcher{
		positions: t.store,
		quotes:    t.marketStore,
		store:     t.risk,
		quality:   t.quality,
		leverage:  t.resolveLeverage,
		logger:    t.logger.With("component", "risk-watcher"),
		now:       time.Now,
		interval:  riskCheckInterval,
		loggedAt:  map[string]time.Time{},
	}
}

// run checks every interval until ctx is cancelled.
func (w *riskWatcher) run(ctx context.Context) error {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	w.logger.Info("risk watcher started", "interval", w.interval)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			w.check(ctx)
		}
	}
}

// check judges every held leg once and tells what is news.
func (w *riskWatcher) check(ctx context.Context) {
	positions, err := w.positions.ListPositions(ctx, domain.PositionFilter{
		Status: []domain.PositionStatus{domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen},
	})
	if err != nil {
		w.fault(ctx, "positions", "list positions", err)
		return
	}
	if len(positions) == 0 {
		return
	}
	ids := make([]string, len(positions))
	users := make([]string, 0, len(positions))
	seen := map[string]bool{}
	for i := range positions {
		ids[i] = positions[i].ID
		if u := positions[i].UserID; !seen[u] {
			seen[u] = true
			users = append(users, u)
		}
	}
	// Without the levels or what was told, nothing can be judged news: the next
	// check reads both again.
	levels, err := w.store.ListLiquidationLevels(ctx, users)
	if err != nil {
		w.fault(ctx, "levels", "read the users' levels", err)
		return
	}
	watches, err := w.store.ListLegWatches(ctx, ids)
	if err != nil {
		w.fault(ctx, "watches", "read what was told", err)
		return
	}
	kept := make(map[[2]string]domain.LegWatch, len(watches))
	for _, lw := range watches {
		kept[[2]string{lw.PositionID, lw.Leg}] = lw
	}

	quotes := map[[2]string]*domain.Ticker{}
	quote := func(exchangeID, symbol string) *domain.Ticker {
		key := [2]string{exchangeID, symbol}
		if t, read := quotes[key]; read {
			return t
		}
		// A quote that cannot be read or used leaves the venue's mark.
		t, err := w.quotes.GetTicker(ctx, exchangeID, symbol)
		if err != nil || t == nil || t.CheckUsable(w.now(), w.quality) != nil {
			t = nil
		}
		quotes[key] = t
		return t
	}

	for i := range positions {
		p := &positions[i]
		mine, ok := levels[p.UserID]
		if !ok {
			mine = domain.DefaultLiquidationLevels()
		}
		for _, side := range []string{"long", "short"} {
			leg := marginrisk.LegOf(p, side)
			if !leg.Held.BaseQty.IsPositive() {
				continue
			}
			if t := quote(leg.ExchangeID, p.Symbol); t != nil {
				leg.Quoted(t)
			}
			before, ok := kept[[2]string{p.ID, side}]
			if !ok {
				before = domain.LegWatch{PositionID: p.ID, UserID: p.UserID, Leg: side}
			}
			w.checkLeg(ctx, p, leg, before, mine)
		}
	}
}

// checkLeg judges one leg, and stores what changed of what is told of it.
func (w *riskWatcher) checkLeg(ctx context.Context, p *domain.Position, leg marginrisk.PositionLeg,
	before domain.LegWatch, levels domain.LiquidationLevels) {
	now := w.now().UTC()
	risk := marginrisk.Judge(leg.Leg, now)
	leverage := w.leverage(p)
	after, said := riskwatch.Step(before, riskwatch.Observation{
		Risk:        risk,
		NoneToState: noLiquidationPriceToState(p, leg, risk, leverage),
		Leverage:    leverage,
		Cross:       leg.Cross(),
	}, levels, now)
	if !riskwatch.Changed(before, after) {
		return
	}

	about := notify.RiskLeg{
		UserID: p.UserID, PositionID: p.ID, DealID: p.DealID, Symbol: p.Symbol,
		Leg: leg.Side, Venue: leg.ExchangeID, LongVenue: p.LongExchangeID, ShortVenue: p.ShortExchangeID,
		Cross: leg.Cross(),
	}
	figures := notify.RiskFigures{DistancePct: risk.DistancePct, Price: risk.Price}
	if leg.LiquidationPrice.IsPositive() {
		figures.LiquidationPrice = decimal.NewNullDecimal(leg.LiquidationPrice)
	}
	ns := make([]domain.Notification, 0, len(said))
	for _, s := range said {
		var n domain.Notification
		switch s.Kind {
		case riskwatch.Near:
			n = notify.LiquidationNear(about, figures, s.Level, s.LevelPct, riskwatch.TopUpPct(s.WarnPct), s.Key, now)
		case riskwatch.Clear:
			n = notify.LiquidationClear(about, figures, s.LevelPct, s.Key, now)
		case riskwatch.Unknown:
			n = notify.RiskUnknown(about, risk.Unknown, s.Key, now)
		case riskwatch.Known:
			n = notify.RiskKnown(about, figures, s.Key, now)
		default:
			w.fault(ctx, "kind", "render a warning", fmt.Errorf("unknown kind %d", s.Kind))
			return
		}
		if err := notify.Prepare(&n); err != nil {
			// Not remembered, so it is tried again.
			w.fault(ctx, "render", "render a warning", err)
			return
		}
		ns = append(ns, n)
	}
	if err := w.store.SaveLegWatch(ctx, after, ns...); err != nil {
		w.fault(ctx, "save", "store a warning", err)
		return
	}
	for _, n := range ns {
		w.logger.Info("liquidation risk told", "position_id", p.ID, "leg", leg.Side, "exchange", leg.ExchangeID,
			"topic", n.Topic, "distance_pct", risk.DistancePct)
	}
}

// noLiquidationPriceToState reports a leg whose venue states no liquidation
// price because there is none: a long leg at 1x on margin of its own, which no
// price above 0 liquidates.
func noLiquidationPriceToState(p *domain.Position, leg marginrisk.PositionLeg, risk domain.LegRisk, leverage int) bool {
	return risk.Unknown == domain.LegRiskNoLiquidationPrice && leg.Side == "long" && !leg.Cross() &&
		leverage <= 1 && !p.LongLeverage.GreaterThan(decimal.NewFromInt(1))
}

// fault logs a fault that may last, at most once a minute for each kind. A stop
// is not a fault.
func (w *riskWatcher) fault(ctx context.Context, kind, doing string, err error) {
	if ctx.Err() != nil {
		return
	}
	now := w.now()
	if now.Sub(w.loggedAt[kind]) < riskFaultEvery {
		return
	}
	w.loggedAt[kind] = now
	w.logger.Warn("risk watcher: "+doing, "error", err)
}
