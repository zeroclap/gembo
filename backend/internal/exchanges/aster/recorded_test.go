// What the adapter makes of the replies Aster gave the test account in a passing
// run of the private integration test (testdata/private/recorded, issue #243).
// They are of one market, ZECUSDT, whose instrument record is in
// testdata/private/recorded_markets.json. The replies that list every contract
// are cut down to that one and, where it is flat or not the point, BTCUSDT.

package aster

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/pkg/reconcile/reconciletest"
)

const (
	zec = "ZEC/USDT:USDT"

	// The two orders of the run, by Aster's IDs and by ours, and their trades.
	openedID, openedClientID = "3051107797", "g03da89d5e7b437fb7b459ee2cc47f39"
	closedID, closedClientID = "3051107866", "ga0c0b39f912523920cdc7e8257a2db6"
	openedTrade, closedTrade = "13646502", "13646503"
)

// refused answers route with a recorded error, which Aster sends with status
// 400. The recordings keep only the body.
func refused(t *testing.T, v *privatetest.Venue, route, name string) {
	t.Helper()
	v.Reply(route, 400, privatetest.Recorded(t, name))
}

func recordedClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	c, v, _ := privateClient(t)
	v.Reply("GET fapi.asterdex.com/fapi/v3/exchangeInfo", 200, privatetest.Encode(t, map[string]any{
		"symbols": append(privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
			privatetest.RawMarkets(t, "testdata/private/recorded_markets.json")...),
	}))
	v.Recording(routeBrackets, "FetchPositions_flat_at_start__GET_fapi_v3_leverageBracket")
	return c, v
}

func TestRecordedOpenPosition(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeRisk, "FetchPosition_open__GET_fapi_v3_positionRisk")

	p, err := c.FetchPosition(context.Background(), zec)
	if err != nil || p == nil {
		t.Fatalf("got %v, %v", p, err)
	}
	for field, got := range map[string][2]string{
		"symbol": {p.Symbol, zec},
		// The reply says BOTH: the side is that of the amount's sign.
		"side":              {string(p.Side), string(domain.PositionSideLong)},
		"contracts":         {p.Contracts.String(), "0.007"},
		"entry price":       {p.EntryPrice.String(), "817.5"},
		"mark price":        {p.MarkPrice.String(), "817.5"},
		"liquidation price": {p.LiquidationPrice.String(), "414.89167513"},
		"collateral":        {p.Collateral.String(), "2.8618219"},
		"notional":          {p.Notional.String(), "5.7225"},
		"margin mode":       {p.MarginMode, "isolated"},
		"leverage":          {p.Leverage.String(), "2"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// A market that holds nothing is listed all the same, as a row of size zero.
func TestRecordedMarketWithNothingOpen(t *testing.T) {
	for _, name := range []string{
		"FetchPosition_none_open__GET_fapi_v3_positionRisk",
		"CloseOrder_reduce_only__GET_fapi_v3_positionRisk",
	} {
		c, v := recordedClient(t)
		v.Recording(routeRisk, name)
		if p, err := c.FetchPosition(context.Background(), zec); err != nil || p != nil {
			t.Errorf("%s: got %+v, %v, want no position", name, p, err)
		}
	}
}

func TestRecordedPositionList(t *testing.T) {
	for name, want := range map[string]int{
		"FetchPositions_flat_at_start__GET_fapi_v3_positionRisk": 0,
		"FetchPositions_open__GET_fapi_v3_positionRisk":          1,
		"flat_at_end__GET_fapi_v3_positionRisk":                  0,
	} {
		c, v := recordedClient(t)
		v.Recording(routeRisk, name)
		open, err := c.FetchPositions(context.Background())
		if err != nil || len(open) != want {
			t.Errorf("%s: %d positions, %v, want %d", name, len(open), err, want)
		}
	}
}

func TestRecordedOrderReplies(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeOrder, "CreateOrder_market__POST_fapi_v3_order")
	o, err := c.CreateMarketOrder(context.Background(), zec, domain.OrderSideBuy, 0.007, openedClientID)
	if err != nil || o.ExchangeOrderID != openedID || o.ClientOrderID != openedClientID || o.Status != "closed" {
		t.Errorf("open = %+v, %v", o, err)
	}

	v.Recording(routeOrder, "CloseOrder_reduce_only__POST_fapi_v3_order")
	o, err = c.CloseMarketOrder(context.Background(), zec, domain.OrderSideSell, 0.007, closedClientID)
	if err != nil || o.ExchangeOrderID != closedID || o.ClientOrderID != closedClientID || o.Status != "closed" {
		t.Errorf("close = %+v, %v", o, err)
	}

	refused(t, v, routeOrder, "CloseOrder_nothing_to_close__POST_fapi_v3_order")
	_, err = c.CloseMarketOrder(context.Background(), zec, domain.OrderSideSell, 0.007, closedClientID)
	if !errors.Is(err, base.ErrPositionAlreadyClosed) {
		t.Errorf("a close with nothing to close = %v, want ErrPositionAlreadyClosed", err)
	}
}

func TestRecordedFilledOrder(t *testing.T) {
	for name, read := range map[string]func(*Client) (*domain.ExchangeOrder, error){
		"FetchOrder_by_id__GET_fapi_v3_order": func(c *Client) (*domain.ExchangeOrder, error) {
			return c.FetchOrder(context.Background(), openedID, zec)
		},
		"FetchOrderByClientID__GET_fapi_v3_order": func(c *Client) (*domain.ExchangeOrder, error) {
			return c.FetchOrderByClientID(context.Background(), openedClientID, zec)
		},
	} {
		c, v := recordedClient(t)
		v.Recording(routeGetOrder, name)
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
			"average price":   {o.AveragePrice.String(), "817.5"},
		} {
			if got[0] != got[1] {
				t.Errorf("%s: %s: got %q, want %q", name, field, got[0], got[1])
			}
		}
	}
}

