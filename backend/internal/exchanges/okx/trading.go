package okx

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/positionstream"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
	"github.com/zeroclap/gembo/internal/pkg/clientorder"
)

const (
	balancePollInterval        = 15 * time.Second
	fundingHistoryPollInterval = 2 * time.Minute
	fundingHistoryFetchLimit   = int64(200)
	tradesFetchLimit           = int64(100) // the most one page holds
)

// isPositionAlreadyClosed checks whether a CCXT error from OKX indicates
// that a reduce-only order was rejected because the position is already at zero.
// sCode 51169. The code alone tells: CCXT 4.5.92 typed it as a plain
// ExchangeError and 4.5.99 as an InvalidOrder, like a size OKX refuses with the
// position still open.
func isPositionAlreadyClosed(err error) bool {
	ccxtErr, ok := err.(*ccxt.Error)
	if !ok {
		return false
	}
	return strings.Contains(ccxtErr.Message, `"sCode":"51169"`)
}

// HasCredentials returns true if API credentials are configured.
func (c *Client) HasCredentials() bool {
	return c.apiKey != "" && c.secret != "" && c.passphrase != ""
}

// duplicateCode is the code in which OKX refuses an order whose client
// order ID is in use: sCode 51016.
const duplicateCode = "51016"

// orderParams are the CCXT params of a market order. CCXT sends "clientOrderId"
// as `clOrdId` and "marginMode" as `tdMode`, which is cross when there is none.
func orderParams(clientOrderID string, reduceOnly bool, marginMode string) map[string]any {
	params := map[string]any{"clientOrderId": clientOrderID}
	if reduceOnly {
		params["reduceOnly"] = true
	}
	if marginMode != "" {
		params["marginMode"] = marginMode
	}
	return params
}

// orderMarginMode is the margin mode to send an order in. OKX keeps no such
// setting for a symbol: each order says its own, and a position of one mode is
// not touched by an order of the other.
//
// A close takes the mode of the position it reduces, read from the venue: in the
// wrong mode OKX answers that there is nothing to close, and the position would
// be taken for closed. An open takes the mode SetMarginMode was last given, and
// after a restart, which forgets it, that of the position it adds to. Empty
// means neither says.
func (c *Client) orderMarginMode(ctx context.Context, symbol string, side domain.OrderSide, reduceOnly bool) (string, error) {
	var set string
	if v, ok := c.marginModes.Load(symbol); ok {
		set, _ = v.(string)
	}
	if set != "" && !reduceOnly {
		return set, nil
	}
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return "", fmt.Errorf("read the position's margin mode: %w", err)
	}
	positions, err := c.api.FetchPositions(ccxt.WithFetchPositionsSymbols([]string{symbol}))
	if err != nil {
		return "", fmt.Errorf("read the position's margin mode: %w", err)
	}
	// A sell reduces a long and adds to a short.
	target := domain.PositionSideLong
	if (side == domain.OrderSideSell) != reduceOnly {
		target = domain.PositionSideShort
	}
	var found string
	for _, p := range base.OpenPositions(positions) {
		if p.Side != target || p.MarginMode == "" {
			continue
		}
		if p.MarginMode == set {
			return set, nil
		}
		found = p.MarginMode
	}
	if found != "" {
		return found, nil
	}
	return set, nil
}

