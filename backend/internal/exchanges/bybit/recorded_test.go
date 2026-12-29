// What the adapter makes of the replies Bybit gave the test account in a passing
// run of the private integration test (testdata/private/recorded, issue #73).
// They are of one market, VVVUSDT, whose instrument record is in
// testdata/private/recorded_markets.json.

package bybit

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
	vvv = "VVV/USDT:USDT"

	// The two orders of the run, by Bybit's IDs and by ours.
	openedID, openedLinkID = "e646dd90-b25b-4497-893e-4ab2b327d454", "g13d53c6dde6ce7f7121bd3847f5c111"
	closedID, closedLinkID = "0be514ed-8a41-47d7-a2d9-6dde0d36500e", "gbd0b5352bb8efe17545d53864b5a422"
)

func recordedClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	c, v := privateClient(t)
	v.Reply("GET api.bybit.com/v5/market/instruments-info", 200, privatetest.Encode(t, map[string]any{
		"retCode": 0, "retMsg": "OK", "time": 1700000000000,
		"result": map[string]any{
			"category": "linear", "nextPageCursor": "",
			"list": privatetest.RawMarkets(t, "testdata/private/recorded_markets.json"),
		},
	}))
	v.Recording(routeAccountInfo, "FetchBalance__GET_v5_account_info")
	return c, v
}

func TestRecordedOpenPosition(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routePositionList, "FetchPosition_open__GET_v5_position_list")

	p, err := c.FetchPosition(context.Background(), vvv)
	if err != nil || p == nil {
		t.Fatalf("got %v, %v", p, err)
	}
	for field, got := range map[string][2]string{
		"symbol":            {p.Symbol, vvv},
		"side":              {string(p.Side), string(domain.PositionSideLong)},
		"contracts":         {p.Contracts.String(), "0.22"},
		"entry price":       {p.EntryPrice.String(), "25.302"},
		"mark price":        {p.MarkPrice.String(), "25.2973"},
		"liquidation price": {p.LiquidationPrice.String(), "12.976"},
		"unrealized pnl":    {p.UnrealizedPnL.String(), "-0.001034"},
		"leverage":          {p.Leverage.String(), "2"},
		// The account states it, and the adapter puts it on the position.
		"margin mode": {p.MarginMode, "isolated"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}

	// Bybit's position states no margin mode of its own: the account has it.
	mode, leverage, err := c.PositionSettings(context.Background(), *p)
	if err != nil || mode != "isolated" || leverage.String() != "2" {
		t.Errorf("settings = %q at %s, %v, want isolated at 2", mode, leverage, err)
	}
}

// Bybit lists a market with no position as a row of size zero, both before the
// first order and after the close.
func TestRecordedMarketWithNothingOpen(t *testing.T) {
	for _, name := range []string{
		"FetchPosition_none_open__GET_v5_position_list",
		"CloseOrder_reduce_only__GET_v5_position_list",
	} {
		c, v := recordedClient(t)
		v.Recording(routePositionList, name)
		if p, err := c.FetchPosition(context.Background(), vvv); err != nil || p != nil {
			t.Errorf("%s: got %+v, %v, want no position", name, p, err)
		}
	}
}

func TestRecordedPositionList(t *testing.T) {
	for name, want := range map[string]int{
		"FetchPositions_flat_at_start__GET_v5_position_list": 0,
		"FetchPositions_open__GET_v5_position_list":          1,
		"flat_at_end__GET_v5_position_list":                  0,
	} {
		c, v := recordedClient(t)
		v.Recording(routePositionList, name)
		open, err := c.FetchPositions(context.Background())
		if err != nil || len(open) != want {
			t.Errorf("%s: %d positions, %v, want %d", name, len(open), err, want)
		}
	}
}

