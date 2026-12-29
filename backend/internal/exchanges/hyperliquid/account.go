package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// What the info endpoint says about the account. These replies are decoded here
// and not by CCXT, which reads one of another shape as an account with nothing in
// it, takes a builder's fee off a fill twice, and keys every funding payment by a
// hash that is all zeros.

const (
	// settleCoin is what every contract of the main dex is margined and settled in.
	settleCoin = "USDC"

	fillsPageMax   = 2000 // the most fills one reply holds
	fundingPageMax = 500  // and the most funding payments or transfers
	// maxPages bounds a read of several pages. The venue keeps the latest 10,000
	// fills, which is five.
	maxPages = 5
)

// askAccount sends an info request about the account and decodes its reply.
func (c *Client) askAccount(requestType string, fields map[string]any, out any) error {
	if !c.HasCredentials() {
		return errNoCredential
	}
	params := map[string]any{"user": strings.ToLower(c.account)}
	for k, v := range fields {
		params[k] = v
	}
	return c.postInfoWith(requestType, params, out)
}

// symbolOfCoin is Gembo's symbol of the main dex's contract of a coin, and false
// for the name of anything else the account may have traded: a spot pair
// ("PURR/USDC", "@107") or a builder-deployed dex's contract ("xyz:TSLA"). It
// reads no market list, so that a contract delisted or listed since the last one
// is still named.
func symbolOfCoin(coin string) (string, bool) {
	if coin == "" || strings.ContainsAny(coin, "/:@#+") {
		return "", false
	}
	return ccxtutil.SharedSymbol(exchangeID, contractNamed(strings.ToUpper(coin), coin)), true
}

// fill is one execution of the account, as userFillsByTime states it.
type fill struct {
	Coin      string           `json:"coin"`
	Price     decimal.Decimal  `json:"px"`
	Size      decimal.Decimal  `json:"sz"`
	Side      string           `json:"side"` // "B" bought, "A" sold
	Time      int64            `json:"time"` // ms
	Dir       string           `json:"dir"`
	ClosedPnL *decimal.Decimal `json:"closedPnl"` // before fees
	OrderID   int64            `json:"oid"`
	Crossed   bool             `json:"crossed"` // took liquidity
	// Fee is what was paid, a builder's part included, and negative for a rebate.
	Fee         *decimal.Decimal `json:"fee"`
	FeeToken    string           `json:"feeToken"`
	TradeID     int64            `json:"tid"`
	Liquidation *struct {
		LiquidatedUser string `json:"liquidatedUser"`
	} `json:"liquidation"`

	symbol string
	raw    json.RawMessage
}

func (f fill) key() string { return fmt.Sprintf("%d:%d", f.TradeID, f.OrderID) }

func (f fill) side() domain.OrderSide {
	if f.Side == "B" {
		return domain.OrderSideBuy
	}
	return domain.OrderSideSell
}

// forced says that the venue made this fill's order itself. The other side of a
// liquidation carries the same mark, naming the account that was liquidated.
func (f fill) forced(account string) domain.ForcedClose {
	switch {
	case f.Liquidation != nil && strings.EqualFold(f.Liquidation.LiquidatedUser, account):
		return domain.ForcedLiquidation
	case strings.HasPrefix(f.Dir, "Auto-Deleverag"):
		return domain.ForcedADL
	}
	return ""
}

// check refuses a fill that does not state what is read from it, so that none is
// counted as zero.
func (f fill) check() error {
	if !f.Price.IsPositive() || !f.Size.IsPositive() || (f.Side != "A" && f.Side != "B") || f.Time <= 0 ||
		f.OrderID <= 0 || f.TradeID <= 0 || f.Fee == nil || f.ClosedPnL == nil || f.FeeToken != settleCoin {
		return fmt.Errorf("%w: a fill of %s lacks a field, or has a fee in another coin", errUnreadable, f.Coin)
	}
	return nil
}

