// Package marginneed says how much margin each account needs in each coin: what
// its open positions hold, and what its armed deals and entry orders would use
// (issue #382). It informs a move plan and the rebalance report. It decides
// nothing about an order.
//
// What cannot be told is said, and never counted as nothing: a leg with no
// margin figure, a size in base units with no price, a key whose account is not
// known.
package marginneed

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// Key is one coin of one account.
type Key struct{ AccountID, Coin string }

// Need is the margin one account needs of one coin.
type Need struct {
	// Positions is what open positions hold, and Planned what armed deals and
	// entry orders would use.
	Positions decimal.Decimal
	Planned   decimal.Decimal
	// Unknown is why part of it cannot be told.
	Unknown []string
}

// Total is all of it, null when part cannot be told.
func (n Need) Total() decimal.NullDecimal {
	if len(n.Unknown) > 0 {
		return decimal.NullDecimal{}
	}
	return decimal.NewNullDecimal(n.Positions.Add(n.Planned))
}

// Inputs is what a user has that needs margin.
type Inputs struct {
	// Positions are the user's positions; closed and failed ones are passed over.
	Positions []domain.Position
	// Armed are the deals that have not entered.
	Armed []domain.Deal
	// Orders are the work orders that have not ended.
	Orders []domain.WorkOrder
	// Account is the account a credential's key belongs to, "" when not known.
	Account func(credentialID string) string
	// Coin is what a leg is margined in.
	Coin func(exchangeID, symbol string) string
	// Price is a recent price of a contract, false without one.
	Price func(exchangeID, symbol string) (decimal.Decimal, bool)
}

// Result is the need of each account and coin. Elsewhere is, by venue, why some
// margin there belongs to no account: it may be any of the venue's.
type Result struct {
	Accounts  map[Key]Need
	Elsewhere map[string][]string
}

// Of works out the need.
func Of(in Inputs) Result {
	c := collector{Inputs: in, Result: Result{Accounts: map[Key]Need{}, Elsewhere: map[string][]string{}}}
	// What an entry order has still to fill, by position.
	remaining := map[string]decimal.Decimal{}
	sizeTypes := map[string]domain.DealRequest{}
	for _, w := range in.Orders {
		if w.Entry == nil || w.PositionID == "" || w.State == domain.WorkEnded || w.Phase != domain.WorkEntry {
			continue
		}
		var request domain.DealRequest
		if err := json.Unmarshal(w.Request, &request); err != nil {
			continue
		}
		if left := request.RequestedSize.Sub(w.Progress.EntryDone); left.IsPositive() {
			remaining[w.PositionID] = left
		} else {
			remaining[w.PositionID] = decimal.Zero
		}
		sizeTypes[w.PositionID] = request
	}

	for _, p := range in.Positions {
		if p.Status == domain.PositionStatusClosed || p.Status == domain.PositionStatusFailed {
			continue
		}
		left, ordered := remaining[p.ID]
		for _, l := range legs(p) {
			c.position(p, l)
			if ordered {
				request := sizeTypes[p.ID]
				c.planned(l.exchange, l.credential, p.Symbol, request.SizeType, left, request.Leverage, "an entry order of "+p.Symbol)
			}
		}
	}

	for _, d := range in.Armed {
		var request domain.DealRequest
		if err := json.Unmarshal(d.Request, &request); err != nil {
			continue
		}
		what := "an armed deal of " + request.Symbol
		c.planned(request.LongExchangeID, request.LongCredentialID, request.Symbol, request.SizeType, request.RequestedSize, request.Leverage, what)
		c.planned(request.ShortExchangeID, request.ShortCredentialID, request.Symbol, request.SizeType, request.RequestedSize, request.Leverage, what)
	}
	return c.Result
}

type leg struct {
	exchange, credential string
	held                 decimal.Decimal // contracts
	collateral, initial  decimal.Decimal
}

