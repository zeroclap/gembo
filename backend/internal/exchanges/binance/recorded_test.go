// What the adapter makes of the replies Binance gave the test account in a
// passing run of the private integration test (testdata/private/recorded, issue
// #73). They are of one market, ZECUSDT, whose instrument record is in
// testdata/private/recorded_markets.json.

package binance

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
	zec = "ZEC/USDT:USDT"

	// The two orders of the run, by Binance's IDs and by ours.
	openedID, openedClientID = "817668509958", "g23a188a002d4ad43e735e479d5a9d13"
	closedID, closedClientID = "817668510663", "g1e6ef9c5a9e7cf0418aa7dacb1b6fb9"

	routeIncome = "GET fapi.binance.com/fapi/v1/income"
)

// refused answers route with a recorded error, which Binance sends with status
// 400. The recordings keep only the body.
func refused(t *testing.T, v *privatetest.Venue, route, name string) {
	t.Helper()
	v.Reply(route, 400, privatetest.Recorded(t, name))
}

func recordedClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	c, v := privateClient(t)
	v.Reply("GET fapi.binance.com/fapi/v1/exchangeInfo", 200, privatetest.Encode(t, map[string]any{
		"timezone": "UTC", "serverTime": 1700000000000,
		"symbols": privatetest.RawMarkets(t, "testdata/private/recorded_markets.json"),
	}))
	// Cut down to the one market.
	v.Recording(routeBrackets, "FetchPositions_flat_at_start__GET_fapi_v1_leverageBracket")
	return c, v
}

func TestRecordedOpenPosition(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routePositionRisk, "FetchPosition_open__GET_fapi_v3_positionRisk")
	v.Recording("GET fapi.binance.com/fapi/v1/symbolConfig", "SetMarginMode_in_force__GET_fapi_v1_symbolConfig")

	p, err := c.FetchPosition(context.Background(), zec)
	if err != nil || p == nil {
		t.Fatalf("got %v, %v", p, err)
	}
	for field, got := range map[string][2]string{
		"symbol":            {p.Symbol, zec},
		"side":              {string(p.Side), string(domain.PositionSideLong)},
		"contracts":         {p.Contracts.String(), "0.007"},
		"entry price":       {p.EntryPrice.String(), "795.19"},
		"mark price":        {p.MarkPrice.String(), "794.98404216"},
		"liquidation price": {p.LiquidationPrice.String(), "401.80468543"},
		"unrealized pnl":    {p.UnrealizedPnL.String(), "-0.0014417"},
		"margin mode":       {p.MarginMode, "isolated"},
		// The reply states no leverage: the symbol's configuration has it.
		"leverage": {p.Leverage.String(), "0"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}

	mode, leverage, err := c.PositionSettings(context.Background(), *p)
	if err != nil || mode != "isolated" || leverage.String() != "2" {
		t.Errorf("settings = %q at %s, %v, want isolated at 2", mode, leverage, err)
	}
}

func TestRecordedMarketWithNothingOpen(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routePositionRisk, "FetchPosition_none_open__GET_fapi_v3_positionRisk")
	if p, err := c.FetchPosition(context.Background(), zec); err != nil || p != nil {
		t.Errorf("got %+v, %v, want no position", p, err)
	}
}

func TestRecordedPositionList(t *testing.T) {
	for name, want := range map[string]int{
		"FetchPositions_flat_at_start__GET_fapi_v3_positionRisk": 0,
		"FetchPositions_open__GET_fapi_v3_positionRisk":          1,
		"flat_at_end__GET_fapi_v3_positionRisk":                  0,
	} {
		c, v := recordedClient(t)
		v.Recording(routePositionRisk, name)
		open, err := c.FetchPositions(context.Background())
		if err != nil || len(open) != want {
			t.Errorf("%s: %d positions, %v, want %d", name, len(open), err, want)
		}
	}
}

func TestRecordedOrderReplies(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routePlace, "CreateOrder_market__POST_fapi_v1_order")
	o, err := c.CreateMarketOrder(context.Background(), zec, domain.OrderSideBuy, 0.007, openedClientID)
	if err != nil || o.ExchangeOrderID != openedID || o.ClientOrderID != openedClientID {
		t.Errorf("open = %+v, %v", o, err)
	}

	v.Recording(routePlace, "CloseOrder_reduce_only__POST_fapi_v1_order")
	o, err = c.CloseMarketOrder(context.Background(), zec, domain.OrderSideSell, 0.007, closedClientID)
	if err != nil || o.ExchangeOrderID != closedID || o.ClientOrderID != closedClientID {
		t.Errorf("close = %+v, %v", o, err)
	}

	refused(t, v, routePlace, "CloseOrder_nothing_to_close__POST_fapi_v1_order")
	_, err = c.CloseMarketOrder(context.Background(), zec, domain.OrderSideSell, 0.007, closedClientID)
	if !errors.Is(err, base.ErrPositionAlreadyClosed) {
		t.Errorf("a close with nothing to close = %v, want ErrPositionAlreadyClosed", err)
	}
}

func TestRecordedFilledOrder(t *testing.T) {
	for name, read := range map[string]func(*Client) (*domain.ExchangeOrder, error){
		"FetchOrder_by_id__GET_fapi_v1_order": func(c *Client) (*domain.ExchangeOrder, error) {
			return c.FetchOrder(context.Background(), openedID, zec)
		},
		"FetchOrderByClientID__GET_fapi_v1_order": func(c *Client) (*domain.ExchangeOrder, error) {
			return c.FetchOrderByClientID(context.Background(), openedClientID, zec)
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
			"symbol":          {o.Symbol, zec},
			"side":            {string(o.Side), string(domain.OrderSideBuy)},
			"filled":          {o.FilledQty.String(), "0.007"},
			"average price":   {o.AveragePrice.String(), "795.19"},
		} {
			if got[0] != got[1] {
				t.Errorf("%s: %s: got %q, want %q", name, field, got[0], got[1])
			}
		}
	}
}

