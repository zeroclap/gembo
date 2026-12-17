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
	"github.com/zeroclap/gembo/internal/pkg/reconcile/reconciletest"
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

// Binance's trade list does not say which orders it made itself, so every trade
// of a symbol is read beside its force orders (issue #221). The rows are shaped
// as Binance documents them; TestRecordedLiquidation reads a real liquidation.
func TestPrivateFetchTradesMarksWhatTheVenueClosed(t *testing.T) {
	const trades, forced = "GET fapi.binance.com/fapi/v1/userTrades", "GET fapi.binance.com/fapi/v1/forceOrders"
	c, v := privateClient(t)
	now := time.Now().Add(-time.Hour).UnixMilli()
	at := strconv.FormatInt(now, 10)
	// Binance's order IDs are numbers, and can be long ones.
	const hand, liquidated, deleveraged = "700", "8389765681928394017", "8389765681928394113"
	var rows []string
	for i, order := range []string{hand, liquidated, deleveraged} {
		rows = append(rows, `{"symbol":"BTCUSDT","id":`+strconv.Itoa(101+i)+`,"orderId":`+order+
			`,"side":"SELL","positionSide":"BOTH","price":"95000","qty":"0.001","quoteQty":"95","realizedPnl":"0",`+
			`"commission":"0.038","commissionAsset":"USDT","buyer":false,"maker":false,"time":`+at+`}`)
	}
	v.Reply(trades, 200, "["+strings.Join(rows, ",")+"]")
	v.Handle(forced, func(r privatetest.Request) (int, string) {
		order, clientID := liquidated, "autoclose-1596107620040000020"
		if r.Query.Get("autoCloseType") == "ADL" {
			order, clientID = deleveraged, "adl_autoclose"
		}
		return 200, `[{"orderId":` + order + `,"symbol":"BTCUSDT","status":"FILLED","clientOrderId":"` + clientID +
			`","price":"95000","avgPrice":"95000","origQty":"0.001","executedQty":"0.001","side":"SELL","time":` + at +
			`,"updateTime":` + at + `}]`
	})
	since := time.Now().Add(-2 * time.Hour)

	got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: since})
	if err != nil {
		t.Fatal(err)
	}

	var kinds []string
	for _, r := range v.Sent(forced) {
		kinds = append(kinds, r.Query.Get("autoCloseType"))
		if r.Query.Get("symbol") != "BTCUSDT" || r.Query.Get("limit") != "100" ||
			r.Query.Get("startTime") != strconv.FormatInt(since.UnixMilli(), 10) {
			t.Errorf("query = %s", r.Query.Encode())
		}
	}
	if strings.Join(kinds, ",") != "LIQUIDATION,ADL" {
		t.Errorf("force orders asked for %v", kinds)
	}
	want := []domain.ForcedClose{"", domain.ForcedLiquidation, domain.ForcedADL}
	if len(got) != len(want) {
		t.Fatalf("got %d trades, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Forced != want[i] {
			t.Errorf("trade %s of order %s: forced %q, want %q", got[i].ID, got[i].OrderID, got[i].Forced, want[i])
		}
	}
}

