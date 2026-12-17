// What the adapter makes of the replies OKX gave the test account in a passing
// run of the private integration test (testdata/private/recorded, issue #73).
// They are of one market, BCH-USDT-SWAP, whose instrument record is in
// testdata/private/recorded_markets.json.

package okx

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	bch = "BCH/USDT:USDT"

	// The two orders of the run, by OKX's IDs and by ours.
	openedID, openedClientID = "4173712929476243457", "ga4a117eac98513191908d636172fb0e"
	closedID, closedClientID = "4173712987223420930", "g6cbd1b34ef12de8bdc1e6261071c28f"
)

func recordedClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	c, v := privateClient(t)
	v.Reply("GET www.okx.com/api/v5/public/instruments", 200, privatetest.Encode(t, map[string]any{
		"code": "0", "msg": "", "data": privatetest.RawMarkets(t, "testdata/private/recorded_markets.json"),
	}))
	return c, v
}

// The venue also lists the market's empty cross margin position, which is not it.
func TestRecordedOpenPosition(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routePositions, "FetchPosition_open__GET_api_v5_account_positions")

	p, err := c.FetchPosition(context.Background(), bch)
	if err != nil || p == nil {
		t.Fatalf("got %v, %v", p, err)
	}
	for field, got := range map[string][2]string{
		"symbol":      {p.Symbol, bch},
		"side":        {string(p.Side), string(domain.PositionSideLong)},
		"contracts":   {p.Contracts.String(), "0.3"},
		"entry price": {p.EntryPrice.String(), "186.82"},
		"mark price":  {p.MarkPrice.String(), "186.81"},
		"leverage":    {p.Leverage.String(), "2"},
		"margin mode": {p.MarginMode, "isolated"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// OKX lists a market that was traded and holds nothing as a row of size zero.
func TestRecordedMarketWithNothingOpen(t *testing.T) {
	for _, name := range []string{
		"FetchPosition_none_open__GET_api_v5_account_positions",
		"CloseOrder_reduce_only__GET_api_v5_account_positions",
	} {
		c, v := recordedClient(t)
		v.Recording(routePositions, name)
		if p, err := c.FetchPosition(context.Background(), bch); err != nil || p != nil {
			t.Errorf("%s: got %+v, %v, want no position", name, p, err)
		}
	}
}

func TestRecordedPositionList(t *testing.T) {
	for name, want := range map[string]int{
		"FetchPositions_flat_at_start__GET_api_v5_account_positions": 0,
		"FetchPositions_open__GET_api_v5_account_positions":          1,
		"flat_at_end__GET_api_v5_account_positions":                  0,
	} {
		c, v := recordedClient(t)
		v.Recording(routePositions, name)
		open, err := c.FetchPositions(context.Background())
		if err != nil || len(open) != want {
			t.Errorf("%s: %d positions, %v, want %d", name, len(open), err, want)
		}
	}
}

func TestRecordedOrderReplies(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routePlace, "CreateOrder_market__POST_api_v5_trade_batch-orders")
	o, err := c.CreateMarketOrder(context.Background(), bch, domain.OrderSideBuy, 0.3, openedClientID)
	if err != nil || o.ExchangeOrderID != openedID || o.ClientOrderID != openedClientID {
		t.Errorf("open = %+v, %v", o, err)
	}

	v.Recording(routePlace, "CloseOrder_reduce_only__POST_api_v5_trade_batch-orders")
	o, err = c.CloseMarketOrder(context.Background(), bch, domain.OrderSideSell, 0.3, closedClientID)
	if err != nil || o.ExchangeOrderID != closedID || o.ClientOrderID != closedClientID {
		t.Errorf("close = %+v, %v", o, err)
	}

	v.Recording(routePositions, "CloseOrder_nothing_to_close__GET_api_v5_account_positions")
	v.Recording(routePlace, "CloseOrder_nothing_to_close__POST_api_v5_trade_batch-orders")
	_, err = c.CloseMarketOrder(context.Background(), bch, domain.OrderSideSell, 0.3, closedClientID)
	if !errors.Is(err, base.ErrPositionAlreadyClosed) {
		t.Errorf("a close with nothing to close = %v, want ErrPositionAlreadyClosed", err)
	}
}

func TestRecordedFilledOrder(t *testing.T) {
	for name, read := range map[string]func(*Client) (*domain.ExchangeOrder, error){
		"FetchOrder_by_id__GET_api_v5_trade_order": func(c *Client) (*domain.ExchangeOrder, error) {
			return c.FetchOrder(context.Background(), openedID, bch)
		},
		"FetchOrderByClientID__GET_api_v5_trade_order": func(c *Client) (*domain.ExchangeOrder, error) {
			return c.FetchOrderByClientID(context.Background(), openedClientID, bch)
		},
	} {
		c, v := recordedClient(t)
		v.Recording(routeRead, name)
		o, err := read(c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for field, got := range map[string][2]string{
			"order ID":        {o.ExchangeOrderID, openedID},
			"client order ID": {o.ClientOrderID, openedClientID},
			"symbol":          {o.Symbol, bch},
			"side":            {string(o.Side), string(domain.OrderSideBuy)},
			"filled":          {o.FilledQty.String(), "0.3"},
			"average price":   {o.AveragePrice.String(), "186.82"},
		} {
			if got[0] != got[1] {
				t.Errorf("%s: %s: got %q, want %q", name, field, got[0], got[1])
			}
		}
	}
}

func TestRecordedUnknownOrder(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeRead, "FetchOrderByClientID_unknown__GET_api_v5_trade_order")

	if _, err := c.FetchOrderByClientID(context.Background(), openedClientID, bch); !errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("got %v, want ErrOrderNotFound", err)
	}
}

