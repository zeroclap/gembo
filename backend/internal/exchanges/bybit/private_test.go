package bybit

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const (
	btc             = "BTC/USDT:USDT"
	routeExecutions = "GET api.bybit.com/v5/execution/list"
)

// privateClient is a client whose markets CCXT loads from the recorded ones and
// whose requests are answered by canned replies.
func privateClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply("GET api.bybit.com/v5/market/instruments-info", 200, privatetest.Encode(t, map[string]any{
		"retCode": 0, "retMsg": "OK",
		"result": map[string]any{
			"category": "linear", "nextPageCursor": "",
			"list": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
		},
		"time": 1700000000000,
	}))
	// With an API key CCXT also asks for the currencies.
	v.Reply("GET api.bybit.com/v5/asset/coin/query-info", 200, `{"retCode":0,"retMsg":"","result":{"rows":[]}}`)

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)), WithAPIKey("key"), WithSecret("secret"))
	v.Install(c.api)
	return c, v
}

func TestPrivateFetchTrades(t *testing.T) {
	c, v := privateClient(t)
	v.File(routeExecutions, "executions.json")
	since := time.Now().Add(-2 * time.Hour)

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "order-1", Since: since})
	if err != nil {
		t.Fatal(err)
	}

	q := v.Only(routeExecutions).Query
	for key, want := range map[string]string{
		"category": "linear", "symbol": "BTCUSDT", "orderId": "order-1", "limit": "100",
		"startTime": strconv.FormatInt(since.UnixMilli(), 10),
	} {
		if got := q.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	if len(trades) != 2 {
		t.Fatalf("got %d trades, want 2: %+v", len(trades), trades)
	}
	taker, maker := trades[0], trades[1]
	if taker.ID != "exec-1" || taker.OrderID != "order-1" || taker.Symbol != btc || taker.Side != domain.OrderSideBuy {
		t.Errorf("first trade = %+v", taker)
	}
	for what, got := range map[string][2]decimal.Decimal{
		"price":        {taker.Price, decimal.RequireFromString("95000")},
		"amount":       {taker.Amount, decimal.RequireFromString("0.001")},
		"taker fee":    {taker.FeeCost, decimal.RequireFromString("0.05225")},
		"maker rebate": {maker.FeeCost, decimal.RequireFromString("-0.019")},
	} {
		if !got[0].Equal(got[1]) {
			t.Errorf("%s = %s, want %s", what, got[0], got[1])
		}
	}
	// Bybit states no fee coin here: a linear contract's is its settle currency.
	if taker.FeeCurrency != "USDT" || taker.Liquidity != "taker" || maker.Liquidity != "maker" {
		t.Errorf("fee currency %q, liquidity %q and %q", taker.FeeCurrency, taker.Liquidity, maker.Liquidity)
	}
	if time.Since(taker.Timestamp) > 2*time.Hour || len(taker.Raw) == 0 {
		t.Errorf("timestamp %s raw %q", taker.Timestamp, taker.Raw)
	}
}

func TestPrivateFetchTradesReportsAVenueError(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeExecutions, 200, `{"retCode":10004,"retMsg":"error sign!","result":{},"time":1700000000000}`)

	if _, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc}); err == nil {
		t.Fatal("a refused read was taken as no trades")
	}
}
