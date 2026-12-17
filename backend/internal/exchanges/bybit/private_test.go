package bybit

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/pkg/reconcile/reconciletest"
)

// btc and privateClient are declared in orders_test.go.
const routeExecutions = "GET api.bybit.com/v5/execution/list"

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

// Every trade of a symbol includes what Bybit closed itself, which CCXT asks for
// only when told to, and says which trades those are (issue #221). The values are
// the ones Bybit documents; TestRecordedLiquidation reads a real liquidation.
func TestPrivateFetchTradesMarksWhatTheVenueClosed(t *testing.T) {
	c, v := privateClient(t)
	start := time.Now().Add(-time.Hour).UnixMilli()
	row := func(id, execType, createType string, after int64) string {
		return `{"symbol":"BTCUSDT","orderId":"o-` + id + `","execId":"` + id + `","side":"Sell","execType":"` + execType +
			`","createType":"` + createType + `","execPrice":"95000","execQty":"0.001","execValue":"95","execFee":"0.05",` +
			`"isMaker":false,"execTime":"` + strconv.FormatInt(start+after, 10) + `"}`
	}
	rows := map[string][]string{
		"Trade": {row("hand", "Trade", "CreateByUser", 1), row("step", "Trade", "CreateByLiq", 3)},
		// An execution type of its own says what it is, whatever created it.
		"BustTrade": {row("bust", "BustTrade", "CreateByTakeOver_PassThrough", 4), row("bare", "BustTrade", "", 5)},
		"AdlTrade":  {row("adl", "AdlTrade", "CreateByAdl_PassThrough", 2)},
	}
	v.Handle(routeExecutions, func(r privatetest.Request) (int, string) {
		return 200, `{"retCode":0,"retMsg":"OK","result":{"category":"linear","nextPageCursor":"","list":[` +
			strings.Join(rows[r.Query.Get("execType")], ",") + `]},"retExtInfo":{},"time":1700000000000}`
	})
	since := time.Now().Add(-2 * time.Hour)

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: since})
	if err != nil {
		t.Fatal(err)
	}

	var asked []string
	for _, r := range v.Sent(routeExecutions) {
		asked = append(asked, r.Query.Get("execType"))
		if r.Query.Get("symbol") != "BTCUSDT" || r.Query.Get("orderId") != "" ||
			r.Query.Get("startTime") != strconv.FormatInt(since.UnixMilli(), 10) {
			t.Errorf("query = %s", r.Query.Encode())
		}
	}
	if got := strings.Join(asked, ","); got != "Trade,BustTrade,AdlTrade" {
		t.Errorf("asked for %s", got)
	}
	var got []string
	for _, tr := range trades {
		got = append(got, tr.ID+"="+string(tr.Forced))
	}
	// Oldest first, whichever request brought them.
	want := "hand= adl=adl step=liquidation bust=liquidation bare=liquidation"
	if strings.Join(got, " ") != want {
		t.Errorf("trades = %v, want %s", got, want)
	}
}

// The venue's own trades that could not be read are not taken as none.
func TestPrivateFetchTradesNeedsTheForcedOnes(t *testing.T) {
	c, v := privateClient(t)
	v.Handle(routeExecutions, func(r privatetest.Request) (int, string) {
		if r.Query.Get("execType") == "Trade" {
			return 200, `{"retCode":0,"retMsg":"OK","result":{"category":"linear","list":[]},"retExtInfo":{},"time":1700000000000}`
		}
		return 200, `{"retCode":10001,"retMsg":"params error","result":{},"time":1700000000000}`
	})

	if _, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc}); err == nil {
		t.Fatal("trades were returned without the venue's own")
	}
}

func TestPrivateFetchTradesReportsAVenueError(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routeExecutions, 200, `{"retCode":10004,"retMsg":"error sign!","result":{},"time":1700000000000}`)

	if _, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc}); err == nil {
		t.Fatal("a refused read was taken as no trades")
	}
}

const (
	routeUserQuery      = "GET api.bybit.com/v5/user/query-api"
	routeAccountInfo    = "GET api.bybit.com/v5/account/info"
	routeTransactionLog = "GET api.bybit.com/v5/account/transaction-log"
)

// ledgerClient also answers what CCXT asks before it reads the transaction log:
// whether the account is unified.
func ledgerClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	c, v := privateClient(t)
	v.Reply(routeUserQuery, 200, `{"retCode":0,"retMsg":"","result":{"unified":0,"uta":1},"time":1700000000000}`)
	v.Reply(routeAccountInfo, 200, `{"retCode":0,"retMsg":"OK","result":{"unifiedMarginStatus":5},"time":1700000000000}`)
	return c, v
}