// One order's trades, and a symbol with none, need no force order list; a list
// that cannot be read is not taken as an empty one.
func TestPrivateFetchTradesAndTheForceOrders(t *testing.T) {
	const trades, forced = "GET fapi.binance.com/fapi/v1/userTrades", "GET fapi.binance.com/fapi/v1/forceOrders"
	c, v := privateClient(t)

	v.Reply(trades, 200, "[]")
	if got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc}); err != nil || len(got) != 0 {
		t.Fatalf("no trades: %v, %v", got, err)
	}
	// One order's: user_trades.json, and no other route is served.
	v.File(trades, "user_trades.json")
	if _, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "700"}); err != nil {
		t.Fatal(err)
	}
	if n := len(v.Sent(forced)); n != 0 {
		t.Errorf("force orders were asked for %d times", n)
	}

	v.Reply(forced, 400, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`)
	if _, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc}); err == nil {
		t.Fatal("trades were returned without the force orders")
	}
}

func TestPrivateFetchLedger(t *testing.T) {
	const route = "GET fapi.binance.com/fapi/v1/income"
	c, v := privateClient(t)
	v.File(route, "income.json")
	since := time.Now().Add(-2 * time.Hour)
	until := time.Now()

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: since, Until: until})
	if err != nil {
		t.Fatal(err)
	}

	q := v.Only(route).Query
	for key, want := range map[string]string{
		"limit": "1000", "startTime": strconv.FormatInt(since.UnixMilli(), 10), "endTime": strconv.FormatInt(until.UnixMilli(), 10),
	} {
		if got := q.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if page.Full || len(page.Entries) != 6 {
		t.Fatalf("page = %d entries, full %v, want 6 and not full", len(page.Entries), page.Full)
	}

	// The rows share one time, so they are found by their transaction.
	byType := map[string][]base.LedgerEntry{}
	for _, e := range page.Entries {
		byType[e.Type] = append(byType[e.Type], e)
	}
	if len(byType["COMMISSION"]) != 3 {
		t.Fatalf("commissions = %+v", byType["COMMISSION"])
	}
	for _, e := range byType["COMMISSION"] {
		// Binance's income is signed: a commission paid is negative and a rebate
		// positive, and the row is in the currency it was charged in.
		wantFee, wantCurrency := map[string][2]string{"101": {"-0.038", "USDT"}, "102": {"-0.0003", "BNB"}, "103": {"0.0095", "USDT"}}[e.TradeID][0],
			map[string][2]string{"101": {"-0.038", "USDT"}, "102": {"-0.0003", "BNB"}, "103": {"0.0095", "USDT"}}[e.TradeID][1]
		if e.Fee.String() != wantFee || e.Change.String() != wantFee || e.Currency != wantCurrency || e.Symbol != btc ||
			!e.PricePnL.IsZero() || !e.Funding.IsZero() || !e.Other().IsZero() || e.OrderID != "" {
			t.Errorf("commission %s = %+v", e.TradeID, e)
		}
	}
	pnl := byType["REALIZED_PNL"]
	if len(pnl) != 1 || pnl[0].PricePnL.String() != "0.3" || pnl[0].TradeID != "104" || !pnl[0].Fee.IsZero() || !pnl[0].Other().IsZero() {
		t.Errorf("realized pnl = %+v", pnl)
	}
	funding := byType["FUNDING_FEE"]
	if len(funding) != 1 || funding[0].Funding.String() != "-0.0123" || funding[0].TradeID != "" || funding[0].Symbol != btc {
		t.Errorf("funding = %+v", funding)
	}
	// A transfer names no market, and none of it is a position's.
	transfer := byType["TRANSFER"]
	if len(transfer) != 1 || transfer[0].Symbol != "" || transfer[0].Other().String() != "100" {
		t.Errorf("transfer = %+v", transfer)
	}
	keys := map[string]bool{}
	for _, e := range page.Entries {
		if e.Key == "" || keys[e.Key] || len(e.Raw) == 0 || time.Since(e.Timestamp) > 2*time.Hour {
			t.Errorf("key %q (seen %v) raw %q at %s", e.Key, keys[e.Key], e.Raw, e.Timestamp)
		}
		keys[e.Key] = true
	}
}

func TestPrivateFetchLedgerSaysWhenThePageIsFull(t *testing.T) {
	const route = "GET fapi.binance.com/fapi/v1/income"
	c, v := privateClient(t)
	rows := make([]map[string]any, ledgerFetchLimit)
	for i := range rows {
		rows[i] = map[string]any{
			"symbol": "BTCUSDT", "incomeType": "COMMISSION", "income": "-0.01", "asset": "USDT",
			"time": 1700000000000 + i, "tranId": 9000 + i, "tradeId": strconv.Itoa(i),
		}
	}
	v.Reply(route, 200, privatetest.Encode(t, rows))

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Full || len(page.Entries) != ledgerFetchLimit {
		t.Fatalf("page = %d entries, full %v", len(page.Entries), page.Full)
	}
}

func TestPrivateFetchLedgerReportsAVenueError(t *testing.T) {
	const route = "GET fapi.binance.com/fapi/v1/income"
	c, v := privateClient(t)
	v.Reply(route, 400, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`)

	if _, err := c.FetchLedger(context.Background(), base.LedgerQuery{}); err == nil {
		t.Fatal("a refused read was taken as an empty ledger")
	}
}