// span is the bounds of a read by time. Both are inclusive, and a zero until is
// now.
type span struct{ since, until time.Time }

func (s span) params() map[string]any {
	p := map[string]any{"startTime": int64(0)}
	if !s.since.IsZero() {
		p["startTime"] = s.since.UnixMilli()
	}
	if !s.until.IsZero() {
		p["endTime"] = s.until.UnixMilli()
	}
	return p
}

// fillsPage reads one page of the main dex's fills, oldest first, and says how
// many rows the reply held and when the last of them was, those of other markets
// counted.
func (c *Client) fillsPage(s span) (fills []fill, rows int, last int64, err error) {
	var reply []json.RawMessage
	if err := c.askAccount("userFillsByTime", s.params(), &reply); err != nil {
		return nil, 0, 0, err
	}
	for _, raw := range reply {
		var f fill
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, 0, 0, fmt.Errorf("userFillsByTime: %w: %w", errUnreadable, err)
		}
		last = max(last, f.Time)
		var ours bool
		if f.symbol, ours = symbolOfCoin(f.Coin); !ours {
			continue
		}
		if err := f.check(); err != nil {
			return nil, 0, 0, fmt.Errorf("userFillsByTime: %w", err)
		}
		f.raw = raw
		fills = append(fills, f)
	}
	return fills, len(reply), last, nil
}

// payment is one funding payment, as userFunding states it.
type payment struct {
	Time  int64 `json:"time"` // ms
	Delta struct {
		Coin string           `json:"coin"`
		USDC *decimal.Decimal `json:"usdc"` // received; negative when paid
	} `json:"delta"`

	symbol string
	raw    json.RawMessage
}

// key identifies a payment: the venue gives it no ID, and pays one an hour for a
// contract.
func (p payment) key() string { return fmt.Sprintf("%d:%s", p.Time, p.Delta.Coin) }

// paymentsPage is fillsPage for funding.
func (c *Client) paymentsPage(s span) (payments []payment, rows int, last int64, err error) {
	var reply []json.RawMessage
	if err := c.askAccount("userFunding", s.params(), &reply); err != nil {
		return nil, 0, 0, err
	}
	for _, raw := range reply {
		var p payment
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, 0, 0, fmt.Errorf("userFunding: %w: %w", errUnreadable, err)
		}
		last = max(last, p.Time)
		var ours bool
		if p.symbol, ours = symbolOfCoin(p.Delta.Coin); !ours {
			continue
		}
		if p.Time <= 0 || p.Delta.USDC == nil {
			return nil, 0, 0, fmt.Errorf("userFunding: %w: a payment of %s lacks its time or amount", errUnreadable, p.Delta.Coin)
		}
		p.raw = raw
		payments = append(payments, p)
	}
	return payments, len(reply), last, nil
}

// allPages reads the rows since a time, page after page. The rows of the time a
// page ends at are asked for again and kept once.
func allPages[T interface{ key() string }](since time.Time, limit int, page func(span) ([]T, int, int64, error)) ([]T, error) {
	var out []T
	seen := map[string]bool{}
	for range maxPages {
		got, rows, last, err := page(span{since: since})
		if err != nil {
			return nil, err
		}
		for _, row := range got {
			if !seen[row.key()] {
				seen[row.key()] = true
				out = append(out, row)
			}
		}
		if rows < limit {
			return out, nil
		}
		next := time.UnixMilli(last)
		if !next.After(since) {
			return nil, errors.New("a whole page of rows is of one time")
		}
		since = next
	}
	return out, nil
}