func TestPrivateFetchLedger(t *testing.T) {
	c, v := ledgerClient(t)
	v.File(routeTransactionLog, "transaction_log.json")
	since := time.Now().Add(-2 * time.Hour)

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: since})
	if err != nil {
		t.Fatal(err)
	}

	q := v.Only(routeTransactionLog).Query
	for key, want := range map[string]string{"limit": "50", "startTime": strconv.FormatInt(since.UnixMilli(), 10)} {
		if got := q.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if page.Full || len(page.Entries) != 6 {
		t.Fatalf("page = %d entries, full %v, want 6 and not full", len(page.Entries), page.Full)
	}

	// The rows share one time, so they are found by what they say, not by place.
	byTrade := map[string]base.LedgerEntry{}
	for _, e := range page.Entries {
		byTrade[e.TradeID] = e
	}
	for what, want := range map[string]struct {
		trade, symbol, change, pnl, funding, fee, order, client string
	}{
		"taker open":   {"exec-1", btc, "-0.05225", "0", "0", "-0.05225", "order-1", ""},
		"maker rebate": {"exec-2", btc, "0.019", "0", "0", "0.019", "order-1", ""},
		"close":        {"exec-3", btc, "0.1431", "0.3", "0", "-0.1569", "order-2", "gembo-close"},
		"funding":      {"settle-1", btc, "-0.0123", "0", "-0.0123", "0", "1700000000-8-592324-1-2", ""},
		// A spot row of the same market ID is not the perpetual.
		"spot": {"spot-exec", "BTCUSDT", "-0.01", "0", "0", "-0.01", "spot-order", ""},
	} {
		e, ok := byTrade[want.trade]
		if !ok {
			t.Errorf("%s: no row for trade %s", what, want.trade)
			continue
		}
		got := []string{e.Symbol, e.Change.String(), e.PricePnL.String(), e.Funding.String(), e.Fee.String(), e.OrderID, e.ClientOrderID, e.Currency}
		wantAll := []string{want.symbol, want.change, want.pnl, want.funding, want.fee, want.order, want.client, "USDT"}
		for i := range got {
			if got[i] != wantAll[i] {
				t.Errorf("%s: field %d = %q, want %q (%+v)", what, i, got[i], wantAll[i], e)
			}
		}
		if !e.Other().IsZero() {
			t.Errorf("%s: %s of the change is unexplained", what, e.Other())
		}
		if !strings.HasPrefix(e.Key, "sha256:") || e.Type == "" || len(e.Raw) == 0 || time.Since(e.Timestamp) > 2*time.Hour {
			t.Errorf("%s: key %q type %q raw %q at %s", what, e.Key, e.Type, e.Raw, e.Timestamp)
		}
	}
	// A transfer names no market and moves the balance with no part of a position.
	transfer := byTrade[""]
	if transfer.Type != "TRANSFER_IN" || transfer.Symbol != "" || !transfer.Other().Equal(decimal.NewFromInt(100)) {
		t.Errorf("transfer = %+v", transfer)
	}
	keys := map[string]bool{}
	for _, e := range page.Entries {
		if keys[e.Key] {
			t.Errorf("two rows share the key %s", e.Key)
		}
		keys[e.Key] = true
	}
}

func TestPrivateFetchLedgerSaysWhenThePageIsFull(t *testing.T) {
	c, v := ledgerClient(t)
	rows := make([]map[string]any, ledgerFetchLimit)
	for i := range rows {
		rows[i] = map[string]any{
			"symbol": "BTCUSDT", "side": "Buy", "funding": "", "orderLinkId": "", "orderId": "o", "fee": "0.01",
			"change": "-0.01", "cashFlow": "0", "transactionTime": strconv.Itoa(1700000000000 + i), "type": "TRADE",
			"currency": "USDT", "category": "linear", "tradeId": "t" + strconv.Itoa(i),
		}
	}
	v.Reply(routeTransactionLog, 200, privatetest.Encode(t, map[string]any{
		"retCode": 0, "retMsg": "OK", "result": map[string]any{"list": rows}, "time": 1700000000000,
	}))

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Full {
		t.Fatalf("a page of %d rows was not called full", len(page.Entries))
	}
}

func TestPrivateFetchLedgerDropsARowItCannotRead(t *testing.T) {
	c, v := ledgerClient(t)
	v.Reply(routeTransactionLog, 200, privatetest.Encode(t, map[string]any{
		"retCode": 0, "retMsg": "OK", "time": 1700000000000,
		"result": map[string]any{"list": []map[string]any{
			{"symbol": "BTCUSDT", "fee": "0.01", "change": "lots", "cashFlow": "0", "transactionTime": "1700000000000", "type": "TRADE", "currency": "USDT", "category": "linear", "tradeId": "bad"},
			{"symbol": "BTCUSDT", "fee": "0.01", "change": "-0.01", "cashFlow": "0", "transactionTime": "1700000000000", "type": "TRADE", "currency": "USDT", "category": "linear", "tradeId": "good"},
		}},
	}))
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 1 || page.Entries[0].TradeID != "good" {
		t.Fatalf("entries = %+v, want only the row that can be read", page.Entries)
	}
}

