// Private paths against canned replies: the requests the adapter sends and what
// it makes of the answers, with no credentials and no network. See
// internal/exchanges/base/privatetest.

package okx

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/pkg/reconcile/reconciletest"
)

const (
	btc = "BTC/USDT:USDT"

	routePositions = "GET www.okx.com/api/v5/account/positions"
)

func privateClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := privatetest.New(t)
	v.Reply("GET www.okx.com/api/v5/public/instruments", 200, privatetest.Encode(t, map[string]any{
		"code": "0", "msg": "", "data": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	}))
	v.Reply("GET www.okx.com/api/v5/asset/currencies", 200, `{"code":"0","msg":"","data":[]}`)
	// An order reads the position for its margin mode; none is open.
	v.Reply(routePositions, 200, positionList())

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithAPIKey("key"), WithSecret("secret"), WithPassphrase("passphrase"))
	v.Install(c.api)
	return c, v
}

// positionRow is one BTC-USDT-SWAP entry of the position list.
func positionRow(posSide, pos string) string {
	return `{"instType":"SWAP","instId":"BTC-USDT-SWAP","mgnMode":"cross","posSide":"` + posSide +
		`","pos":"` + pos + `","avgPx":"95000","markPx":"95100"}`
}

// positionList is OKX's reply to a position read.
func positionList(rows ...string) string {
	return `{"code":"0","msg":"","data":[` + strings.Join(rows, ",") + `]}`
}

func TestPrivateFetchPosition(t *testing.T) {
	c, v := privateClient(t)
	v.File(routePositions, "positions.json")

	pos, err := c.FetchPosition(context.Background(), btc)
	if err != nil || pos == nil {
		t.Fatalf("got %v, %v", pos, err)
	}
	if q := v.Only(routePositions).Query; q.Get("instId") != "BTC-USDT-SWAP" {
		t.Errorf("sent %v", q)
	}
	for field, got := range map[string][2]string{
		"symbol":             {pos.Symbol, btc},
		"side":               {string(pos.Side), string(domain.PositionSideShort)},
		"contracts":          {pos.Contracts.String(), "0.01"},
		"entry price":        {pos.EntryPrice.String(), "95000"},
		"mark price":         {pos.MarkPrice.String(), "95100"},
		"liquidation price":  {pos.LiquidationPrice.String(), "141000"},
		"unrealized pnl":     {pos.UnrealizedPnL.String(), "-0.01"},
		"leverage":           {pos.Leverage.String(), "2"},
		"margin mode":        {pos.MarginMode, "isolated"},
		"notional":           {pos.Notional.String(), "9.51"},
		"initial margin":     {pos.InitialMargin.String(), "4.75"},
		"maintenance margin": {pos.MaintenanceMargin.String(), "0.04"},
		"margin ratio":       {pos.MarginRatio.String(), "0.0084"},
		"collateral":         {pos.Collateral.String(), "4.74"},
	} {
		if got[0] != got[1] {
			t.Errorf("%s: got %q, want %q", field, got[0], got[1])
		}
	}
}

// With nothing open OKX answers an empty list, or a row of zero size.
func TestPrivateNoPosition(t *testing.T) {
	c, v := privateClient(t)
	for name, body := range map[string]string{
		"empty list":      positionList(),
		"flat entry":      positionList(positionRow("net", "0")),
		"both sides flat": positionList(positionRow("long", "0"), positionRow("short", "0")),
	} {
		v.Reply(routePositions, 200, body)
		if pos, err := c.FetchPosition(context.Background(), btc); err != nil || pos != nil {
			t.Errorf("%s: got %+v, %v; want no position", name, pos, err)
		}
	}
}

// A read that failed, or one that cannot be told as a single position, must not
// pass for "no position": a caller would take the leg for flat.
func TestPrivateFetchPositionErrors(t *testing.T) {
	c, v := privateClient(t)
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"refused":    {401, `{"code":"50111","msg":"Invalid OK-ACCESS-KEY"}`, "50111"},
		"hedge mode": {200, positionList(positionRow("long", "1"), positionRow("short", "1")), "more than one open position"},
	} {
		v.Reply(routePositions, tc.status, tc.body)
		pos, err := c.FetchPosition(context.Background(), btc)
		if err == nil || pos != nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %+v, %v; want an error with %q", name, pos, err, tc.want)
		}
	}
}

