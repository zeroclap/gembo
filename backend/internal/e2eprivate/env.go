package e2eprivate

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/accountflat"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// OpenRequest is a position to open: the market, the venue of each leg, and the
// size. Both thresholds zero is a funding position; a target or a stop-loss makes
// it a spread position (the API infers it).
type OpenRequest struct {
	Symbol      string
	Long, Short string
	// Quantity is in base units: the same on both legs.
	Quantity decimal.Decimal
	Leverage int
	// Target and StopLoss are of the exit spread, in percent.
	Target, StopLoss decimal.Decimal
	MaxHold          time.Duration
}

// Preflight is the API's answer to whether an open would be taken.
type Preflight struct {
	CanOpen  bool
	Problems []string
}

// GuardView is the order guard as the API shows it: what position-manager
// enforces, and whether it is listening.
type GuardView struct {
	Published bool // position-manager has published its settings
	Mode      orderguard.Mode
	// Automatic says which automatic paths are on.
	AutoClose, Rebalance, SpreadMonitor, Reconcile bool
	MaxOrderNotional                               decimal.Decimal
	Halted                                         bool
	Listening                                      bool
}

// APIError is an answer of the API that is not a success.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("api %s (HTTP %d): %s", e.Code, e.Status, e.Message)
}

// API is the REST API under test, as a signed-in operator uses it. Every method
// is a call of the real route.
type API interface {
	Preflight(ctx context.Context, req OpenRequest) (Preflight, error)
	// Create stores a position and asks position-manager to open it. It returns
	// as the API does, before anything is sent.
	Create(ctx context.Context, req OpenRequest) (domain.Position, error)
	Position(ctx context.Context, id string) (domain.Position, error)
	// Active lists the positions that are not closed or failed.
	Active(ctx context.Context) ([]domain.Position, error)
	Close(ctx context.Context, id string) error
	Orders(ctx context.Context, id string) ([]domain.ExchangeOrder, error)
	Funding(ctx context.Context, id string) ([]domain.FundingPayment, error)
	PnL(ctx context.Context, id string) (domain.PositionPnL, error)
	Reconciliation(ctx context.Context, id string) (domain.PositionReconciliation, error)
	// Equity is the comparison of each account's equity change with the
	// positions' net P&L.
	Equity(ctx context.Context) (domain.LedgerReconciliation, error)
	Guard(ctx context.Context) (GuardView, error)
	Halt(ctx context.Context, reason string) error
	Resume(ctx context.Context) error
}

// Venues is what the run reads and does at the venues themselves, with the keys of
// the test accounts and no help from Gembo's own records.
type Venues interface {
	// FreeUSD is the free balance of the derivatives wallet.
	FreeUSD(ctx context.Context, venue string) (decimal.Decimal, error)
	// Open lists everything the account holds, whatever the symbol.
	Open(ctx context.Context, venue string) ([]base.ExchangePosition, error)
	// CloseAt closes what the account holds in one market, with a reduce-only
	// order sent at the venue, past Gembo: it is how a leg is closed behind the
	// reactor's back.
	CloseAt(ctx context.Context, venue, symbol string) error
	// Flatten closes everything the account holds and says what is left.
	Flatten(ctx context.Context, venue string) accountflat.Result
}

// MarketData is the public data the selection is made from.
type MarketData interface {
	// Snapshot reads each venue's markets, tickers and funding rates, as the API
	// serves them.
	Snapshot(ctx context.Context, venues []string) (Snapshot, error)
	// Book reads one market's order book at the venue.
	Book(ctx context.Context, venue, symbol string) (base.OrderBook, error)
}

// Restarter is the part of the stack under test that a step restarts.
type Restarter interface {
	// RestartPositionManager stops position-manager and starts it with the
	// order guard in a mode. The order guard's mode is a setting of the process,
	// so a step that needs dry_run needs a new one.
	RestartPositionManager(ctx context.Context, mode orderguard.Mode) error
}

// Clock is time, so that a test does not wait.
type Clock interface {
	Now() time.Time
	// Sleep waits d, or returns the error of ctx.
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Env is everything a run talks to.
type Env struct {
	API    API
	Venues Venues
	Market MarketData
	Stack  Restarter
	Clock  Clock // nil is the real clock
	// Commit identifies the build in the report.
	Commit string
	// Out gets a line as each step ends; nil discards.
	Out io.Writer
	// LogTail returns the last lines of the processes' logs, for a failed
	// report; nil leaves it out.
	LogTail func() string
}