func legs(p domain.Position) []leg {
	return []leg{
		{exchange: p.LongExchangeID, credential: p.LongCredentialID, held: p.LongFilledQty, collateral: p.LongCollateral, initial: p.LongInitialMargin},
		{exchange: p.ShortExchangeID, credential: p.ShortCredentialID, held: p.ShortFilledQty, collateral: p.ShortCollateral, initial: p.ShortInitialMargin},
	}
}

type collector struct {
	Inputs
	Result
}

// at is the account and coin of a leg, false when the account is not known,
// which is then noted for the venue.
func (c *collector) at(exchangeID, credentialID, symbol, what string) (Key, bool) {
	account := c.Account(credentialID)
	if account == "" {
		note := what + " is under a key whose account is not known"
		if !slices.Contains(c.Elsewhere[exchangeID], note) {
			c.Elsewhere[exchangeID] = append(c.Elsewhere[exchangeID], note)
		}
		return Key{}, false
	}
	return Key{AccountID: account, Coin: c.Coin(exchangeID, symbol)}, true
}

func (c *collector) change(k Key, f func(*Need)) {
	n := c.Accounts[k]
	f(&n)
	c.Accounts[k] = n
}

func (c *collector) unknown(k Key, why string) {
	c.change(k, func(n *Need) {
		if !slices.Contains(n.Unknown, why) {
			n.Unknown = append(n.Unknown, why)
		}
	})
}

// position counts what one leg of a position holds. A position that is still
// opening counts what it is meant to hold, when that is more.
func (c *collector) position(p domain.Position, l leg) {
	what := "the position of " + p.Symbol
	opening := p.Status == domain.PositionStatusPending || p.Status == domain.PositionStatusOpening
	if !l.held.IsPositive() && !opening {
		return
	}
	k, ok := c.at(l.exchange, l.credential, p.Symbol, what)
	if !ok {
		return
	}
	held := l.collateral
	if !held.IsPositive() {
		held = l.initial
	}
	if opening {
		meant, why := c.margin(l.exchange, p.Symbol, p.SizeType, p.RequestedSize, p.Leverage)
		if why != "" {
			c.unknown(k, what+" is opening: "+why)
			return
		}
		held = decimal.Max(held, meant)
	} else if !held.IsPositive() {
		c.unknown(k, what+": its margin on "+l.exchange+" has not been read")
		return
	}
	c.change(k, func(n *Need) { n.Positions = n.Positions.Add(held) })
}

// planned counts the margin a size still to be opened would use on one leg.
func (c *collector) planned(exchangeID, credentialID, symbol string, sizeType domain.SizeType, size decimal.Decimal, leverage int, what string) {
	if !size.IsPositive() {
		return
	}
	k, ok := c.at(exchangeID, credentialID, symbol, what)
	if !ok {
		return
	}
	margin, why := c.margin(exchangeID, symbol, sizeType, size, leverage)
	if why != "" {
		c.unknown(k, what+": "+why)
		return
	}
	c.change(k, func(n *Need) { n.Planned = n.Planned.Add(margin) })
}

// margin is what a leg of this size takes at the leverage: a size in money is
// each leg's value, and one in base units is valued at a recent price.
func (c *collector) margin(exchangeID, symbol string, sizeType domain.SizeType, size decimal.Decimal, leverage int) (decimal.Decimal, string) {
	value := size
	if sizeType == domain.SizeTypeQuantity {
		price, ok := c.Price(exchangeID, symbol)
		if !ok || !price.IsPositive() {
			return decimal.Zero, fmt.Sprintf("there is no price of %s on %s", symbol, exchangeID)
		}
		value = size.Mul(price)
	}
	return value.Div(decimal.NewFromInt(int64(max(leverage, 1)))), ""
}

// Buffered is the need with a user's buffer on top: the larger of a fixed amount
// and a percentage of the margin.
func Buffered(margin, amount, pct decimal.Decimal) decimal.Decimal {
	return margin.Add(decimal.Max(amount, margin.Mul(pct).Div(decimal.NewFromInt(100))))
}