func TestPrivateFetchTrades(t *testing.T) {
	const route = "GET www.okx.com/api/v5/trade/fills-history"
	c, v := privateClient(t)
	v.File(route, "fills.json")
	since := time.Now().Add(-2 * time.Hour)

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "700", Since: since})
	if err != nil {
		t.Fatal(err)
	}

	q := v.Only(route).Query
	for key, want := range map[string]string{
		"instType": "SWAP", "instId": "BTC-USDT-SWAP", "ordId": "700",
		"begin": strconv.FormatInt(since.UnixMilli(), 10),
	} {
		if got := q.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	if len(trades) != 2 {
		t.Fatalf("got %d trades, want 2: %+v", len(trades), trades)
	}
	taker, maker := trades[0], trades[1]
	// The amount is in contracts, as order amounts are, and OKX's sign for a fee
	// is turned round: positive is paid.
	if taker.ID != "101" || taker.OrderID != "700" || taker.Symbol != btc || taker.Side != domain.OrderSideBuy ||
		taker.Amount.String() != "2" || taker.Price.String() != "95000" || taker.FeeCurrency != "USDT" ||
		taker.FeeCost.String() != "0.95" || taker.Liquidity != "taker" {
		t.Errorf("taker trade = %+v", taker)
	}
	if maker.FeeCost.String() != "-0.019" || maker.Liquidity != "maker" {
		t.Errorf("maker trade = %+v", maker)
	}
}

// OKX's fills say in their subType which ones it made itself (issue #221). The
// values are the ones OKX documents; TestRecordedLiquidation reads a real
// liquidation.
func TestPrivateFetchTradesMarksWhatTheVenueClosed(t *testing.T) {
	c, v := privateClient(t)
	now := strconv.FormatInt(time.Now().Add(-time.Hour).UnixMilli(), 10)
	var rows []string
	subTypes := []string{"2", "6", "100", "105", "107", "110", "125", "128", ""}
	for i, subType := range subTypes {
		id := strconv.Itoa(i + 1)
		rows = append(rows, `{"instType":"SWAP","instId":"BTC-USDT-SWAP","tradeId":"`+id+`","ordId":"70`+id+
			`","side":"sell","posSide":"net","fillPx":"95000","fillSz":"1","execType":"T","fee":"-0.5","feeCcy":"USDT",`+
			`"subType":"`+subType+`","ts":"`+now+`","fillTime":"`+now+`"}`)
	}
	v.Reply("GET www.okx.com/api/v5/trade/fills-history", 200, `{"code":"0","msg":"","data":[`+strings.Join(rows, ",")+`]}`)

	trades, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: time.Now().Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]domain.ForcedClose{}
	for _, tr := range trades {
		var raw struct {
			SubType string `json:"subType"`
		}
		if err := json.Unmarshal(tr.Raw, &raw); err != nil {
			t.Fatal(err)
		}
		got[raw.SubType] = tr.Forced
	}
	want := map[string]domain.ForcedClose{
		"2": "", "6": "", "110": "", "": "",
		"100": domain.ForcedLiquidation, "105": domain.ForcedLiquidation, "107": domain.ForcedLiquidation,
		"125": domain.ForcedADL, "128": domain.ForcedADL,
	}
	if !maps.Equal(got, want) {
		t.Errorf("forced by subType = %v, want %v", got, want)
	}
}

