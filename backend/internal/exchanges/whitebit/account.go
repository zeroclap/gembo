package whitebit

// What the account holds and did: positions, balances, trades and funding
// payments (issue #337, Phase 2).

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

const (
	settleCoin = "USDT"

	// tradesPage and rowsPage are the most rows one request for the trades, and
	// one for the other lists, returns.
	tradesPage = 500
	rowsPage   = 100
	// maxPages bounds one read of a list. A read that reaches it says that there
	// may be more.
	maxPages = 40

	// historyWindow is the span one request for trades may cover: WhiteBIT takes
	// no more than 31 days. historyReach is how far back it answers at all.
	historyWindow = 30 * 24 * time.Hour
	historyReach  = 180 * 24 * time.Hour

	balancePollInterval        = 15 * time.Second
	fundingHistoryPollInterval = 2 * time.Minute
	fundingHistoryWindow       = 48 * time.Hour

	// The venue names the orders it makes itself on an account by the prefix of
	// their client order ID (its "Auto-deleveraging" page).
	liquidationIDPrefix = "liquidation_"
	adlIDPrefix         = "adl_"
)

// positionFields are the names a position's fields have. The REST list and the
// stream name some of them differently.
type positionFields struct{ entry, unrealized, liquidation string }

var (
	restPosition   = positionFields{entry: "basePrice", unrealized: "unrealizedPnl", liquidation: "liquidationPrice"}
	streamPosition = positionFields{entry: "base_price", unrealized: "pnl", liquidation: "liq_price"}
)

// positionsOf reads rows of positions. A row of a market that is no perpetual is
// a spot margin position, which Gembo does not trade. A row that cannot be read
// is an error: a position must not be left out of the list. An entry of no size
// is not one.
func (c *Client) positionsOf(rows []map[string]any, f positionFields) ([]base.ExchangePosition, error) {
	out := make([]base.ExchangePosition, 0, len(rows))
	for _, row := range rows {
		market := base.InfoString(row, "market")
		if market == "" {
			return nil, fmt.Errorf("%w: a position of no market", errUnreadable)
		}
		if !isPerpetual(market) {
			continue
		}
		amount, ok := base.InfoDecimal(row, "amount")
		if !ok || base.InfoString(row, "amount") == "" {
			return nil, fmt.Errorf("%w: the position of %s states no amount", errUnreadable, market)
		}
		if amount.IsZero() {
			continue
		}
		entry, ok := base.InfoDecimal(row, f.entry)
		if !ok || !entry.IsPositive() {
			return nil, fmt.Errorf("%w: the position of %s states no entry price", errUnreadable, market)
		}
		side := domain.PositionSideLong
		if amount.IsNegative() {
			side = domain.PositionSideShort
		}
		p := base.ExchangePosition{
			Symbol:     c.symbolOf(market),
			Side:       side,
			Contracts:  amount.Abs(),
			EntryPrice: entry,
			MarginMode: marginModeCross,
		}
		// The rest describes the position and may be empty.
		p.UnrealizedPnL, _ = base.InfoDecimal(row, f.unrealized)
		p.LiquidationPrice, _ = base.InfoDecimal(row, f.liquidation)
		p.InitialMargin, _ = base.InfoDecimal(row, "margin")
		out = append(out, p)
	}
	return out, nil
}

// openPositions lists the positions of a market, or of the account where market
// is empty, with the account's leverage, which a row does not state.
func (c *Client) openPositions(ctx context.Context, market string) ([]base.ExchangePosition, error) {
	params := map[string]any{}
	if market != "" {
		params["market"] = market
	}
	rows, err := c.private.list(ctx, pathPositions, params)
	if err != nil {
		return nil, err
	}
	positions, err := c.positionsOf(rows, restPosition)
	if err != nil || len(positions) == 0 {
		return positions, err
	}
	s, err := c.accountSummary(ctx)
	if err != nil {
		return nil, err
	}
	for i := range positions {
		positions[i].Leverage = decimal.NewFromInt(int64(s.leverage))
	}
	return positions, nil
}

// FetchPosition returns the current position for a symbol, or nil if none is open.
func (c *Client) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	market, err := c.marketID(symbol)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch position %s: %w", symbol, err)
	}
	positions, err := c.openPositions(ctx, market)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch position %s: %w", symbol, err)
	}
	var found *base.ExchangePosition
	for i := range positions {
		if positions[i].Symbol != symbol {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("whitebit fetch position %s: more than one open position (hedge mode)", symbol)
		}
		found = &positions[i]
	}
	return found, nil
}