// CreateMarketOrder places a market order on OKX. A call that fails with
// neither ErrOrderRejected nor ErrDuplicateClientOrderID may still have placed
// the order: see FetchOrderByClientID.
func (c *Client) CreateMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("okx create market order %s %s", side, symbol)
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderRejected, err)
	}
	marginMode, err := c.orderMarginMode(ctx, symbol, side, false)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	order, err := c.api.CreateOrder(symbol, "market", string(side), amount,
		ccxt.WithCreateOrderParams(orderParams(clientOrderID, false, marginMode)))
	if err != nil {
		return nil, base.OrderError(what, err, duplicateCode)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// CloseMarketOrder places a reduce-only market order on OKX.
// Returns ErrPositionAlreadyClosed when the position is already at zero.
func (c *Client) CloseMarketOrder(ctx context.Context, symbol string, side domain.OrderSide, amount float64, clientOrderID string) (*domain.ExchangeOrder, error) {
	what := fmt.Sprintf("okx close market order %s %s", side, symbol)
	if err := clientorder.Check(exchangeID, clientOrderID); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderRejected, err)
	}
	marginMode, err := c.orderMarginMode(ctx, symbol, side, true)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	order, err := c.api.CreateOrder(symbol, "market", string(side), amount,
		ccxt.WithCreateOrderParams(orderParams(clientOrderID, true, marginMode)))
	if err != nil {
		// An ID in use means that an earlier call of this order got through, which
		// is not the same as a position with nothing to reduce.
		if !base.IsDuplicateClientOrderID(err, duplicateCode) && isPositionAlreadyClosed(err) {
			return nil, fmt.Errorf("%s: %w: %w", what, base.ErrPositionAlreadyClosed, err)
		}
		return nil, base.OrderError(what, err, duplicateCode)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// FetchOrder retrieves an order by its exchange-assigned ID.
func (c *Client) FetchOrder(ctx context.Context, orderID, symbol string) (*domain.ExchangeOrder, error) {
	order, err := c.api.FetchOrder(orderID, ccxt.WithFetchOrderSymbol(symbol))
	if err != nil {
		return nil, fmt.Errorf("okx fetch order %s: %w", orderID, err)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// FetchOrderByClientID retrieves an order by the clOrdId it was sent with.
// It returns ErrOrderNotFound when the venue says it has none.
func (c *Client) FetchOrderByClientID(ctx context.Context, clientOrderID, symbol string) (*domain.ExchangeOrder, error) {
	what := "okx fetch order by client order ID " + clientOrderID
	// CCXT sends "clientOrderId" as clOrdId and leaves the order ID out.
	order, err := c.api.FetchOrder("", ccxt.WithFetchOrderSymbol(symbol),
		ccxt.WithFetchOrderParams(map[string]any{"clientOrderId": clientOrderID}))
	if err != nil {
		if base.IsOrderNotFound(err) {
			return nil, fmt.Errorf("%s: %w: %w", what, base.ErrOrderNotFound, err)
		}
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return ccxtutil.MapOrder(order, exchangeID), nil
}

// FetchTrades returns the account's trades from OKX's fill history, which holds
// the venue's own fills with the account's.
func (c *Client) FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error) {
	rows, err := c.api.FetchMyTrades(base.MyTradesOptions(q, "ordId", tradesFetchLimit)...)
	if err != nil {
		return nil, fmt.Errorf("okx fetch trades %s: %w", q.Symbol, err)
	}
	trades := base.MapTrades(rows)
	for i := range trades {
		trades[i].Forced = forcedClose(trades[i].Raw)
	}
	return trades, nil
}

// forcedClose reads from a fill whether OKX made its order itself, by the fill's
// subType: 100 to 107 are a liquidation, in part or whole, and 125 to 128 an
// auto-deleveraging.
func forcedClose(raw json.RawMessage) domain.ForcedClose {
	var row struct {
		SubType string `json:"subType"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return ""
	}
	switch row.SubType {
	case "100", "101", "102", "103", "104", "105", "106", "107":
		return domain.ForcedLiquidation
	case "125", "126", "127", "128":
		return domain.ForcedADL
	}
	return ""
}

// FetchPosition returns the current position for a symbol, or nil if none is open.
func (c *Client) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	// Not CCXT's FetchPosition: OKX answers an empty list when nothing is open,
	// which FetchPosition returns as an error.
	positions, err := c.api.FetchPositions(ccxt.WithFetchPositionsSymbols([]string{symbol}))
	if err != nil {
		return nil, fmt.Errorf("okx fetch position %s: %w", symbol, err)
	}
	ep, err := base.SinglePosition(positions)
	if err != nil {
		return nil, fmt.Errorf("okx fetch position %s: %w", symbol, err)
	}
	return ep, nil
}

// FetchPositions returns every open position of the account.
func (c *Client) FetchPositions(ctx context.Context) ([]base.ExchangePosition, error) {
	// Before CCXT loads them itself: the position stream and the other reads are
	// loading the same markets (issue #42).
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return nil, fmt.Errorf("okx fetch positions: %w", err)
	}
	positions, err := c.api.FetchPositions()
	if err != nil {
		return nil, fmt.Errorf("okx fetch positions: %w", err)
	}
	return base.OpenPositions(positions), nil
}

// FetchBalance returns account balances (single REST call, for on-demand use).
func (c *Client) FetchBalance(ctx context.Context) ([]base.Balance, error) {
	balances, err := c.api.FetchBalance()
	if err != nil {
		return nil, fmt.Errorf("okx fetch balance: %w", err)
	}
	return base.MapBalances(balances), nil
}

// SetMarginMode sets the leverage of a symbol in a margin mode ("cross" or
// "isolated"), and keeps the mode for the orders that follow.
func (c *Client) SetMarginMode(ctx context.Context, symbol string, mode string, leverage int) error {
	_, err := c.api.SetMarginMode(
		mode,
		ccxt.WithSetMarginModeSymbol(symbol),
		ccxt.WithSetMarginModeParams(map[string]any{
			"leverage": leverage,
		}),
	)
	if err != nil {
		return fmt.Errorf("okx set margin mode %s %s: %w", symbol, mode, err)
	}
	c.marginModes.Store(symbol, mode)
	return nil
}

// TransferIsolatedMargin adjusts the isolated margin for a position.
// A positive amount adds margin; a negative amount removes margin.
func (c *Client) TransferIsolatedMargin(ctx context.Context, symbol string, side domain.PositionSide, amount float64) error {
	var err error
	if amount < 0 {
		err = (<-c.api.ReduceMarginAsync(symbol, -amount)).Err
	} else {
		err = (<-c.api.AddMarginAsync(symbol, amount)).Err
	}
	if err != nil {
		return fmt.Errorf("okx transfer isolated margin %s %.4f: %w", symbol, amount, err)
	}
	return nil
}

// Positions subscribes to real-time position updates via WatchPositions, under
// wsfeed (issue #68): each session is a fresh CCXT instance, and one that fails
// or goes quiet is replaced, never reconnected. Each emission is the full set of
// positions the venue's stream reports, which is not always all of them (see
// positionstream), so the stream alone does not say what the account holds:
// internal/pkg/positionfeed reads them over REST as well.
func (c *Client) Positions(ctx context.Context) (<-chan []base.ExchangePosition, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("okx: credentials required for position watching")
	}

	c.logger.Info("subscribing to position updates")
	ch := make(chan []base.ExchangePosition, 256)

	go func() {
		defer close(ch)
		if !c.markets.Wait(ctx, c.logger, c.api.LoadMarkets) {
			return
		}
		positionstream.Run(ctx, c.logger.With("stream", positionstream.Name), c.wsTiming, &c.positionStats, c.openPositionSession, ch)
	}()

	return ch, nil
}

// openPositionSession is a session of the position stream on a fresh CCXT
// instance. The markets must have been loaded.
func (c *Client) openPositionSession() positionstream.Source {
	api := c.newAPI()
	api.SetMarketsFromExchange(&c.api.BaseExchange)
	return positionstream.Source{
		API:   &api.BaseExchange,
		Watch: func() ([]ccxt.Position, error) { return api.WatchPositions() },
	}
}

// PositionStream says what the sessions of the position stream have done.
func (c *Client) PositionStream() wsfeed.Snapshot { return c.positionStats.Snapshot() }

// Balances emits periodic account balance snapshots. The polling interval is
// managed internally — callers simply read from the returned channel.
func (c *Client) Balances(ctx context.Context) (<-chan []base.Balance, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("okx: credentials required for balance streaming")
	}

	ch := make(chan []base.Balance, 16)

	go func() {
		defer close(ch)

		c.fetchAndEmitBalances(ctx, ch)

		ticker := time.NewTicker(balancePollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.fetchAndEmitBalances(ctx, ch)
			}
		}
	}()

	return ch, nil
}

func (c *Client) fetchAndEmitBalances(ctx context.Context, ch chan<- []base.Balance) {
	balances, err := c.api.FetchBalance()
	if err != nil {
		c.logger.Warn("fetch balance error", "error", err)
		return
	}
	mapped := base.MapBalances(balances)
	select {
	case ch <- mapped:
	case <-ctx.Done():
	}
}

// FundingHistory emits periodic funding payment history snapshots.
// The polling interval is managed internally.
func (c *Client) FundingHistory(ctx context.Context) (<-chan []base.FundingHistoryEntry, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("okx: credentials required for funding history")
	}

	ch := make(chan []base.FundingHistoryEntry, 16)

	go func() {
		defer close(ch)

		c.fetchAndEmitFundingHistory(ctx, ch)

		ticker := time.NewTicker(fundingHistoryPollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.fetchAndEmitFundingHistory(ctx, ch)
			}
		}
	}()

	return ch, nil
}

// fetchFundingHistory is one read of the funding paid and received over the last
// 48 hours.
func (c *Client) fetchFundingHistory(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	since := time.Now().UTC().Add(-48 * time.Hour)
	opts := []ccxt.FetchFundingHistoryOptions{
		ccxt.WithFetchFundingHistorySince(since.UTC().UnixMilli()),
		ccxt.WithFetchFundingHistoryLimit(fundingHistoryFetchLimit),
	}

	rows, err := ccxtutil.WatchWithContext(ctx, func() ([]ccxt.FundingHistory, error) {
		return c.api.FetchFundingHistory(opts...)
	})
	if err != nil {
		return nil, err
	}
	return base.MapFundingHistory(rows), nil
}

func (c *Client) fetchAndEmitFundingHistory(ctx context.Context, ch chan<- []base.FundingHistoryEntry) {
	out, err := c.fetchFundingHistory(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Warn("fetch funding history error", "error", err)
		}
		return
	}
	if len(out) == 0 {
		return
	}

	select {
	case ch <- out:
	case <-ctx.Done():
	}
}