func TestPrivateFetchLedger(t *testing.T) {
	const route = "GET www.okx.com/api/v5/account/bills"
	c, v := privateClient(t)
	v.File(route, "bills.json")
	since := time.Now().Add(-2 * time.Hour)

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: since})
	if err != nil {
		t.Fatal(err)
	}

	sent := v.Sent(route)
	if len(sent) != 2 {
		t.Fatalf("sent %d requests, want one for the swaps and one for the transfers", len(sent))
	}
	begin := strconv.FormatInt(since.UnixMilli(), 10)
	for i, want := range []map[string]string{
		{"instType": "SWAP", "type": "", "limit": "100", "begin": begin},
		// A transfer is of no instrument, so it is asked for by its type (issue #374).
		{"instType": "", "type": "1", "limit": "100", "begin": begin},
	} {
		for key, value := range want {
			if got := sent[i].Query.Get(key); got != value {
				t.Errorf("request %d: %s = %q, want %q", i, key, got, value)
			}
		}
	}
	if page.Full || len(page.Entries) != 5 {
		t.Fatalf("page = %d entries, full %v, want 5 and not full", len(page.Entries), page.Full)
	}

	byID := map[string]base.LedgerEntry{}
	for _, e := range page.Entries {
		byID[e.Key] = e
	}
	for what, want := range map[string]struct {
		key, symbol, change, pnl, funding, fee, order, trade, client string
	}{
		// OKX writes a fee paid as a negative number, which is how it moves the balance.
		"open":     {"b1", btc, "-0.95", "0", "0", "-0.95", "700", "101", ""},
		"close":    {"b2", btc, "-0.65", "0.3", "0", "-0.95", "701", "102", "gembo-close"},
		"funding":  {"b3", btc, "-0.0123", "0", "-0.0123", "0", "", "", ""},
		"transfer": {"b4", "", "100", "0", "0", "0", "", "", ""},
		// A spot bill of the same coin is not the perpetual.
		"spot": {"b5", "BTC-USDT", "-0.1", "0", "0", "-0.1", "spot-order", "spot-trade", ""},
	} {
		e, ok := byID[want.key]
		if !ok {
			t.Errorf("%s: no row %s", what, want.key)
			continue
		}
		got := []string{e.Symbol, e.Change.String(), e.PricePnL.String(), e.Funding.String(), e.Fee.String(), e.OrderID, e.TradeID, e.ClientOrderID, e.Currency}
		wantAll := []string{want.symbol, want.change, want.pnl, want.funding, want.fee, want.order, want.trade, want.client, "USDT"}
		for i := range got {
			if got[i] != wantAll[i] {
				t.Errorf("%s: field %d = %q, want %q (%+v)", what, i, got[i], wantAll[i], e)
			}
		}
		if what == "transfer" {
			if !e.Other().Equal(e.Change) {
				t.Errorf("transfer: other = %s", e.Other())
			}
		} else if !e.Other().IsZero() {
			t.Errorf("%s: %s of the change is unexplained", what, e.Other())
		}
		if e.Type == "" || len(e.Raw) == 0 || time.Since(e.Timestamp) > 2*time.Hour {
			t.Errorf("%s: type %q raw %q at %s", what, e.Type, e.Raw, e.Timestamp)
		}
	}
}

func TestPrivateFetchLedgerSaysWhenThePageIsFull(t *testing.T) {
	const route = "GET www.okx.com/api/v5/account/bills"
	c, v := privateClient(t)
	rows := make([]map[string]any, ledgerFetchLimit)
	for i := range rows {
		rows[i] = map[string]any{
			"balChg": "-0.01", "billId": "b" + strconv.Itoa(i), "ccy": "USDT", "fee": "-0.01", "pnl": "0",
			"instId": "BTC-USDT-SWAP", "instType": "SWAP", "ordId": "o", "ts": strconv.Itoa(1700000000000 + i), "type": "2",
		}
	}
	v.Reply(route, 200, privatetest.Encode(t, map[string]any{"code": "0", "msg": "", "data": rows}))

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Full {
		t.Fatalf("a page of %d rows was not called full", len(page.Entries))
	}
}