func TestRecordedUnknownOrder(t *testing.T) {
	c, v := recordedClient(t)
	refused(t, v, routeGetOrder, "FetchOrderByClientID_unknown__GET_fapi_v3_order")

	if _, err := c.FetchOrderByClientID(context.Background(), openedClientID, zec); !errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("got %v, want ErrOrderNotFound", err)
	}
}

func TestRecordedTradesOfOneOrder(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeTrades, "FetchTrades__GET_fapi_v3_userTrades")

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: zec, OrderID: closedID})
	if err != nil || len(trades) != 1 {
		t.Fatalf("got %d trades, %v, want 1", len(trades), err)
	}
	tr := trades[0]
	for field, got := range map[string][2]string{
		"trade ID":     {tr.ID, closedTrade},
		"order ID":     {tr.OrderID, closedID},
		"symbol":       {tr.Symbol, zec},
		"side":         {string(tr.Side), string(domain.OrderSideSell)},
		"price":        {tr.Price.String(), "817.43"},
		"amount":       {tr.Amount.String(), "0.007"},
		"fee":          {tr.FeeCost.String(), "0.0022888"},
		"fee currency": {tr.FeeCurrency, "USDT"},
		"liquidity":    {tr.Liquidity, "taker"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// Every trade of the symbol, with the venue's list of what it closed by force,
// which holds nothing.
func TestRecordedTradesOfTheSymbol(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeTrades, "FetchTrades_symbol__GET_fapi_v3_userTrades")
	v.Recording(routeForced, "FetchTrades_symbol__GET_fapi_v3_forceOrders")

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: zec, Since: time.UnixMilli(1798535000000)})
	if err != nil || len(trades) != 2 {
		t.Fatalf("got %d trades, %v, want 2", len(trades), err)
	}
	for _, tr := range trades {
		if tr.Forced != "" {
			t.Errorf("trade %s is marked %q", tr.ID, tr.Forced)
		}
	}
}

func TestRecordedLedger(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeIncome, "FetchLedger__GET_fapi_v3_income")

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
		"COMMISSION " + openedTrade:   {"-0.00228899", "0", "-0.00228899"},
		"REALIZED_PNL " + closedTrade: {"-0.00049", "-0.00049", "0"},
		"COMMISSION " + closedTrade:   {"-0.0022888", "0", "-0.0022888"},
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

	// The run's ledger explains the position its two trades make.
	res := reconciletest.Run(t, "aster", zec, page, []reconciletest.Fill{
		{TradeID: openedTrade, Fee: "0.00228899"},
		{TradeID: closedTrade, Fee: "0.0022888", Close: true},
	}, "-0.00049", "0")
	if res.Position.Status != domain.ReconcileMatches || len(res.Position.Issues) != 0 || len(res.Unowned) != 0 {
		t.Errorf("status = %s, issues = %v, unowned = %+v, want matches", res.Position.Status, res.Position.Issues, res.Unowned)
	}
}

// The account's amounts are placeholders: what is checked is that the reply is
// read.
func TestRecordedBalance(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeBalance, "FetchBalance__GET_fapi_v3_balance")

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
			v.Recording(routeMargin, "SetMarginMode__POST_fapi_v3_marginType")
		},
		"already set": func(v *privatetest.Venue) {
			refused(t, v, routeMargin, "SetMarginMode_already_set__POST_fapi_v3_marginType")
		},
	} {
		c, v := recordedClient(t)
		marginType(v)
		v.Recording(routeLeverage, "SetMarginMode__POST_fapi_v3_leverage")
		if err := c.SetMarginMode(context.Background(), zec, "isolated", 2); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	c, v := recordedClient(t)
	v.Recording(routeTransfer, "TransferIsolatedMargin_add__POST_fapi_v3_positionMargin")
	if err := c.TransferIsolatedMargin(context.Background(), zec, domain.PositionSideLong, 0.5); err != nil {
		t.Errorf("add margin: %v", err)
	}
}

func TestRecordedFundingHistoryOfAnAccountThatWasPaidNone(t *testing.T) {
	c, v := recordedClient(t)
	v.Recording(routeIncome, "FetchFundingHistory__GET_fapi_v3_income")

	payments, err := c.fetchFundingHistory(context.Background())
	if err != nil || len(payments) != 0 {
		t.Errorf("got %v, %v, want none", payments, err)
	}
}