// FetchPositions returns every open position of the account in a perpetual.
func (c *Client) FetchPositions(ctx context.Context) ([]base.ExchangePosition, error) {
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return nil, fmt.Errorf("whitebit fetch positions: %w", err)
	}
	positions, err := c.openPositions(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch positions: %w", err)
	}
	return positions, nil
}

// FetchBalance returns the collateral balance, one row an asset. The total is
// what the account holds of the asset, without what open positions have gained or
// lost. What is free of USDT is no more than the margin that is free: the margin
// is the whole account's (cross margin).
func (c *Client) FetchBalance(ctx context.Context) ([]base.Balance, error) {
	rows, err := c.private.list(ctx, pathBalanceSummary, nil)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch balance: %w", err)
	}
	s, err := c.accountSummary(ctx)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch balance: %w", err)
	}
	out := make([]base.Balance, 0, len(rows))
	for _, row := range rows {
		asset := base.InfoString(row, "asset")
		total, totalOK := base.InfoDecimal(row, "balance")
		free, freeOK := base.InfoDecimal(row, "availableWithoutBorrow")
		if asset == "" || !totalOK || !freeOK {
			return nil, fmt.Errorf("whitebit fetch balance: %w: a balance with no asset or amount", errUnreadable)
		}
		if asset == settleCoin {
			free = decimal.Min(free, s.freeMargin)
		}
		free = decimal.Max(decimal.Zero, decimal.Min(free, total))
		out = append(out, base.Balance{Currency: asset, Free: free, Used: total.Sub(free), Total: total})
	}
	return out, nil
}

// accountDeal is one trade of the account.
type accountDeal struct {
	market        string
	id            string
	orderID       string
	clientOrderID string
	side          domain.OrderSide
	price, amount decimal.Decimal
	fee           decimal.Decimal // positive = paid
	feeAsset      string
	liquidity     string
	at            time.Time
	raw           map[string]any
}

// secondsTime is a time the venue states in seconds, with a fraction.
func secondsTime(row map[string]any, key string) (time.Time, bool) {
	s, ok := base.InfoDecimal(row, key)
	if !ok || !s.IsPositive() {
		return time.Time{}, false
	}
	return time.UnixMicro(s.Shift(6).IntPart()).UTC(), true
}

func readDeal(market string, row map[string]any) (accountDeal, error) {
	d := accountDeal{
		market:        market,
		id:            base.InfoString(row, "id"),
		orderID:       base.InfoString(row, "orderId"),
		clientOrderID: base.InfoString(row, "clientOrderId"),
		side:          domain.OrderSide(base.InfoString(row, "side")),
		feeAsset:      base.InfoString(row, "feeAsset"),
		raw:           row,
	}
	price, priceOK := base.InfoDecimal(row, "price")
	amount, amountOK := base.InfoDecimal(row, "amount")
	fee, feeOK := base.InfoDecimal(row, "fee")
	at, atOK := secondsTime(row, "time")
	if d.id == "" || d.orderID == "" || !atOK || !priceOK || !amountOK || !feeOK ||
		!price.IsPositive() || !amount.IsPositive() ||
		(d.side != domain.OrderSideBuy && d.side != domain.OrderSideSell) {
		return accountDeal{}, fmt.Errorf("%w: a trade of %s lacks its ID, order, side, size, price or time", errUnreadable, market)
	}
	d.price, d.amount, d.fee, d.at = price, amount, fee, at
	switch base.InfoString(row, "role") {
	case "1":
		d.liquidity = "maker"
	case "2":
		d.liquidity = "taker"
	}
	return d, nil
}