// A read whose transfers failed is not a whole one: the span would count as read
// and the transfer be a change that nothing explains.
func TestPrivateFetchLedgerNeedsItsTransfers(t *testing.T) {
	const route = "GET www.okx.com/api/v5/account/bills"
	c, v := privateClient(t)
	v.Handle(route, func(r privatetest.Request) (int, string) {
		if r.Query.Get("type") == transferBill {
			return 200, `{"code":"50011","msg":"Too Many Requests","data":[]}`
		}
		return 200, `{"code":"0","msg":"","data":[]}`
	})
	if _, err := c.FetchLedger(context.Background(), base.LedgerQuery{}); err == nil {
		t.Fatal("a ledger without its transfers was taken as whole")
	}
}

func TestPrivateFetchLedgerDropsABillItCannotRead(t *testing.T) {
	const route = "GET www.okx.com/api/v5/account/bills"
	c, v := privateClient(t)
	v.Reply(route, 200, privatetest.Encode(t, map[string]any{"code": "0", "msg": "", "data": []map[string]any{
		{"balChg": "lots", "billId": "bad", "ccy": "USDT", "fee": "0", "pnl": "0", "instId": "BTC-USDT-SWAP", "instType": "SWAP", "ts": "1700000000000", "type": "2"},
		{"balChg": "-0.5", "billId": "good", "ccy": "USDT", "fee": "-0.5", "pnl": "0", "instId": "BTC-USDT-SWAP", "instType": "SWAP", "ts": "1700000000000", "type": "2"},
	}}))
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 1 || page.Entries[0].Key != "good" {
		t.Fatalf("entries = %+v, want only the bill that can be read", page.Entries)
	}
}

// An isolated position holds its margin apart from the account, so a trade's
// bill also moves margin: balChg is what the bill did to the account and
// posBalChg what it did to the position. Between the two, only the fee, the
// price P&L and the funding are gained or lost.
func TestPrivateFetchLedgerOfAnIsolatedPosition(t *testing.T) {
	const route = "GET www.okx.com/api/v5/account/bills"
	c, v := privateClient(t)
	now := strconv.FormatInt(time.Now().Add(-time.Hour).UnixMilli(), 10)
	bill := func(id, kind, order, trade, balChg, posBalChg, pnl, fee string) map[string]any {
		return map[string]any{
			"billId": id, "type": kind, "ordId": order, "tradeId": trade, "balChg": balChg, "posBalChg": posBalChg,
			"pnl": pnl, "fee": fee, "ccy": "USDT", "instId": "BTC-USDT-SWAP", "instType": "SWAP",
			"mgnMode": "isolated", "ts": now,
		}
	}
	v.Reply(route, 200, privatetest.Encode(t, map[string]any{"code": "0", "msg": "", "data": []map[string]any{
		bill("open", "2", "700", "101", "-2.753", "2.75", "0", "-0.003"), // 2.75 of margin to the position
		bill("margin", "6", "", "", "-0.5", "0.5", "0", "0"),             // more added by hand
		bill("funding", "8", "", "", "0", "-0.001", "0", "0"),            // taken from the margin
		bill("close", "2", "701", "102", "3.2457", "-3.249", "-0.0003", "-0.003"),
	}}))

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil || len(page.Entries) != 4 {
		t.Fatalf("got %d rows, %v, want 4", len(page.Entries), err)
	}
	want := map[string]struct{ change, funding string }{
		"open":    {"-0.003", "0"},
		"margin":  {"0", "0"},
		"funding": {"-0.001", "-0.001"},
		"close":   {"-0.0033", "0"},
	}
	for _, e := range page.Entries {
		w := want[e.Key]
		if e.Change.String() != w.change || e.Funding.String() != w.funding || !e.Other().IsZero() {
			t.Errorf("%s: change %s, funding %s, unexplained %s; want %s, %s and 0",
				e.Key, e.Change, e.Funding, e.Other(), w.change, w.funding)
		}
	}

	got := reconciletest.Run(t, "okx", btc, page, []reconciletest.Fill{
		{TradeID: "101", OrderID: "700", Fee: "0.003"},
		{TradeID: "102", OrderID: "701", Fee: "0.003", Close: true},
	}, "-0.0003", "-0.001")
	if got.Position.Status != domain.ReconcileMatches || len(got.Position.Issues) != 0 {
		t.Errorf("status = %s, issues = %v, want matches", got.Position.Status, got.Position.Issues)
	}
}

