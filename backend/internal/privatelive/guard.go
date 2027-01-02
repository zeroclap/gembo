package privatelive

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// guardState is the guard's view of a run: the kill switch off, nothing lost,
// and nothing held but what the run has asked to open. The run starts only on a
// flat account, so there is nothing else to count.
type guardState struct {
	venue string

	mu        sync.Mutex
	positions []domain.Position // one for each market asked for
}

func (*guardState) KillSwitch(context.Context) (domain.KillSwitch, error) {
	return domain.KillSwitch{}, nil
}
func (*guardState) HaltByGuard(context.Context, string) error                { return nil }
func (*guardState) TradingPause(context.Context, string) (*time.Time, error) { return nil, nil }
func (*guardState) AddRealizedPnL(context.Context, domain.RealizedPnL) error { return nil }
func (*guardState) RealizedPnLSince(context.Context, time.Time) (decimal.Decimal, error) {
	return decimal.Zero, nil
}
func (s *guardState) ListPositions(context.Context, domain.PositionFilter) ([]domain.Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.positions), nil
}

// position returns the ID of the position on symbol, adding one if there is
// none, and says whether it did.
func (s *guardState) position(symbol string) (id string, added bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.positions {
		if p.Symbol == symbol {
			return p.ID, false
		}
	}
	id = fmt.Sprintf("private-integration-%d", len(s.positions)+1)
	s.positions = append(s.positions, domain.Position{
		ID: id, Symbol: symbol, Status: domain.PositionStatusOpening,
		LongExchangeID: s.venue, ShortExchangeID: s.venue,
	})
	return id, true
}

// drop forgets a position the guard refused.
func (s *guardState) drop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.positions = slices.DeleteFunc(s.positions, func(p domain.Position) bool { return p.ID == id })
}

// hold counts an approved order as held, so that what is asked for next is
// measured against it.
func (s *guardState) hold(id string, baseQty decimal.Decimal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.positions {
		if s.positions[i].ID == id {
			s.positions[i].LongFilledBaseQty = s.positions[i].LongFilledBaseQty.Add(baseQty)
		}
	}
}

// testUser stands for whoever runs the tests, which have no users, so that they
// have no pause of theirs to read.
const testUser = "private-integration"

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
	state := &guardState{venue: venue}
	g := orderguard.New(
		orderguard.Settings{Env: config.EnvCI, Mode: orderguard.ModeLive, Caps: caps},
		state, state, ticker,
	)
	approve := func(ctx context.Context, m Market, orders ...decimal.Decimal) (context.Context, error) {
		id, added := state.position(m.Symbol)
		approved, err := g.Approve(ctx, orderguard.Request{
			UserID: testUser, PositionID: id, Symbol: m.Symbol, Leverage: leverage, NewPosition: true, Margin: true,
			Legs: []orderguard.Leg{{
				Name: "long", Venue: venue, Side: domain.OrderSideBuy,
				ContractSize: m.ContractSize, Orders: orders,
			}},
		})
		if err != nil {
			if added {
				state.drop(id)
			}
			return nil, err
		}
		for _, contracts := range orders {
			state.hold(id, contracts.Mul(m.ContractSize))
		}
		return approved, nil
	}
	return g, approve, nil
}