// FetchTrades returns the account's trades of a contract from the venue's fills,
// of which it keeps the latest 10,000. A fill the venue made itself is marked for
// a query of one order too.
func (c *Client) FetchTrades(_ context.Context, q base.TradeQuery) ([]base.Trade, error) {
	fills, err := allPages(q.Since, fillsPageMax, c.fillsPage)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch trades %s: %w", q.Symbol, err)
	}
	trades := make([]base.Trade, 0, len(fills))
	for _, f := range fills {
		orderID := fmt.Sprint(f.OrderID)
		if f.symbol != q.Symbol || (q.OrderID != "" && q.OrderID != orderID) {
			continue
		}
		liquidity := "maker"
		if f.Crossed {
			liquidity = "taker"
		}
		trades = append(trades, base.Trade{
			ID: fmt.Sprint(f.TradeID), OrderID: orderID, Symbol: f.symbol, Side: f.side(),
			Price: f.Price, Amount: f.Size, FeeCost: *f.Fee, FeeCurrency: f.FeeToken,
			Liquidity: liquidity, Timestamp: time.UnixMilli(f.Time).UTC(),
			Raw: f.raw, Forced: f.forced(c.account),
		})
	}
	slices.SortStableFunc(trades, func(a, b base.Trade) int { return a.Timestamp.Compare(b.Timestamp) })
	return trades, nil
}

// accountState is the part of clearinghouseState that is read: the perpetuals
// account of the main dex.
type accountState struct {
	MarginSummary struct {
		AccountValue *decimal.Decimal `json:"accountValue"` // with the unrealized P&L
	} `json:"marginSummary"`
	Withdrawable   *decimal.Decimal `json:"withdrawable"`
	AssetPositions *[]assetPosition `json:"assetPositions"`
}

type assetPosition struct {
	Position struct {
		Coin     string           `json:"coin"`
		Size     *decimal.Decimal `json:"szi"` // negative when short
		Leverage struct {
			Type  string          `json:"type"` // "cross" or "isolated"
			Value decimal.Decimal `json:"value"`
		} `json:"leverage"`
		EntryPrice       decimal.Decimal  `json:"entryPx"`
		Value            decimal.Decimal  `json:"positionValue"`
		UnrealizedPnL    decimal.Decimal  `json:"unrealizedPnl"`
		LiquidationPrice *decimal.Decimal `json:"liquidationPx"`
		MarginUsed       decimal.Decimal  `json:"marginUsed"`
	} `json:"position"`
}

func (c *Client) accountState() (accountState, error) {
	var state accountState
	if err := c.askAccount("clearinghouseState", nil, &state); err != nil {
		return state, err
	}
	if state.AssetPositions == nil || state.MarginSummary.AccountValue == nil || state.Withdrawable == nil {
		return state, fmt.Errorf("clearinghouseState: %w: it states no positions or no balance", errUnreadable)
	}
	return state, nil
}

// markDigits is how many decimals a mark price worked out from a position's value
// is given, more than any price of the venue has.
const markDigits = 8

// exchangePosition reads a position. The venue states no maintenance margin of
// one, and none is worked out.
func (a assetPosition) exchangePosition() (base.ExchangePosition, error) {
	p := a.Position
	symbol, ours := symbolOfCoin(p.Coin)
	if !ours || p.Size == nil {
		return base.ExchangePosition{}, fmt.Errorf("%w: a position of %q states no size or no contract", errUnreadable, p.Coin)
	}
	out := base.ExchangePosition{
		Symbol: symbol, Side: domain.PositionSideLong, Contracts: p.Size.Abs(),
		EntryPrice: p.EntryPrice, UnrealizedPnL: p.UnrealizedPnL,
		Leverage: p.Leverage.Value, MarginMode: p.Leverage.Type, Notional: p.Value,
		InitialMargin: p.MarginUsed, Collateral: p.MarginUsed,
	}
	if p.Size.IsNegative() {
		out.Side = domain.PositionSideShort
	}
	if !p.Size.IsZero() {
		out.MarkPrice = p.Value.DivRound(p.Size.Abs(), markDigits)
	}
	if p.LiquidationPrice != nil {
		out.LiquidationPrice = *p.LiquidationPrice
	}
	// The margin of an isolated position is stated with its unrealized P&L.
	if p.Leverage.Type == "isolated" {
		out.InitialMargin = p.MarginUsed.Sub(p.UnrealizedPnL)
	}
	return out, nil
}