func TestRecordedOrderReplies(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routePlace, "CreateOrder_market__POST_v5_order_create")
	o, err := c.CreateMarketOrder(context.Background(), vvv, domain.OrderSideBuy, 0.22, openedLinkID)
	if err != nil || o.ExchangeOrderID != openedID || o.ClientOrderID != openedLinkID {
		t.Errorf("open = %+v, %v", o, err)
	}

	v.Recording(routePlace, "CloseOrder_reduce_only__POST_v5_order_create")
	o, err = c.CloseMarketOrder(context.Background(), vvv, domain.OrderSideSell, 0.22, closedLinkID)
	if err != nil || o.ExchangeOrderID != closedID || o.ClientOrderID != closedLinkID {
		t.Errorf("close = %+v, %v", o, err)
	}

	v.Recording(routePlace, "CloseOrder_nothing_to_close__POST_v5_order_create")
	_, err = c.CloseMarketOrder(context.Background(), vvv, domain.OrderSideSell, 0.22, closedLinkID)
	if !errors.Is(err, base.ErrPositionAlreadyClosed) {
		t.Errorf("a close with nothing to close = %v, want ErrPositionAlreadyClosed", err)
	}
}

func TestRecordedFilledOrder(t *testing.T) {
	for name, read := range map[string]func(*Client) (*domain.ExchangeOrder, error){
		"FetchOrder_by_id__GET_v5_order_realtime": func(c *Client) (*domain.ExchangeOrder, error) {
			return c.FetchOrder(context.Background(), openedID, vvv)
		},
		"FetchOrderByClientID__GET_v5_order_realtime": func(c *Client) (*domain.ExchangeOrder, error) {
			return c.FetchOrderByClientID(context.Background(), openedLinkID, vvv)
		},
	} {
		c, v := recordedClient(t)
		v.Recording(routeOpen, name)
		o, err := read(c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for field, got := range map[string][2]string{
			"order ID":        {o.ExchangeOrderID, openedID},
			"client order ID": {o.ClientOrderID, openedLinkID},
			"symbol":          {o.Symbol, vvv},
			"side":            {string(o.Side), string(domain.OrderSideBuy)},
			"filled":          {o.FilledQty.String(), "0.22"},
			"average price":   {o.AveragePrice.String(), "25.302"},
		} {
			if got[0] != got[1] {
				t.Errorf("%s: %s: got %q, want %q", name, field, got[0], got[1])
			}
		}
	}
}

func TestRecordedUnknownOrder(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeOpen, "FetchOrderByClientID_unknown__GET_v5_order_realtime")
	v.Recording(routeHistory, "FetchOrderByClientID_unknown__GET_v5_order_history")

	if _, err := c.FetchOrderByClientID(context.Background(), orderID, vvv); !errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("got %v, want ErrOrderNotFound", err)
	}
}

func TestRecordedTrades(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeExecutions, "FetchTrades__GET_v5_execution_list")

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: vvv, OrderID: closedID})
	if err != nil || len(trades) != 1 {
		t.Fatalf("got %d trades, %v, want 1", len(trades), err)
	}
	tr := trades[0]
	for field, got := range map[string][2]string{
		"trade ID":     {tr.ID, "cd3aa8fe-d647-58ad-ab3c-98df70a5086a"},
		"order ID":     {tr.OrderID, closedID},
		"symbol":       {tr.Symbol, vvv},
		"side":         {string(tr.Side), string(domain.OrderSideSell)},
		"price":        {tr.Price.String(), "25.295"},
		"amount":       {tr.Amount.String(), "0.22"},
		"fee":          {tr.FeeCost.String(), "0.0055649"},
		"fee currency": {tr.FeeCurrency, "USDT"},
		"liquidity":    {tr.Liquidity, "taker"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// The recording's cashFlow is a placeholder, so the price P&L is not checked.
func TestRecordedLedger(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeTransactionLog, "FetchLedger__GET_v5_account_transaction-log")

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil || len(page.Entries) != 3 {
		t.Fatalf("got %d rows, %v, want 3", len(page.Entries), err)
	}
	byTrade := map[string]base.LedgerEntry{}
	for _, e := range page.Entries {
		byTrade[e.TradeID] = e
	}
	// The open filled in two parts.
	for trade, want := range map[string]struct{ order, change, fee string }{
		"cd3aa8fe-d647-58ad-ab3c-98df70a5086a": {closedID, "-0.0071049", "-0.0055649"},
		"741146cc-79e7-5bf3-8f67-85f9dac8a3c9": {openedID, "-0.00050604", "-0.00050604"},
		"cac564df-3673-56d6-8ae9-351c58db03d3": {openedID, "-0.0050604", "-0.0050604"},
	} {
		e, ok := byTrade[trade]
		if !ok {
			t.Errorf("no row for trade %s", trade)
			continue
		}
		if e.Symbol != vvv || e.Currency != "USDT" || e.OrderID != want.order || e.Key == "" || e.Timestamp.IsZero() ||
			e.Change.String() != want.change || e.Fee.String() != want.fee || !e.Funding.IsZero() {
			t.Errorf("trade %s: %+v", trade, e)
		}
	}
}

// The account's amounts are placeholders: what is checked is that the reply is
// read.
func TestRecordedBalance(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording("GET api.bybit.com/v5/account/wallet-balance", "FetchBalance__GET_v5_account_wallet-balance")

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
	for _, leverage := range []string{
		"SetMarginMode__POST_v5_position_set-leverage",
		"SetMarginMode_already_set__POST_v5_position_set-leverage", // leverage not modified
	} {
		c, v := recordedClient(t)
		v.Recording(routeMarginMode, "SetMarginMode__POST_v5_account_set-margin-mode")
		v.Recording(routeLeverage, leverage)
		if err := c.SetMarginMode(context.Background(), vvv, "isolated", 2); err != nil {
			t.Errorf("%s: %v", leverage, err)
		}
	}

	c, v := recordedClient(t)
	v.Recording(routeAddMargin, "TransferIsolatedMargin_add__POST_v5_position_add-margin")
	if err := c.TransferIsolatedMargin(context.Background(), vvv, domain.PositionSideLong, 0.5); err != nil {
		t.Errorf("add margin: %v", err)
	}
}

func TestRecordedFundingHistoryOfAnAccountThatWasPaidNone(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeExecutions, "FetchFundingHistory__GET_v5_execution_list")

	payments, err := c.fetchFundingHistory(context.Background())
	if err != nil || len(payments) != 0 {
		t.Errorf("got %v, %v, want none", payments, err)
	}
}