// The recorded income history, read as a position that traded it. Binance states
// no order ID, so the rows are found by trade ID, and the funding row by the time
// the leg held its contract. One fee is paid in BNB, so it is compared in BNB.
func TestRecordedLedgerReconcilesWithItsPosition(t *testing.T) {
	c, v := privateClient(t)
	v.File("GET fapi.binance.com/fapi/v1/income", "income.json")
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: time.Now().Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	got := reconciletest.Run(t, "binance", btc, page, []reconciletest.Fill{
		{TradeID: "101", Fee: "0.038"},
		{TradeID: "102", Fee: "0.0003", FeeCurrency: "BNB"},
		{TradeID: "103", Fee: "-0.0095", Close: true},
		{TradeID: "104", Fee: "0", Close: true},
	}, "0.3", "-0.0123")

	if got.Position.Status != domain.ReconcileMatches || len(got.Position.Issues) != 0 {
		t.Fatalf("status = %s, issues = %v, want matches", got.Position.Status, got.Position.Issues)
	}
	if n := len(got.Position.Entries); n != 5 {
		t.Errorf("matched %d rows, want the 4 trades and the funding", n)
	}
	if len(got.Position.Notes) != 1 || !strings.Contains(got.Position.Notes[0], "BNB") {
		t.Errorf("notes = %v, want one about the BNB fee", got.Position.Notes)
	}
	if len(got.Unowned) != 1 || got.Unowned[0].Type != "TRANSFER" {
		t.Errorf("unowned = %+v, want the transfer", got.Unowned)
	}
}

// The account-wide read lists every open position, whatever its symbol, and
// leaves out the entries of zero contracts (issue #74).
func TestPrivateFetchPositions(t *testing.T) {
	c, v := positionClient(t)
	v.Reply(routePositionRisk, 200, "["+
		riskRow("BOTH", "-0.010", "95000", "475", "141000", "-951")+","+
		strings.Replace(riskRow("BOTH", "0", "0", "0", "0", "0"), "BTCUSDT", "SOLUSDT", 1)+
		"]")

	got, err := c.FetchPositions(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v; want the one open entry", got, err)
	}
	v.Only(routePositionRisk)
	if got[0].Symbol != btc || got[0].Side != domain.PositionSideShort || got[0].Contracts.String() != "0.01" {
		t.Errorf("got %+v", got[0])
	}
}

func TestPrivateFetchPositionsWhenFlat(t *testing.T) {
	c, v := positionClient(t)
	v.Reply(routePositionRisk, 200, `[]`)
	if got, err := c.FetchPositions(context.Background()); err != nil || len(got) != 0 {
		t.Errorf("got %+v, %v; want none", got, err)
	}
}

// A refused read is an error, never an empty list.
func TestPrivateFetchPositionsReportsAVenueError(t *testing.T) {
	c, v := positionClient(t)
	v.Reply(routePositionRisk, 401, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`)
	got, err := c.FetchPositions(context.Background())
	if err == nil || got != nil || !strings.Contains(err.Error(), "2015") {
		t.Errorf("got %+v, %v; want an error with 2015", got, err)
	}
}