// FetchPositions returns every open position of the account on the main dex.
func (c *Client) FetchPositions(_ context.Context) ([]base.ExchangePosition, error) {
	state, err := c.accountState()
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch positions: %w", err)
	}
	out := make([]base.ExchangePosition, 0, len(*state.AssetPositions))
	for _, a := range *state.AssetPositions {
		p, err := a.exchangePosition()
		if err != nil {
			return nil, fmt.Errorf("hyperliquid fetch positions: %w", err)
		}
		if !p.Contracts.IsZero() {
			out = append(out, p)
		}
	}
	return out, nil
}

// FetchPosition returns the current position for a symbol, or nil if none is
// open. The venue holds one a contract: it has no hedge mode.
func (c *Client) FetchPosition(ctx context.Context, symbol string) (*base.ExchangePosition, error) {
	positions, err := c.FetchPositions(ctx)
	if err != nil {
		return nil, fmt.Errorf("position of %s: %w", symbol, err)
	}
	for _, p := range positions {
		if p.Symbol == symbol {
			return &p, nil
		}
	}
	return nil, nil
}

// oneBalance reports whether the account's spot and perpetuals share a balance
// (the venue's unified account and portfolio margin), which the spot state then
// holds: the perpetuals account's own is said not to be meaningful.
func (c *Client) oneBalance() (bool, error) {
	var mode string
	if err := c.askAccount("userAbstraction", nil, &mode); err != nil {
		return false, err
	}
	switch mode {
	case "unifiedAccount", "portfolioMargin":
		return true, nil
	case "disabled", "default", "dexAbstraction":
		return false, nil
	}
	// Either answer could be a balance that is not the one traded with.
	return false, fmt.Errorf("userAbstraction: %w: account mode %q is not known", errUnreadable, mode)
}

// FetchBalance returns the USDC that the perpetuals are margined with. The total
// leaves the unrealized P&L out, as the other venues' wallet balance does, except
// where spot and perpetuals share a balance: that one is as the venue states it.
func (c *Client) FetchBalance(_ context.Context) ([]base.Balance, error) {
	shared, err := c.oneBalance()
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch balance: %w", err)
	}
	balance := base.Balance{Currency: settleCoin}
	if shared {
		balance.Total, balance.Free, err = c.spotBalance()
	} else {
		balance.Total, balance.Free, err = c.perpBalance()
	}
	if err != nil {
		return nil, fmt.Errorf("hyperliquid fetch balance: %w", err)
	}
	balance.Used = decimal.Max(decimal.Zero, balance.Total.Sub(balance.Free))
	return []base.Balance{balance}, nil
}

func (c *Client) perpBalance() (total, free decimal.Decimal, err error) {
	state, err := c.accountState()
	if err != nil {
		return total, free, err
	}
	total = *state.MarginSummary.AccountValue
	for _, a := range *state.AssetPositions {
		total = total.Sub(a.Position.UnrealizedPnL)
	}
	return total, *state.Withdrawable, nil
}

func (c *Client) spotBalance() (total, free decimal.Decimal, err error) {
	var state struct {
		Balances *[]struct {
			Coin  string           `json:"coin"`
			Total *decimal.Decimal `json:"total"`
			Hold  *decimal.Decimal `json:"hold"`
		} `json:"balances"`
	}
	if err := c.askAccount("spotClearinghouseState", nil, &state); err != nil {
		return total, free, err
	}
	if state.Balances == nil {
		return total, free, fmt.Errorf("spotClearinghouseState: %w: it states no balances", errUnreadable)
	}
	for _, b := range *state.Balances {
		if b.Coin != settleCoin {
			continue
		}
		if b.Total == nil || b.Hold == nil {
			return total, free, fmt.Errorf("spotClearinghouseState: %w: the balance lacks an amount", errUnreadable)
		}
		return *b.Total, b.Total.Sub(*b.Hold), nil
	}
	return total, free, nil // no USDC
}
