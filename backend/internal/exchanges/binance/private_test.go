// Private paths against canned replies: the requests the adapter sends and what
// it makes of the answers, with no credentials and no network. See
// internal/exchanges/base/privatetest.

package binance

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

// btc and eth are declared in merge_test.go.
const (
	routeBrackets     = "GET fapi.binance.com/fapi/v1/leverageBracket"
	routePositionRisk = "GET fapi.binance.com/fapi/v3/positionRisk"
)

func privateClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply("GET fapi.binance.com/fapi/v1/exchangeInfo", 200, privatetest.Encode(t, map[string]any{
		"timezone": "UTC", "serverTime": 1700000000000,
		"symbols": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	}))
	// With an API key CCXT also loads these two from the spot API.
	v.Reply("GET api.binance.com/sapi/v1/capital/config/getall", 200, `[]`)
	v.Reply("GET api.binance.com/sapi/v1/margin/allPairs", 200, `[]`)

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)), WithAPIKey("key"), WithSecret("secret"))
	v.Install(c.api)
	return c, v
}

// positionClient also answers what CCXT reads before and for a position.
func positionClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	c, v := privateClient(t)
	v.File(routeBrackets, "leverage_bracket.json")
	v.File(routePositionRisk, "position_risk.json")
	return c, v
}

// riskRow is one BTCUSDT entry of the position list.
func riskRow(positionSide, amount, entry, isolatedMargin, liquidation, notional string) string {
	return `{"symbol":"BTCUSDT","positionSide":"` + positionSide + `","positionAmt":"` + amount +
		`","entryPrice":"` + entry + `","markPrice":"95100","unRealizedProfit":"-1","liquidationPrice":"` + liquidation +
		`","isolatedMargin":"` + isolatedMargin + `","notional":"` + notional +
		`","isolatedWallet":"0","initialMargin":"475.5","maintMargin":"3.804","updateTime":1700000000000}`
}

func TestPrivateFetchPosition(t *testing.T) {
	c, v := positionClient(t)

	pos, err := c.FetchPosition(context.Background(), btc)
	if err != nil || pos == nil {
		t.Fatalf("got %v, %v", pos, err)
	}
	v.Only(routePositionRisk)
	for field, got := range map[string][2]string{
		"symbol":            {pos.Symbol, btc},
		"side":              {string(pos.Side), string(domain.PositionSideShort)},
		"contracts":         {pos.Contracts.String(), "0.01"},
		"entry price":       {pos.EntryPrice.String(), "95000"},
		"mark price":        {pos.MarkPrice.String(), "95100"},
		"liquidation price": {pos.LiquidationPrice.String(), "141000"},
		"unrealized pnl":    {pos.UnrealizedPnL.String(), "-1"},
		"notional":          {pos.Notional.String(), "951"},
		"margin mode":       {pos.MarginMode, "isolated"},
		"collateral":        {pos.Collateral.String(), "475"},
		// The reply states no leverage.
		"leverage": {pos.Leverage.String(), "0"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}

	// The venue lists every symbol; the one asked for is picked.
	other, err := c.FetchPosition(context.Background(), eth)
	if err != nil || other == nil || other.Symbol != eth ||
		other.Side != domain.PositionSideLong || other.Contracts.String() != "0.1" {
		t.Errorf("ETH: got %+v, %v", other, err)
	}
}

// A cross position has no isolated margin, and with enough collateral Binance
// states no liquidation price either.
func TestPrivateFetchPositionCross(t *testing.T) {
	c, v := positionClient(t)

	v.Reply(routePositionRisk, 200, "["+riskRow("BOTH", "-0.010", "95000", "0", "141000", "-951")+"]")
	pos, err := c.FetchPosition(context.Background(), btc)
	if err != nil || pos == nil {
		t.Fatalf("got %v, %v", pos, err)
	}
	// Collateral is what CCXT derives: (liquidation * (1 + 0.004) - entry) * size.
	if pos.MarginMode != "cross" || pos.Contracts.String() != "0.01" || pos.Collateral.String() != "465.64" {
		t.Errorf("got %+v", pos)
	}

	v.Reply(routePositionRisk, 200, "["+riskRow("BOTH", "0.010", "95000", "0", "0", "951")+"]")
	pos, err = c.FetchPosition(context.Background(), btc)
	if err != nil || pos == nil {
		t.Fatalf("no liquidation price: got %v, %v", pos, err)
	}
	if pos.MarginMode != "cross" || pos.Side != domain.PositionSideLong || !pos.LiquidationPrice.IsZero() {
		t.Errorf("no liquidation price: got %+v", pos)
	}
}

func TestPrivateNoPosition(t *testing.T) {
	c, v := positionClient(t)
	for name, tc := range map[string]struct{ symbol, body string }{
		"empty list":   {btc, `[]`},
		"flat entry":   {btc, "[" + riskRow("BOTH", "0.000", "0.0", "0", "0", "0") + "]"},
		"other symbol": {eth, "[" + riskRow("BOTH", "-0.010", "95000", "0", "141000", "-951") + "]"},
	} {
		v.Reply(routePositionRisk, 200, tc.body)
		if pos, err := c.FetchPosition(context.Background(), tc.symbol); err != nil || pos != nil {
			t.Errorf("%s: got %+v, %v; want no position", name, pos, err)
		}
	}
}

// A read that failed, or one that cannot be told as a single position, must not
// pass for "no position": a caller would take the leg for flat.
func TestPrivateFetchPositionErrors(t *testing.T) {
	c, v := positionClient(t)
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"refused": {401, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`, "-2015"},
		"hedge mode": {200, "[" + riskRow("LONG", "0.010", "95000", "0", "0", "951") + "," +
			riskRow("SHORT", "-0.010", "95000", "0", "141000", "-951") + "]", "more than one open position"},
	} {
		v.Reply(routePositionRisk, tc.status, tc.body)
		pos, err := c.FetchPosition(context.Background(), btc)
		if err == nil || pos != nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %+v, %v; want an error with %q", name, pos, err, tc.want)
		}
	}
}

func TestPrivateFetchTrades(t *testing.T) {
	const route = "GET fapi.binance.com/fapi/v1/userTrades"
	c, v := privateClient(t)
	v.File(route, "user_trades.json")
	since := time.Now().Add(-2 * time.Hour)

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "700", Since: since})
	if err != nil {
		t.Fatal(err)
	}

	q := v.Only(route).Query
	for key, want := range map[string]string{
		"symbol": "BTCUSDT", "orderId": "700", "limit": "1000",
		"startTime": strconv.FormatInt(since.UnixMilli(), 10),
	} {
		if got := q.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	if len(trades) != 3 {
		t.Fatalf("got %d trades, want 3: %+v", len(trades), trades)
	}
	first := trades[0]
	if first.ID != "101" || first.OrderID != "700" || first.Symbol != btc || first.Side != domain.OrderSideSell ||
		first.Liquidity != "taker" || first.FeeCurrency != "USDT" || first.Price.String() != "95000" || first.Amount.String() != "0.001" {
		t.Errorf("first trade = %+v", first)
	}
	// A taker's commission counts as paid whichever sign it is sent with; a
	// maker's keeps its sign.
	for i, want := range []string{"0.038", "0.0001", "-0.0095"} {
		if got := trades[i].FeeCost.String(); got != want {
			t.Errorf("trade %d fee = %s, want %s", i, got, want)
		}
	}
	if trades[1].FeeCurrency != "BNB" {
		t.Errorf("fee currency = %q, want BNB", trades[1].FeeCurrency)
	}
}