func TestPrivateFetchLedgerReportsAVenueError(t *testing.T) {
	c, v := ledgerClient(t)
	v.Reply(routeTransactionLog, 200, `{"retCode":10004,"retMsg":"error sign!","result":{},"time":1700000000000}`)

	if _, err := c.FetchLedger(context.Background(), base.LedgerQuery{}); err == nil {
		t.Fatal("a refused read was taken as an empty ledger")
	}
}

// The recorded ledger, read as a position that traded it: its trades, its fees
// and its funding agree with what Gembo recorded, and the transfer and the spot
// trade belong to no position.
func TestRecordedLedgerReconcilesWithItsPosition(t *testing.T) {
	c, v := ledgerClient(t)
	v.File(routeTransactionLog, "transaction_log.json")
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: time.Now().Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	got := reconciletest.Run(t, "bybit", btc, page, []reconciletest.Fill{
		{TradeID: "exec-1", OrderID: "order-1", Fee: "0.05225"},
		{TradeID: "exec-2", OrderID: "order-1", Fee: "-0.019"},
		{TradeID: "exec-3", OrderID: "order-2", Fee: "0.1569", Close: true},
	}, "0.3", "-0.0123")

	if got.Position.Status != domain.ReconcileMatches || len(got.Position.Issues) != 0 {
		t.Fatalf("status = %s, issues = %v, want matches", got.Position.Status, got.Position.Issues)
	}
	if n := len(got.Position.Entries); n != 4 {
		t.Errorf("matched %d rows, want the 3 trades and the settlement", n)
	}
	if len(got.Unowned) != 2 {
		t.Fatalf("unowned = %v, want the transfer and the spot trade", got.UnownedKeys())
	}
	types := map[string]bool{}
	for _, e := range got.Unowned {
		types[e.Type+"/"+e.TradeID] = true
	}
	if !types["TRANSFER_IN/"] || !types["TRADE/spot-exec"] {
		t.Errorf("unowned = %v", types)
	}
}

const routePositionList = "GET api.bybit.com/v5/position/list"

// positionRow is one entry of Bybit's position list. A symbol that is flat is
// listed with size 0 and no side.
func positionRow(symbol, side, size string) string {
	return `{"symbol":"` + symbol + `","side":"` + side + `","size":"` + size +
		`","avgPrice":"95000","markPrice":"95100","positionValue":"951","leverage":"2","tradeMode":1,` +
		`"liqPrice":"141000","unrealisedPnl":"-1","positionIdx":0,"positionStatus":"Normal",` +
		`"positionIM":"4.75","positionMM":"0.04","positionBalance":"4.74",` +
		`"createdTime":"1700000000000","updatedTime":"1700000000000"}`
}

func positionList(rows ...string) string {
	return `{"retCode":0,"retMsg":"OK","result":{"category":"linear","nextPageCursor":"","list":[` +
		strings.Join(rows, ",") + `]},"time":1700000000000}`
}

// The account-wide read lists every open position, whatever its symbol, and
// leaves out the entries of zero contracts (issue #74).
func TestPrivateFetchPositions(t *testing.T) {
	c, v := ledgerClient(t)
	v.Reply(routePositionList, 200, positionList(
		positionRow("BTCUSDT", "Sell", "0.01"),
		positionRow("ETHUSDT", "", "0"),
	))

	got, err := c.FetchPositions(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v; want the one open entry", got, err)
	}
	req := v.Only(routePositionList)
	// Asked for no symbol, the request names the settle currency instead.
	if q := req.Query; q.Get("symbol") != "" || q.Get("settleCoin") != "USDT" {
		t.Errorf("sent %v; want settleCoin=USDT and no symbol", q)
	}
	if got[0].Symbol != btc || got[0].Side != domain.PositionSideShort || got[0].Contracts.String() != "0.01" {
		t.Errorf("got %+v", got[0])
	}
}

func TestPrivateFetchPositionsWhenFlat(t *testing.T) {
	c, v := ledgerClient(t)
	v.Reply(routePositionList, 200, positionList())
	if got, err := c.FetchPositions(context.Background()); err != nil || len(got) != 0 {
		t.Errorf("got %+v, %v; want none", got, err)
	}
}

// A refused read is an error, never an empty list.
func TestPrivateFetchPositionsReportsAVenueError(t *testing.T) {
	c, v := ledgerClient(t)
	v.Reply(routePositionList, 200, `{"retCode":10004,"retMsg":"error sign!","result":{},"time":1700000000000}`)
	got, err := c.FetchPositions(context.Background())
	if err == nil || got != nil || !strings.Contains(err.Error(), "10004") {
		t.Errorf("got %+v, %v; want an error with 10004", got, err)
	}
}