func TestPrivateFetchLedgerReportsAVenueError(t *testing.T) {
	const route = "GET www.okx.com/api/v5/account/bills"
	c, v := privateClient(t)
	v.Reply(route, 200, `{"code":"50111","msg":"Invalid OK-ACCESS-KEY","data":[]}`)

	if _, err := c.FetchLedger(context.Background(), base.LedgerQuery{}); err == nil {
		t.Fatal("a refused read was taken as an empty ledger")
	}
}

// The recorded bills, read as a position that traded them: OKX states the order
// ID and the trade ID, and funding is a bill of its own. The transfer and the
// spot trade belong to no position.
func TestRecordedLedgerReconcilesWithItsPosition(t *testing.T) {
	c, v := privateClient(t)
	v.File("GET www.okx.com/api/v5/account/bills", "bills.json")
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: time.Now().Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	got := reconciletest.Run(t, "okx", btc, page, []reconciletest.Fill{
		{TradeID: "101", OrderID: "700", Fee: "0.95"},
		{TradeID: "102", OrderID: "701", Fee: "0.95", Close: true},
	}, "0.3", "-0.0123")

	if got.Position.Status != domain.ReconcileMatches || len(got.Position.Issues) != 0 {
		t.Fatalf("status = %s, issues = %v, want matches", got.Position.Status, got.Position.Issues)
	}
	if n := len(got.Position.Entries); n != 3 {
		t.Errorf("matched %d rows, want the 2 trades and the funding", n)
	}
	keys := got.UnownedKeys()
	if len(keys) != 2 || keys[0] != "b4" || keys[1] != "b5" {
		t.Errorf("unowned = %v, want the transfer b4 and the spot trade b5", keys)
	}
}

// The account-wide read lists every open position and leaves out the entries of
// zero contracts, so that an empty list means the account is flat (issue #74).
func TestPrivateFetchPositions(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routePositions, 200, positionList(
		positionRow("net", "-0.01"),
		`{"instType":"SWAP","instId":"ETH-USDT-SWAP","mgnMode":"cross","posSide":"net","pos":"0","avgPx":"0","markPx":"3000"}`,
		`{"instType":"SWAP","instId":"BTC-USDT-SWAP","mgnMode":"cross","posSide":"long","pos":"0.02","avgPx":"95000","markPx":"95100"}`,
	))

	got, err := c.FetchPositions(context.Background())
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v; want the two open entries", got, err)
	}
	if q := v.Only(routePositions).Query; q.Get("instId") != "" {
		t.Errorf("a symbol was named: %v", q)
	}
	if got[0].Symbol != btc || got[0].Side != domain.PositionSideShort || got[0].Contracts.String() != "0.01" {
		t.Errorf("first: got %+v", got[0])
	}
	if got[1].Symbol != btc || got[1].Side != domain.PositionSideLong || got[1].Contracts.String() != "0.02" {
		t.Errorf("second: got %+v", got[1])
	}
}

func TestPrivateFetchPositionsWhenFlat(t *testing.T) {
	c, v := privateClient(t)
	for name, body := range map[string]string{
		"empty list": positionList(),
		"flat entry": positionList(positionRow("net", "0")),
	} {
		v.Reply(routePositions, 200, body)
		if got, err := c.FetchPositions(context.Background()); err != nil || len(got) != 0 {
			t.Errorf("%s: got %+v, %v; want none", name, got, err)
		}
	}
}

// A refused read is an error, never an empty list: a caller would take the
// account for flat.
func TestPrivateFetchPositionsReportsAVenueError(t *testing.T) {
	c, v := privateClient(t)
	v.Reply(routePositions, 401, `{"code":"50111","msg":"Invalid OK-ACCESS-KEY"}`)
	got, err := c.FetchPositions(context.Background())
	if err == nil || got != nil || !strings.Contains(err.Error(), "50111") {
		t.Errorf("got %+v, %v; want an error with 50111", got, err)
	}
}