// deals lists the trades of the perpetuals in a span, of one market or, where
// market is empty, of all. full says that there may be more than it returned.
func (c *Client) deals(ctx context.Context, market string, since, until time.Time) (out []accountDeal, full bool, err error) {
	if oldest := time.Now().Add(-historyReach + time.Hour); since.Before(oldest) {
		since, full = oldest, true
	}
	seen := map[string]bool{}
	pages := 0
	for from := since; from.Before(until); from = from.Add(historyWindow) {
		to := from.Add(historyWindow)
		if to.After(until) {
			to = until
		}
		for offset := 0; ; offset += tradesPage {
			if pages >= maxPages {
				return out, true, nil
			}
			pages++
			params := map[string]any{
				"startDate": from.Unix(), "endDate": to.Unix() + 1,
				"limit": tradesPage, "offset": offset,
			}
			if market != "" {
				params["market"] = market
			}
			var reply any
			if err := c.private.post(ctx, pathExecutedHistory, params, &reply); err != nil {
				return nil, false, err
			}
			byName := map[string][]map[string]any{}
			if market != "" {
				rows, err := ofMarket(reply, market)
				if err != nil {
					return nil, false, fmt.Errorf("whitebit %s: %w", pathExecutedHistory, err)
				}
				byName[market] = rows
			} else if byName, err = byMarket(reply); err != nil {
				return nil, false, fmt.Errorf("whitebit %s: %w", pathExecutedHistory, err)
			}
			count := 0
			for name, rows := range byName {
				count += len(rows)
				if !isPerpetual(name) {
					continue
				}
				for _, row := range rows {
					d, err := readDeal(name, row)
					if err != nil {
						return nil, false, fmt.Errorf("whitebit %s: %w", pathExecutedHistory, err)
					}
					// The windows share their edges.
					if key := name + ":" + d.id; !seen[key] {
						seen[key] = true
						out = append(out, d)
					}
				}
			}
			if count < tradesPage {
				break
			}
		}
	}
	// The venue lists newest first, and by market where none is named.
	sort.SliceStable(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out, full, nil
}

// forcedClose says whether the venue made an order itself, by the client order ID
// it gave it.
func forcedClose(clientOrderID string) domain.ForcedClose {
	switch {
	case strings.HasPrefix(clientOrderID, liquidationIDPrefix):
		return domain.ForcedLiquidation
	case strings.HasPrefix(clientOrderID, adlIDPrefix):
		return domain.ForcedADL
	}
	return ""
}

// FetchTrades returns the account's trades of a symbol, oldest first. The venue's
// list takes no order ID, so one order's are picked from the symbol's. A trade of
// an order the venue made itself, a liquidation or an auto-deleveraging, is
// marked.
func (c *Client) FetchTrades(ctx context.Context, q base.TradeQuery) ([]base.Trade, error) {
	market, err := c.marketID(q.Symbol)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch trades %s: %w", q.Symbol, err)
	}
	now := time.Now()
	since := q.Since
	if since.IsZero() {
		since = now.Add(-historyWindow)
	}
	deals, _, err := c.deals(ctx, market, since, now)
	if err != nil {
		return nil, fmt.Errorf("whitebit fetch trades %s: %w", q.Symbol, err)
	}
	out := make([]base.Trade, 0, len(deals))
	for _, d := range deals {
		if q.OrderID != "" && d.orderID != q.OrderID {
			continue
		}
		out = append(out, base.Trade{
			ID: d.id, OrderID: d.orderID, Symbol: q.Symbol, Side: d.side,
			Price: d.price, Amount: d.amount, FeeCost: d.fee, FeeCurrency: d.feeAsset,
			Liquidity: d.liquidity, Timestamp: d.at, Raw: base.RawInfo(d.raw),
			Forced: forcedClose(d.clientOrderID),
		})
	}
	return out, nil
}

// fundingPayment is one funding payment of the account.
type fundingPayment struct {
	market string
	amount decimal.Decimal // positive = received
	at     time.Time
	// position is the size held when it was paid, signed, as the venue writes it.
	position string
	raw      map[string]any
}

// key identifies a payment: the venue gives it no ID of its own.
func (p fundingPayment) key() string {
	return fmt.Sprintf("%s:%d:%s", p.market, p.at.Unix(), p.position)
}

// payments lists the funding paid and received in one market in a span. The venue
// lists newest first and takes no span.
func (c *Client) payments(ctx context.Context, market string, since, until time.Time) (out []fundingPayment, full bool, err error) {
	for page := 0; ; page++ {
		if page >= maxPages {
			return out, true, nil
		}
		reply, err := c.private.object(ctx, pathFundingHistory,
			map[string]any{"market": market, "limit": rowsPage, "offset": page * rowsPage})
		if err != nil {
			return nil, false, err
		}
		// The venue leaves "records" out where it has none; the limit it echoes
		// says that this is its list.
		var rows []map[string]any
		if records, ok := reply["records"]; ok {
			if rows, err = rowsOf(records); err != nil {
				return nil, false, fmt.Errorf("whitebit %s: %w", pathFundingHistory, err)
			}
		} else if _, ok := reply["limit"]; !ok {
			return nil, false, fmt.Errorf("whitebit %s: %w: no records and no limit", pathFundingHistory, errUnreadable)
		}
		older := false
		for _, row := range rows {
			at, atOK := secondsTime(row, "fundingTime")
			amount, amountOK := base.InfoDecimal(row, "fundingAmount")
			if !atOK || !amountOK || base.InfoString(row, "fundingAmount") == "" || base.InfoString(row, "market") != market {
				return nil, false, fmt.Errorf("whitebit %s: %w: a payment of %s lacks its market, time or amount",
					pathFundingHistory, errUnreadable, market)
			}
			if at.Before(since) {
				older = true
				continue
			}
			if at.After(until) {
				continue
			}
			out = append(out, fundingPayment{
				market: market, amount: amount, at: at,
				position: base.InfoString(row, "positionAmount"), raw: row,
			})
		}
		if older || len(rows) < rowsPage {
			return out, false, nil
		}
	}
}

