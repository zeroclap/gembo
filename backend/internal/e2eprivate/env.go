package e2eprivate

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/accountflat"
	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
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
	// MaxImpact is the max impact of the open, in percent (issue #177); zero is
	// none.
	MaxImpact decimal.Decimal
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
	ArmedEntry, ExitOrder, MarginTopUp             bool
	MarginClose                                    bool
	// TopUpCaps are the caps of automatic margin top-ups.
	TopUpCaps                        config.MarginTopUpCaps
	MaxOrderNotional, MaxLegNotional decimal.Decimal
	Halted                           bool
	Listening                        bool
}

// RulesRequest is a deal to arm with entry rules, or the exit rules to put on a
// position (issue #362). Quantity is the whole size and StopLoss and MaxHold are
// of the exit rules. A zero chunk is all at once.
type RulesRequest struct {
	OpenRequest
	Enter, Exit, ExitAll []string
	Chunk, ExitChunk     decimal.Decimal
	ConfirmFor           time.Duration
	ExpiresIn            time.Duration
	AtMaxHold            domain.MaxHoldAction
}

// AutoMarginRequest is what `gembo positions auto-margin` is asked: nothing, to
// read it, or "on" with both levels, or "off".
type AutoMarginRequest struct {
	Set                   string
	TriggerPct, TargetPct string
	// Now accepts that a leg is under the trigger already.
	Now bool
}

// MarginCloseRequest is what `gembo positions margin-close` is asked: nothing,
// to read it, or "on" with the level, or "off".
type MarginCloseRequest struct {
	Set        string
	TriggerPct string
	// Now accepts that a leg is at the level already.
	Now bool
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

// Gembo is the gembo CLI, which is what the operator uses by hand: a step of a
// run that gembo has a command for runs that command (GemboCLI). An error is a
// command that did not do what it was asked. A command that exits 1 to answer
// "no" (a preflight that refuses, a P&L that is incomplete) returns the answer.
type Gembo interface {
	// AutoMargin is `gembo positions auto-margin`.
	AutoMargin(ctx context.Context, id string, req AutoMarginRequest) (domain.MarginTopUpSettings, error)
	// MarginClose is `gembo positions margin-close`.
	MarginClose(ctx context.Context, id string, req MarginCloseRequest) (domain.MarginCloseSettings, error)
	// MarginTransfers are the margin transfers of `gembo positions show`.
	MarginTransfers(ctx context.Context, id string) ([]domain.MarginTransfer, error)
	// Preflight is `gembo positions preflight`.
	Preflight(ctx context.Context, req OpenRequest) (Preflight, error)
	// Open is `gembo positions open`: it stores a position and asks
	// position-manager to open it. It returns as the API does, before anything is
	// sent.
	Open(ctx context.Context, req OpenRequest) (domain.Position, error)
	// List is `gembo positions list`: every position, or those with these
	// statuses.
	List(ctx context.Context, statuses ...domain.PositionStatus) ([]domain.Position, error)
	// Show is `gembo positions show`: a position and its orders.
	Show(ctx context.Context, id string) (domain.Position, []domain.ExchangeOrder, error)
	// Close is `gembo positions close`.
	Close(ctx context.Context, id string) error
	// Wait is `gembo positions wait`: until the position is open, closed or
	// failed. It fails at once for one that will not get there.
	Wait(ctx context.Context, id string, want domain.PositionStatus, timeout time.Duration) (domain.Position, error)
	// Deal is `gembo deals show`: a deal and its events (issue #210).
	Deal(ctx context.Context, id string) (domain.DealTrace, error)
	// FundingOpportunities is `gembo opportunities funding`.
	FundingOpportunities(ctx context.Context) ([]domain.Arbitrage, error)
	// Arm is `gembo deals arm`: it stores a deal that position-manager opens by
	// itself once its conditions are met (issue #216).
	Arm(ctx context.Context, req ArmRequest) (domain.Deal, error)
	// CancelDeal is `gembo deals cancel`.
	CancelDeal(ctx context.Context, id string) error
	// ArmRules is `gembo deals arm -enter`: a deal that position-manager enters
	// and exits by rules (issue #362), and its work order.
	ArmRules(ctx context.Context, req RulesRequest) (domain.Deal, domain.WorkOrder, error)
	// Rules is `gembo rules show`.
	Rules(ctx context.Context, orderID string) (domain.WorkOrder, error)
	// AddRules is `gembo rules add`: exit rules on an open position.
	AddRules(ctx context.Context, positionID string, req RulesRequest) (domain.WorkOrder, error)
	// ChangeRules is `gembo rules change`: what req states replaces what the
	// order has.
	ChangeRules(ctx context.Context, orderID string, req RulesRequest) (domain.WorkOrder, error)
	// CancelRules is `gembo rules cancel`; side is entry, exit or all.
	CancelRules(ctx context.Context, orderID, side string) (domain.WorkOrder, error)
	// OfferSent is the version of the offer that gembo showed and sent when it
	// opened this position, empty when there was none to show.
	OfferSent(positionID string) string
	// Funding is `gembo positions funding`: each funding payment of a position.
	Funding(ctx context.Context, id string) ([]domain.FundingPayment, error)
	// PnL is `gembo pnl show`.
	PnL(ctx context.Context, id string) (domain.PositionPnL, error)
	// Reconciliation is `gembo pnl reconcile`.
	Reconciliation(ctx context.Context, id string) (domain.PositionReconciliation, error)
	// Equity is `gembo pnl equity`: each account's equity change against the
	// positions' net P&L.
	Equity(ctx context.Context) (domain.LedgerReconciliation, error)
	// Guard is `gembo guard`.
	Guard(ctx context.Context) (GuardView, error)
	// Halt is `gembo halt`, at the admin API.
	Halt(ctx context.Context, reason string) error
	// Resume is `gembo resume`, at the admin API.
	Resume(ctx context.Context) error
}

// API is the REST API called directly (HTTPAPI). A run uses it only for the one
// open that gembo will not ask for, and for the cleanup, which must not depend on
// a program the run is testing.
type API interface {
	// Create asks for an open without the checks gembo makes first. gembo refuses
	// an open under the kill switch by itself, so this is the only way to have
	// position-manager refuse one.
	Create(ctx context.Context, req OpenRequest) (domain.Position, error)

	// The rest is the cleanup's.

	// Active lists the positions that are not closed or failed.
	Active(ctx context.Context) ([]domain.Position, error)
	Position(ctx context.Context, id string) (domain.Position, error)
	Close(ctx context.Context, id string) error
	Halt(ctx context.Context, reason string) error
	// CancelDeal cancels a deal that has not entered.
	CancelDeal(ctx context.Context, id string) error
	// CancelRules ends a work order.
	CancelRules(ctx context.Context, orderID string) error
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
	// Snapshot reads each venue's markets, tickers and funding rates, as gembo
	// prints them.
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
	Gembo  Gembo
	API    API
	Venues Venues
	Market MarketData
	Stack  Restarter
	Clock  Clock // nil is the real clock
	// ExecutionLog reads the records position-manager wrote of its entries and
	// exits by rules (issue #362).
	ExecutionLog func() ([]execlog.Record, error)
	// Commit identifies the build in the report.
	Commit string
	// Out gets a line as each step ends; nil discards.
	Out io.Writer
	// LogTail returns the last lines of the processes' logs, for a failed
	// report; nil leaves it out.
	LogTail func() string
}
