package privatelive

import (
	"context"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// positionID is the one position the guard is told of.
const positionID = "private-integration"

// guardState is the guard's view of a run: the kill switch off, nothing lost,
// and nothing held but the position about to be opened. The run starts only on a
// flat account and opens one position, so there is nothing else to count.
type guardState struct{ position domain.Position }

func (guardState) KillSwitch(context.Context) (domain.KillSwitch, error) {
	return domain.KillSwitch{}, nil
}
func (guardState) SetKillSwitch(context.Context, bool, string) error        { return nil }
func (guardState) AddRealizedPnL(context.Context, domain.RealizedPnL) error { return nil }
func (guardState) RealizedPnLSince(context.Context, time.Time) (decimal.Decimal, error) {
	return decimal.Zero, nil
}
func (s guardState) ListPositions(context.Context, domain.PositionFilter) ([]domain.Position, error) {
	return []domain.Position{s.position}, nil
}

// tickerFunc reads a venue's current price.
type tickerFunc func(ctx context.Context, symbol string) (*domain.Ticker, error)

func (f tickerFunc) GetTicker(ctx context.Context, _, symbol string) (*domain.Ticker, error) {
	return f(ctx, symbol)
}

// newGuard returns a live order guard with the ci caps of cfg, and the way to
// ask it for what opens exposure on one venue.
func newGuard(cfg *config.Config, venue string, ticker tickerFunc) (*orderguard.Guard, func(context.Context, Market, ...decimal.Decimal) (context.Context, error), error) {
	caps := cfg.OrderGuard.Caps[config.EnvCI]
	if missing := orderguard.MissingCaps(caps); len(missing) > 0 {
		return nil, nil, fmt.Errorf("the configuration has no ci value for %v", missing)
	}
	state := guardState{position: domain.Position{
		ID: positionID, Status: domain.PositionStatusOpening,
		LongExchangeID: venue, ShortExchangeID: venue,
	}}
	g := orderguard.New(
		orderguard.Settings{Env: config.EnvCI, Mode: orderguard.ModeLive, Caps: caps},
		state, state, ticker,
	)
	approve := func(ctx context.Context, m Market, orders ...decimal.Decimal) (context.Context, error) {
		return g.Approve(ctx, orderguard.Request{
			PositionID: positionID, Symbol: m.Symbol, Leverage: leverage, NewPosition: true, Margin: true,
			Legs: []orderguard.Leg{{
				Name: "long", Venue: venue, Side: domain.OrderSideBuy,
				ContractSize: m.ContractSize, Orders: orders,
			}},
		})
	}
	return g, approve, nil
}