// heldMarkets are the perpetuals the account traded in deals, those in more and
// those it holds now: where a funding payment can be. WhiteBIT lists payments of
// one market at a time only.
func (c *Client) heldMarkets(ctx context.Context, deals []accountDeal, more ...string) ([]string, error) {
	markets := slices.Clone(more)
	for _, d := range deals {
		markets = append(markets, d.market)
	}
	open, err := c.private.list(ctx, pathPositions, nil)
	if err != nil {
		return nil, err
	}
	for _, row := range open {
		market := base.InfoString(row, "market")
		if market == "" {
			return nil, fmt.Errorf("whitebit %s: %w: a position of no market", pathPositions, errUnreadable)
		}
		if isPerpetual(market) {
			markets = append(markets, market)
		}
	}
	slices.Sort(markets)
	return slices.Compact(markets), nil
}

// fetchFundingHistory is one read of the funding paid and received over the last
// 48 hours.
func (c *Client) fetchFundingHistory(ctx context.Context) ([]base.FundingHistoryEntry, error) {
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		return nil, err
	}
	now := time.Now()
	since := now.Add(-fundingHistoryWindow)
	deals, _, err := c.deals(ctx, "", since, now)
	if err != nil {
		return nil, err
	}
	markets, err := c.heldMarkets(ctx, deals)
	if err != nil {
		return nil, err
	}
	var out []base.FundingHistoryEntry
	for _, market := range markets {
		// A settlement may be written a little ahead of this clock.
		payments, _, err := c.payments(ctx, market, since, now.Add(time.Minute))
		if err != nil {
			return nil, err
		}
		for _, p := range payments {
			out = append(out, base.FundingHistoryEntry{
				ID: p.key(), Symbol: c.symbolOf(p.market), Amount: p.amount,
				Currency: settleCoin, Timestamp: p.at,
			})
		}
	}
	return out, nil
}

// Balances emits periodic account balance snapshots. The polling interval is
// managed internally — callers simply read from the returned channel.
func (c *Client) Balances(ctx context.Context) (<-chan []base.Balance, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("whitebit: credentials required for balance streaming")
	}
	ch := make(chan []base.Balance, 16)
	go func() {
		defer close(ch)
		poll(ctx, balancePollInterval, func() {
			balances, err := ccxtutil.WatchWithContext(ctx, func() ([]base.Balance, error) { return c.FetchBalance(ctx) })
			switch {
			case err != nil:
				if ctx.Err() == nil {
					c.logger.Warn("fetch balance error", "error", err)
				}
			default:
				select {
				case ch <- balances:
				case <-ctx.Done():
				}
			}
		})
	}()
	return ch, nil
}

// FundingHistory emits periodic funding payment history snapshots.
// The polling interval is managed internally.
func (c *Client) FundingHistory(ctx context.Context) (<-chan []base.FundingHistoryEntry, error) {
	if !c.HasCredentials() {
		return nil, fmt.Errorf("whitebit: credentials required for funding history")
	}
	ch := make(chan []base.FundingHistoryEntry, 16)
	go func() {
		defer close(ch)
		poll(ctx, fundingHistoryPollInterval, func() {
			out, err := c.fetchFundingHistory(ctx)
			switch {
			case err != nil:
				if ctx.Err() == nil {
					c.logger.Warn("fetch funding history error", "error", err)
				}
			case len(out) > 0:
				select {
				case ch <- out:
				case <-ctx.Done():
				}
			}
		})
	}()
	return ch, nil
}

// poll calls read now and then every interval until ctx is cancelled.
func poll(ctx context.Context, interval time.Duration, read func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		read()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