// A real liquidation (issue #221): a DOGE long on a throwaway account at 75x,
// taken by Bybit on 2026-12-17. The venue lists it only under execType BustTrade,
// as a takeover with no orderLinkId and the same ID for order and execution; the
// list of ordinary trades, which is all CCXT asks for, holds the open alone.
func TestRecordedLiquidation(t *testing.T) {
	const doge = "DOGE/USDT:USDT"
	c, v := privateClient(t)
	v.Reply("GET api.bybit.com/v5/market/instruments-info", 200, privatetest.Encode(t, map[string]any{
		"retCode": 0, "retMsg": "OK", "time": 1700000000000,
		"result": map[string]any{
			"category": "linear", "nextPageCursor": "",
			"list": privatetest.RawMarkets(t, "testdata/private/liquidated_markets.json"),
		},
	}))
	v.Handle(routeExecutions, func(r privatetest.Request) (int, string) {
		switch r.Query.Get("execType") {
		case "Trade":
			return 200, privatetest.Recorded(t, "FetchTrades_liquidated_Trade__GET_v5_execution_list")
		case "BustTrade":
			return 200, privatetest.Recorded(t, "FetchTrades_liquidated_BustTrade__GET_v5_execution_list")
		}
		return 200, `{"retCode":0,"retMsg":"OK","result":{"nextPageCursor":"","category":"linear","list":[]},"retExtInfo":{},"time":1797496100000}`
	})

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: doge, Since: time.UnixMilli(1797495390143)})
	if err != nil || len(trades) != 2 {
		t.Fatalf("got %d trades, %v, want 2", len(trades), err)
	}
	var open, taken *base.Trade
	for i := range trades {
		if trades[i].Side == domain.OrderSideBuy {
			open = &trades[i]
		} else {
			taken = &trades[i]
		}
	}
	if open == nil || taken == nil {
		t.Fatalf("trades: %+v", trades)
	}
	if open.Forced != "" {
		t.Errorf("the open is marked %q", open.Forced)
	}
	if taken.Forced != domain.ForcedLiquidation || taken.ID != "9cd5199a-0df0-4db7-b5dd-bb765a8f3110" ||
		taken.OrderID != taken.ID || taken.Price.String() != "0.0453" || taken.Amount.String() != "120" {
		t.Errorf("the liquidation = %+v", taken)
	}
}
