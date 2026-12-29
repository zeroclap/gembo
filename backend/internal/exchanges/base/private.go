package base

import (
	"context"
	"encoding/json"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

// ExchangePosition represents the current state of a position on an exchange.
type ExchangePosition struct {
	Symbol           string              `json:"symbol"`
	Side             domain.PositionSide `json:"side"`
	Contracts        decimal.Decimal     `json:"contracts"`
	EntryPrice       decimal.Decimal     `json:"entry_price"`
	MarkPrice        decimal.Decimal     `json:"mark_price"`
	LiquidationPrice decimal.Decimal     `json:"liquidation_price"`
	UnrealizedPnL    decimal.Decimal     `json:"unrealized_pnl"`
	Leverage         decimal.Decimal     `json:"leverage"`
	MarginMode       string              `json:"margin_mode"`
	Notional         decimal.Decimal     `json:"notional"`

	// Margin health fields (may be zero if exchange does not provide them).
	InitialMargin     decimal.Decimal `json:"initial_margin"`
	MaintenanceMargin decimal.Decimal `json:"maintenance_margin"`
	MarginRatio       decimal.Decimal `json:"margin_ratio"`
	Collateral        decimal.Decimal `json:"collateral"`

	// ADL quantile (1–5, or 0 if exchange does not provide it).
	// Derived from the raw Info map via ccxtutil.InfoAdlQuantile.
	AdlQuantile int `json:"adl_quantile"`
}

// Balance represents an account balance for a single currency.
type Balance struct {
	Currency string          `json:"currency"`
	Free     decimal.Decimal `json:"free"`
	Used     decimal.Decimal `json:"used"`
	Total    decimal.Decimal `json:"total"`
}

// FundingHistoryEntry is an exact funding payment record returned by an exchange.
type FundingHistoryEntry struct {
	ID        string          `json:"id"`
	Symbol    string          `json:"symbol"`
	Amount    decimal.Decimal `json:"amount"`
	Currency  string          `json:"currency"`
	Timestamp time.Time       `json:"timestamp"`
}

// Trade is one execution on the account, as the venue's trade list reports it.
type Trade struct {
	ID          string           `json:"id"`
	OrderID     string           `json:"order_id"`
	Symbol      string           `json:"symbol"`
	Side        domain.OrderSide `json:"side"`
	Price       decimal.Decimal  `json:"price"`
	Amount      decimal.Decimal  `json:"amount"`   // contracts, as order amounts are
	FeeCost     decimal.Decimal  `json:"fee_cost"` // positive = paid, negative = rebate
	FeeCurrency string           `json:"fee_currency"`
	Liquidity   string           `json:"liquidity"` // "maker", "taker" or ""
	Timestamp   time.Time        `json:"timestamp"`
	Raw         json.RawMessage  `json:"raw,omitempty"`
	// Forced says that the venue made this trade's order itself (issue #221), and
	// is empty for an order the account sent. It is filled in for a query of every
	// trade of a symbol, not for one order's.
	Forced domain.ForcedClose `json:"forced,omitempty"`
}

// TradeQuery says which of the account's trades are wanted.
type TradeQuery struct {
	Symbol  string
	OrderID string // only this order's trades; empty for every trade of the symbol
	// Since is the earliest trade wanted. Binance and Bybit answer for the seven
	// days from it, so it must be less than that before the trades.
	Since time.Time
}

// PositionStreamReporter is implemented by an adapter whose position stream runs
// under wsfeed (issue #68). A caller that wants to know how the stream is doing
// asks for it by type assertion: an adapter, or a test fake, without it is one
// whose stream has nothing to report.
type PositionStreamReporter interface {
	// PositionStream says what the sessions of the stream that Positions
	// started have done: how many there were, when the current one opened its
	// socket, when anything was last delivered, and why the last one ended.
	PositionStream() wsfeed.Snapshot
}

// PrivateExchange extends Exchange with all authenticated capabilities.
// An exchange either supports the full private suite or none of it — there is
// no partial implementation. Gate.io (read-only, integration in progress) only
// implements Exchange, not PrivateExchange.
//
// All streaming methods return channels for consistency: the caller simply reads
// from a channel regardless of whether the underlying transport is WebSocket or
// periodic REST polling.
type PrivateExchange interface {
	Exchange

	// HasCredentials returns true if API credentials are configured.
	HasCredentials() bool

	// Streaming — all channel-based.

	// Positions subscribes to real-time position updates (WebSocket).
	// Each emission is the full set of current positions on the exchange.
	Positions(ctx context.Context) (<-chan []ExchangePosition, error)

	// Balances emits periodic balance snapshots.
	// The adapter owns the polling interval internally.
	Balances(ctx context.Context) (<-chan []Balance, error)

	// FundingHistory emits periodic funding payment history snapshots.
	// The adapter owns the polling interval internally.
	FundingHistory(ctx context.Context) (<-chan []FundingHistoryEntry, error)

	// Order execution.
	//
	// Every order carries a client order ID, which the caller derived and stored
	// before the call (internal/pkg/clientorder, issue #67). An adapter sends no
	// order whose ID its venue would not take, and none without one. A call that
	// fails does not say whether the order exists, unless the error wraps
	// ErrOrderRejected (it does not) or ErrDuplicateClientOrderID (it does,
	// from an earlier call): the caller asks with FetchOrderByClientID.

	// CreateMarketOrder places a market order on the exchange.
	CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error)

	// CloseMarketOrder places a reduce-only market order on the exchange.
	// Returns ErrPositionAlreadyClosed when the position is already at zero.
	CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error)

	// FetchOrder retrieves the current state of an order by exchange-assigned ID.
	FetchOrder(ctx context.Context, orderID, symbol string) (*domain.ExchangeOrder, error)

	// FetchOrderByClientID retrieves an order by the client order ID it was sent
	// with. It returns ErrOrderNotFound when the venue says it has none.
	FetchOrderByClientID(ctx context.Context, clientOrderID, symbol string) (*domain.ExchangeOrder, error)
	// FetchTrades returns the account's own trades: one page, so a caller checks
	// that they add up to what it expects. Asked for every trade of a symbol, it
	// also returns what the venue closed itself, and says which those are
	// (Trade.Forced).
	FetchTrades(ctx context.Context, q TradeQuery) ([]Trade, error)

	// FetchLedger returns one page of the account's own ledger, which the venue
	// keeps apart from Gembo's records (issue #70). Rows are in the settle
	// currency of the venue's contracts and of any other currency it charged in.
	FetchLedger(ctx context.Context, q LedgerQuery) (LedgerPage, error)

	// FetchPosition returns the current position for a symbol, or nil if none.
	FetchPosition(ctx context.Context, symbol string) (*ExchangePosition, error)

	// FetchPositions returns every position the account holds, whatever its
	// symbol: one REST call, for the checks that the account is flat (issue #74).
	// An entry of zero contracts is not listed, so an empty list means flat. A
	// venue that answers with something that is not a list is an error, never
	// an empty list. Only the contracts Gembo trades are asked for: the linear
	// perpetuals settled in USDT, or in the venue's own settle coin
	// (domain.VenueSettleAsset).
	FetchPositions(ctx context.Context) ([]ExchangePosition, error)

	// FetchBalance returns account balances (single REST call, for on-demand use).
	FetchBalance(ctx context.Context) ([]Balance, error)

	// SetMarginMode sets the margin mode ("cross" or "isolated") for a symbol.
	// leverage is optional — pass 0 to skip setting leverage.
	SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error

	// TransferIsolatedMargin adjusts the isolated margin allocated to a position.
	// A positive amount adds margin; a negative amount removes margin.
	// Only valid when the position is in isolated margin mode.
	TransferIsolatedMargin(ctx context.Context, symbol string, side domain.PositionSide, amount float64) error
}