func TestRecordedUnknownOrder(t *testing.T) {
	c, v := recordedClient(t)
	refused(t, v, routeRead, "FetchOrderByClientID_unknown__GET_fapi_v1_order")

	if _, err := c.FetchOrderByClientID(context.Background(), openedClientID, zec); !errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("got %v, want ErrOrderNotFound", err)
	}
}

func TestRecordedTrades(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording("GET fapi.binance.com/fapi/v1/userTrades", "FetchTrades__GET_fapi_v1_userTrades")

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: zec, OrderID: closedID})
	if err != nil || len(trades) != 1 {
		t.Fatalf("got %d trades, %v, want 1", len(trades), err)
	}
	tr := trades[0]
	for field, got := range map[string][2]string{
		"trade ID":     {tr.ID, "1988676267"},
		"order ID":     {tr.OrderID, closedID},
		"symbol":       {tr.Symbol, zec},
		"side":         {string(tr.Side), string(domain.OrderSideSell)},
		"price":        {tr.Price.String(), "795.2"},
		"amount":       {tr.Amount.String(), "0.007"},
		"fee":          {tr.FeeCost.String(), "0.0027832"},
		"fee currency": {tr.FeeCurrency, "USDT"},
		"liquidity":    {tr.Liquidity, "taker"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

func TestRecordedLedger(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeIncome, "FetchLedger__GET_fapi_v1_income")

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil || len(page.Entries) != 3 {
		t.Fatalf("got %d rows, %v, want 3", len(page.Entries), err)
	}
	// A row is one kind of movement of one trade.
	got := map[string]base.LedgerEntry{}
	for _, e := range page.Entries {
		got[e.Type+" "+e.TradeID] = e
	}
	for row, want := range map[string]struct{ change, pnl, fee string }{
		"COMMISSION 1988676254":   {"-0.00278316", "0", "-0.00278316"},
		"REALIZED_PNL 1988676267": {"0.00006999", "0.00006999", "0"},
		"COMMISSION 1988676267":   {"-0.0027832", "0", "-0.0027832"},
	} {
		e, ok := got[row]
		if !ok {
			t.Errorf("no row %s", row)
			continue
		}
		if e.Symbol != zec || e.Currency != "USDT" || e.Key == "" || e.Timestamp.IsZero() ||
			e.Change.String() != want.change || e.PricePnL.String() != want.pnl || e.Fee.String() != want.fee || !e.Funding.IsZero() {
			t.Errorf("%s: %+v", row, e)
		}
	}
}

// The account's amounts are placeholders: what is checked is that the reply is
// read.
func TestRecordedBalance(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording("GET fapi.binance.com/fapi/v3/account", "FetchBalance__GET_fapi_v3_account")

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
	for name, marginType := range map[string]func(*privatetest.Venue){
		"changed": func(v *privatetest.Venue) {
			v.Recording(routeMarginType, "SetMarginMode__POST_fapi_v1_marginType")
		},
		"already set": func(v *privatetest.Venue) {
			refused(t, v, routeMarginType, "SetMarginMode_already_set__POST_fapi_v1_marginType")
		},
	} {
		c, v := recordedClient(t)
		marginType(v)
		v.Recording(routeLeverage, "SetMarginMode__POST_fapi_v1_leverage")
		if err := c.SetMarginMode(context.Background(), zec, "isolated", 2); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	c, v := recordedClient(t)
	v.Recording(routePositionMargin, "TransferIsolatedMargin_add__POST_fapi_v1_positionMargin")
	if err := c.TransferIsolatedMargin(context.Background(), zec, domain.PositionSideLong, 0.5); err != nil {
		t.Errorf("add margin: %v", err)
	}
}

func TestRecordedFundingHistoryOfAnAccountThatWasPaidNone(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeIncome, "FetchFundingHistory__GET_fapi_v1_income")

	payments, err := c.fetchFundingHistory(context.Background())
	if err != nil || len(payments) != 0 {
		t.Errorf("got %v, %v, want none", payments, err)
	}
}

// A real liquidation (issue #221): a DOGE short on a main account at 75x, taken
// by Binance on 2026-12-17. The trade list does not say so. The order is in
// forceOrders as a reduce-only IOC limit named autoclose-..., which the trade's
// order ID matches.
func TestRecordedLiquidation(t *testing.T) {
	const doge = "DOGE/USDT:USDT"
	c, v := privateClient(t)
	v.Reply("GET fapi.binance.com/fapi/v1/exchangeInfo", 200, privatetest.Encode(t, map[string]any{
		"timezone": "UTC", "serverTime": 1700000000000,
		"symbols": privatetest.RawMarkets(t, "testdata/private/liquidated_markets.json"),
	}))
	v.Recording("GET fapi.binance.com/fapi/v1/userTrades", "FetchTrades_liquidated__GET_fapi_v1_userTrades")
	v.Handle("GET fapi.binance.com/fapi/v1/forceOrders", func(r privatetest.Request) (int, string) {
		if r.Query.Get("autoCloseType") == "LIQUIDATION" {
			return 200, privatetest.Recorded(t, "FetchTrades_liquidated__GET_fapi_v1_forceOrders")
		}
		return 200, "[]"
	})

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: doge, Since: time.UnixMilli(1797515221980)})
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
			if tr.Forced != domain.ForcedLiquidation || tr.ID != "3569607236" || tr.OrderID != "107710358253" ||
				tr.Price.String() != "0.04616" || tr.Amount.String() != "121" {
				t.Errorf("the liquidation = %+v", tr)
			}
		}
	}
}