func TestRecordedTrades(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording("GET www.okx.com/api/v5/trade/fills-history", "FetchTrades__GET_api_v5_trade_fills-history")

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: bch, OrderID: closedID})
	if err != nil || len(trades) != 1 {
		t.Fatalf("got %d trades, %v, want 1", len(trades), err)
	}
	tr := trades[0]
	for field, got := range map[string][2]string{
		"trade ID":     {tr.ID, "365190104"},
		"order ID":     {tr.OrderID, closedID},
		"symbol":       {tr.Symbol, bch},
		"side":         {string(tr.Side), string(domain.OrderSideSell)},
		"price":        {tr.Price.String(), "186.81"},
		"amount":       {tr.Amount.String(), "0.3"},
		"fee":          {tr.FeeCost.String(), "0.00280215"},
		"fee currency": {tr.FeeCurrency, "USDT"},
		"liquidity":    {tr.Liquidity, "taker"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// The recording's balance changes are placeholders, so they are not checked.
func TestRecordedLedger(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording("GET www.okx.com/api/v5/account/bills", "FetchLedger__GET_api_v5_account_bills")

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil || len(page.Entries) != 3 {
		t.Fatalf("got %d rows, %v, want 3", len(page.Entries), err)
	}
	byKey := map[string]base.LedgerEntry{}
	for _, e := range page.Entries {
		byKey[e.Key] = e
	}
	for key, want := range map[string]struct{ kind, order, pnl, fee string }{
		"4173712929476243460": {"2", openedID, "0", "-0.0028023"},
		"4173712987256975362": {"2", closedID, "-0.0003", "-0.00280215"},
		"4173712970479759361": {"6", "", "0", "0"}, // the margin added to the position
	} {
		e, ok := byKey[key]
		if !ok {
			t.Errorf("no row %s", key)
			continue
		}
		if e.Symbol != bch || e.Currency != "USDT" || e.Type != want.kind || e.OrderID != want.order ||
			e.Timestamp.IsZero() || e.PricePnL.String() != want.pnl || e.Fee.String() != want.fee || !e.Funding.IsZero() {
			t.Errorf("row %s: %+v", key, e)
		}
	}
}

// The account's amounts are placeholders: what is checked is that the reply is
// read.
func TestRecordedBalance(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording("GET www.okx.com/api/v5/account/balance", "FetchBalance__GET_api_v5_account_balance")

	balances, err := c.FetchBalance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range balances {
		if b.Currency == "USDT" && b.Total.IsPositive() {
			return
		}
	}
	t.Errorf("no USDT balance in %+v", balances)
}

func TestRecordedMarginReplies(t *testing.T) {
	for _, name := range []string{
		"SetMarginMode__POST_api_v5_account_set-leverage",
		"SetMarginMode_already_set__POST_api_v5_account_set-leverage",
	} {
		c, v := recordedClient(t)
		v.Recording(routeLeverage, name)
		if err := c.SetMarginMode(context.Background(), bch, "isolated", 2); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	c, v := recordedClient(t)
	v.Recording(routePositions, "FetchPosition_open__GET_api_v5_account_positions")
	v.Recording(routeMargin, "TransferIsolatedMargin_add__POST_api_v5_account_position_margin-balance")
	if err := c.TransferIsolatedMargin(context.Background(), bch, domain.PositionSideLong, 0.5); err != nil {
		t.Errorf("add margin: %v", err)
	}
}

func TestRecordedFundingHistoryOfAnAccountThatWasPaidNone(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording("GET www.okx.com/api/v5/account/bills-archive", "FetchFundingHistory__GET_api_v5_account_bills-archive")

	payments, err := c.fetchFundingHistory(context.Background())
	if err != nil || len(payments) != 0 {
		t.Errorf("got %v, %v, want none", payments, err)
	}
}

// A real liquidation (issue #221): a DOGE short on a throwaway account at 50x,
// taken by OKX on 2026-12-17. Its fill has subType 106, "liquidation buy", an
// empty execType and a negative trade ID.
func TestRecordedLiquidation(t *testing.T) {
	const doge = "DOGE/USDT:USDT"
	c, v := privateClient(t)
	v.Reply("GET www.okx.com/api/v5/public/instruments", 200, privatetest.Encode(t, map[string]any{
		"code": "0", "msg": "", "data": privatetest.RawMarkets(t, "testdata/private/liquidated_markets.json"),
	}))
	v.Recording("GET www.okx.com/api/v5/trade/fills-history", "FetchTrades_liquidated__GET_api_v5_trade_fills-history")

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: doge, Since: time.UnixMilli(1797463758580)})
	if err != nil || len(trades) != 2 {
		t.Fatalf("got %d trades, %v, want 2", len(trades), err)
	}
	for _, tr := range trades {
		switch tr.Side {
		case domain.OrderSideSell:
			if tr.Forced != "" {
				t.Errorf("the open is marked %q", tr.Forced)
			}
		default:
			if tr.Forced != domain.ForcedLiquidation || tr.ID != "-4193194373288984580" ||
				tr.OrderID != "4193194373319684099" || tr.Price.String() != "0.0445" || tr.Amount.String() != "0.01" {
				t.Errorf("the liquidation = %+v", tr)
			}
		}
	}
}
