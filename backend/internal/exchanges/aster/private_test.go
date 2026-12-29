// Private paths against canned replies: the requests the adapter sends and what
// it makes of the answers, with no credentials and no network. The replies are
// written from Aster's documentation, not recorded, and say nothing about what
// Aster really answers. See internal/exchanges/base/privatetest.

package aster

import (
	"context"
	"encoding/hex"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/pkg/reconcile/reconciletest"
)

const (
	mainWallet = "0x1111111111111111111111111111111111111111"
	clientID   = "g0123456789abcdef0123456789abcde"

	routeOrder    = "POST fapi.asterdex.com/fapi/v3/order"
	routeGetOrder = "GET fapi.asterdex.com/fapi/v3/order"
	routeTrades   = "GET fapi.asterdex.com/fapi/v3/userTrades"
	routeForced   = "GET fapi.asterdex.com/fapi/v3/forceOrders"
	routeBrackets = "GET fapi.asterdex.com/fapi/v3/leverageBracket"
	routeRisk     = "GET fapi.asterdex.com/fapi/v3/positionRisk"
	routeBalance  = "GET fapi.asterdex.com/fapi/v3/balance"
	routeIncome   = "GET fapi.asterdex.com/fapi/v3/income"
	routeMargin   = "POST fapi.asterdex.com/fapi/v3/marginType"
	routeLeverage = "POST fapi.asterdex.com/fapi/v3/leverage"
	routeTransfer = "POST fapi.asterdex.com/fapi/v3/positionMargin"
)

// privateClient is a client with a credential made for the test, whose API
// wallet is returned, against a fake Aster.
func privateClient(t *testing.T) (*Client, *privatetest.Venue, common.Address) {
	t.Helper()
	v := recordedVenue(t)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	c := New(discardLogger(), WithAPIKey(mainWallet),
		WithSecret("0x"+hex.EncodeToString(crypto.FromECDSA(key))))
	v.Install(c.api)
	c.configure = func(api *ccxtpro.Aster) { v.Install(api) }
	return c, v, crypto.PubkeyToAddress(key.PublicKey)
}

// params are what a request was signed with: a query, or a form body.
func params(t *testing.T, r privatetest.Request) url.Values {
	t.Helper()
	if r.Method == "GET" {
		return r.Query
	}
	return r.Form(t)
}

// signedBy is the address whose key signed message as Aster's documentation says:
// EIP-712, domain AsterSignTransaction version 1 on chain 1666 with no contract,
// and one string, msg.
func signedBy(t *testing.T, message, signature string) common.Address {
	t.Helper()
	k := func(parts ...[]byte) []byte { return crypto.Keccak256(parts...) }
	word := func(n int64) []byte {
		out := make([]byte, 32)
		for i := 31; n > 0; i, n = i-1, n>>8 {
			out[i] = byte(n)
		}
		return out
	}
	domainSeparator := k(
		k([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")),
		k([]byte("AsterSignTransaction")), k([]byte("1")), word(1666), word(0))
	digest := k([]byte{0x19, 0x01}, domainSeparator, k(k([]byte("Message(string msg)")), k([]byte(message))))

	sig, err := hex.DecodeString(strings.TrimPrefix(signature, "0x"))
	if err != nil || len(sig) != 65 {
		t.Fatalf("signature %q: %v", signature, err)
	}
	if sig[64] >= 27 {
		sig[64] -= 27
	}
	pub, err := crypto.SigToPub(digest, sig)
	if err != nil {
		t.Fatal(err)
	}
	return crypto.PubkeyToAddress(*pub)
}

// signedRequest checks that r is a request about the main wallet, signed by the
// API wallet over everything it sends, and returns its parameters.
func signedRequest(t *testing.T, r privatetest.Request, agent common.Address) url.Values {
	t.Helper()
	sent := r.Body
	if r.Method == "GET" {
		sent = r.RawQuery
	}
	message, signature, found := strings.Cut(sent, "&signature=")
	if !found {
		t.Fatalf("%s %s is not signed: %q", r.Method, r.Path, sent)
	}
	p := params(t, r)
	if got := p.Get("user"); got != mainWallet {
		t.Errorf("user = %q, want the main wallet", got)
	}
	if got := p.Get("signer"); !strings.EqualFold(got, agent.Hex()) {
		t.Errorf("signer = %q, want the API wallet %s", got, agent)
	}
	if got := signedBy(t, message, signature); got != agent {
		t.Errorf("%s %s is signed by %s, want the API wallet %s", r.Method, r.Path, got, agent)
	}
	nonce, err := strconv.ParseInt(p.Get("nonce"), 10, 64)
	if off := time.Since(time.UnixMicro(nonce)); err != nil || off > time.Minute || off < -time.Minute {
		t.Errorf("nonce = %q, want the time in microseconds", p.Get("nonce"))
	}
	return p
}

func orderReply(status, executed, average, reduceOnly string) string {
	return `{"clientOrderId":"` + clientID + `","orderId":22542179,"symbol":"BTCUSDT","status":"` + status +
		`","origQty":"0.010","executedQty":"` + executed + `","cumQuote":"951","avgPrice":"` + average +
		`","price":"0","type":"MARKET","origType":"MARKET","side":"SELL","positionSide":"BOTH","reduceOnly":` + reduceOnly +
		`,"updateTime":1700000000000,"time":1700000000000}`
}

func TestPrivateCreateMarketOrder(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeOrder, 200, orderReply("FILLED", "0.010", "95100", "false"))

	got, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, clientID)
	if err != nil {
		t.Fatal(err)
	}
	p := signedRequest(t, v.Only(routeOrder), agent)
	for key, want := range map[string]string{
		"symbol": "BTCUSDT", "side": "SELL", "type": "MARKET", "newClientOrderId": clientID, "newOrderRespType": "RESULT",
	} {
		if p.Get(key) != want {
			t.Errorf("%s = %q, want %q", key, p.Get(key), want)
		}
	}
	if q := p.Get("quantity"); q != "0.01" && q != "0.010" {
		t.Errorf("quantity = %q, want 0.01", q)
	}
	// CCXT charges a fee of its own unless it is switched off, and asks the
	// account to approve it: the fake venue fails the test on that request.
	for _, key := range []string{"reduceOnly", "builder", "feeRate", "positionSide"} {
		if p.Has(key) {
			t.Errorf("%s = %q was sent", key, p.Get(key))
		}
	}
	if got.ExchangeOrderID != "22542179" || got.ClientOrderID != clientID || got.Status != "closed" ||
		got.FilledQty.String() != "0.01" || got.AveragePrice.String() != "95100" {
		t.Errorf("order = %+v", got)
	}
}

func TestPrivateCloseMarketOrderIsReduceOnly(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeOrder, 200, orderReply("FILLED", "0.010", "95100", "true"))

	if _, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, clientID); err != nil {
		t.Fatal(err)
	}
	if p := signedRequest(t, v.Only(routeOrder), agent); p.Get("reduceOnly") != "true" || p.Has("builder") {
		t.Errorf("sent %v", p)
	}
}

// What a failed call says about the order (issue #67).
func TestPrivateOrderErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		body          string
		status        int
		lost          bool
		rejected      bool
		duplicate     bool
		alreadyClosed bool
	}{
		"refused for margin":      {body: `{"code":-2019,"msg":"Margin is insufficient."}`, status: 400, rejected: true},
		"nothing to reduce":       {body: `{"code":-2022,"msg":"ReduceOnly Order is rejected."}`, status: 400, alreadyClosed: true},
		"a duplicate client ID":   {body: `{"code":-4116,"msg":"ClientOrderId is duplicated."}`, status: 400, duplicate: true},
		"a code CCXT has no type": {body: `{"code":-9999,"msg":"Something."}`, status: 400},
		"unavailable":             {body: `{"code":-1007,"msg":"Timeout waiting for response from backend server."}`, status: 503},
		"no reply":                {lost: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, v, _ := privateClient(t)
			if tc.lost {
				v.Lose(routeOrder)
			} else {
				v.Reply(routeOrder, tc.status, tc.body)
			}
			_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, clientID)
			if err == nil {
				t.Fatal("no error")
			}
			for what, c := range map[string][2]bool{
				"rejected":       {errors.Is(err, base.ErrOrderRejected), tc.rejected},
				"duplicate":      {errors.Is(err, base.ErrDuplicateClientOrderID), tc.duplicate},
				"already closed": {errors.Is(err, base.ErrPositionAlreadyClosed), tc.alreadyClosed},
			} {
				if c[0] != c[1] {
					t.Errorf("%s = %v, want %v: %v", what, c[0], c[1], err)
				}
			}
		})
	}
}

// An ID that Aster would not take is not sent.
func TestPrivateOrderWithABadClientID(t *testing.T) {
	c, v, _ := privateClient(t)
	_, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, strings.Repeat("a", 37))
	if !errors.Is(err, base.ErrOrderRejected) {
		t.Errorf("err = %v, want a refusal", err)
	}
	if sent := v.Sent(routeOrder); len(sent) != 0 {
		t.Errorf("sent %d orders", len(sent))
	}
}

func TestPrivateFetchOrder(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeGetOrder, 200, orderReply("NEW", "0", "0", "false"))

	got, err := c.FetchOrder(context.Background(), "22542179", btc)
	if err != nil {
		t.Fatal(err)
	}
	if p := signedRequest(t, v.Only(routeGetOrder), agent); p.Get("orderId") != "22542179" || p.Get("symbol") != "BTCUSDT" {
		t.Errorf("sent %v", p)
	}
	if got.Status != "open" || !got.FilledQty.IsZero() {
		t.Errorf("order = %+v", got)
	}
}

func TestPrivateFetchOrderByClientID(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeGetOrder, 200, orderReply("FILLED", "0.010", "95100", "false"))

	got, err := c.FetchOrderByClientID(context.Background(), clientID, btc)
	if err != nil || got.ExchangeOrderID != "22542179" {
		t.Fatalf("got %+v, %v", got, err)
	}
	p := signedRequest(t, v.Only(routeGetOrder), agent)
	if p.Get("origClientOrderId") != clientID || p.Has("orderId") {
		t.Errorf("sent %v", p)
	}

	v.Reply(routeGetOrder, 400, `{"code":-2013,"msg":"Order does not exist."}`)
	if _, err := c.FetchOrderByClientID(context.Background(), clientID, btc); !errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("err = %v, want not found", err)
	}
	v.Reply(routeGetOrder, 401, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`)
	if _, err := c.FetchOrderByClientID(context.Background(), clientID, btc); err == nil || errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("err = %v: a lookup that failed is not an order that does not exist", err)
	}
}

// tradeRows are two trades of a few minutes ago: CCXT drops a row older than the
// time asked for.
func tradeRows() string {
	at := time.Now().Add(-5 * time.Minute).UnixMilli()
	row := func(id, order, price, pnl string, ms int64) string {
		return `{"buyer":false,"commission":"-0.0381","commissionAsset":"USDT","id":` + id + `,"maker":false,"orderId":` + order +
			`,"price":"` + price + `","qty":"0.010","quoteQty":"951","realizedPnl":"` + pnl +
			`","side":"SELL","positionSide":"BOTH","symbol":"BTCUSDT","time":` + strconv.FormatInt(ms, 10) + `}`
	}
	return "[" + row("101", "22542179", "95100", "0.3", at) + "," + row("102", "6071832819", "95000", "-1", at+1000) + "]"
}

func TestPrivateFetchTradesOfOneOrder(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeTrades, 200, tradeRows())
	since := time.Now().Add(-time.Hour)

	got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "22542179", Since: since})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	p := signedRequest(t, v.Only(routeTrades), agent)
	if p.Get("orderId") != "22542179" || p.Get("limit") != "1000" || p.Get("startTime") != strconv.FormatInt(since.UnixMilli(), 10) {
		t.Errorf("sent %v", p)
	}
	// A commission is a cost, whatever sign the venue gives it.
	first := got[0]
	if first.ID != "101" || first.OrderID != "22542179" || first.Side != domain.OrderSideSell || first.Amount.String() != "0.01" ||
		first.Price.String() != "95100" || first.FeeCost.String() != "0.0381" || first.FeeCurrency != "USDT" ||
		first.Liquidity != "taker" || first.Forced != "" {
		t.Errorf("trade = %+v", first)
	}
	if sent := v.Sent(routeForced); len(sent) != 0 {
		t.Errorf("one order's trades read the force order list %d times", len(sent))
	}
}

func TestPrivateFetchTradesMarksWhatTheVenueClosed(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeTrades, 200, tradeRows())
	v.Handle(routeForced, func(r privatetest.Request) (int, string) {
		if r.Query.Get("autoCloseType") == "LIQUIDATION" {
			return 200, `[{"orderId":6071832819,"symbol":"BTCUSDT","clientOrderId":"autoclose-1"}]`
		}
		return 200, `[]`
	})
	since := time.Now().Add(-time.Hour)

	got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: since})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if got[0].Forced != "" || got[1].Forced != domain.ForcedLiquidation {
		t.Errorf("forced = %q, %q", got[0].Forced, got[1].Forced)
	}
	var kinds []string
	for _, r := range v.Sent(routeForced) {
		p := signedRequest(t, r, agent)
		kinds = append(kinds, p.Get("autoCloseType"))
		if p.Get("symbol") != "BTCUSDT" || p.Get("limit") != "100" || p.Get("startTime") != strconv.FormatInt(since.UnixMilli(), 10) {
			t.Errorf("sent %v", p)
		}
	}
	if strings.Join(kinds, ",") != "LIQUIDATION,ADL" {
		t.Errorf("asked for %v", kinds)
	}

	// A list that cannot be read is not taken as an empty one.
	for _, reply := range []string{`{}`, `{"code":-1000,"msg":"An unknown error occurred."}`} {
		v.Reply(routeForced, 200, reply)
		if got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc}); err == nil {
			t.Errorf("%s: got %+v, want an error", reply, got)
		}
	}
}

// riskRow is one entry of the position list, with no liquidation price.
func riskRow(symbol, positionSide, amount, entry, margin, notional string) string {
	return `{"symbol":"` + symbol + `","positionSide":"` + positionSide + `","positionAmt":"` + amount +
		`","entryPrice":"` + entry + `","markPrice":"95100","unRealizedProfit":"-1","liquidationPrice":"0",` +
		`"marginType":"isolated","leverage":"2","isolatedMargin":"` + margin + `","isolatedWallet":"` + margin +
		`","notional":"` + notional + `","updateTime":1700000000000}`
}

func positionClient(t *testing.T) (*Client, *privatetest.Venue, common.Address) {
	t.Helper()
	c, v, agent := privateClient(t)
	v.Reply(routeBrackets, 200, `[{"symbol":"BTCUSDT","brackets":[{"bracket":1,"initialLeverage":100,"notionalCap":50000,"notionalFloor":0,"maintMarginRatio":0.004,"cum":0}]}]`)
	return c, v, agent
}

func TestPrivateFetchPositions(t *testing.T) {
	c, v, agent := positionClient(t)
	v.Reply(routeRisk, 200, "["+riskRow("BTCUSDT", "BOTH", "-0.010", "95000", "475", "-951")+","+
		riskRow("ETHUSDT", "BOTH", "0.000", "0.0", "0", "0")+"]")

	got, err := c.FetchPositions(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v; want the one open entry", got, err)
	}
	signedRequest(t, v.Only(routeRisk), agent)
	p := got[0]
	if p.Symbol != btc || p.Side != domain.PositionSideShort || p.Contracts.String() != "0.01" ||
		p.EntryPrice.String() != "95000" || p.MarkPrice.String() != "95100" || p.UnrealizedPnL.String() != "-1" ||
		p.MarginMode != "isolated" || p.Leverage.String() != "2" || p.Collateral.String() != "475" ||
		p.Notional.String() != "951" || !p.LiquidationPrice.IsZero() || p.MaintenanceMargin.String() != "3.804" {
		t.Errorf("position = %+v", p)
	}
}

// A liquidation price the venue states is served as it is.
func TestPrivateFetchPositionLiquidationPrice(t *testing.T) {
	c, v, _ := positionClient(t)
	row := strings.Replace(riskRow("BTCUSDT", "BOTH", "-0.010", "95000", "475", "-951"),
		`"liquidationPrice":"0"`, `"liquidationPrice":"141000"`, 1)
	v.Reply(routeRisk, 200, "["+row+"]")

	p, err := c.FetchPosition(context.Background(), btc)
	if err != nil || p == nil || p.LiquidationPrice.String() != "141000" {
		t.Errorf("got %+v, %v", p, err)
	}
}

func TestPrivateFetchPosition(t *testing.T) {
	c, v, _ := positionClient(t)
	v.Reply(routeRisk, 200, "["+riskRow("BTCUSDT", "BOTH", "0.010", "95000", "475", "951")+"]")

	p, err := c.FetchPosition(context.Background(), btc)
	if err != nil || p == nil || p.Side != domain.PositionSideLong {
		t.Fatalf("got %+v, %v", p, err)
	}
	if got := v.Only(routeRisk).Query.Get("symbol"); got != "BTCUSDT" {
		t.Errorf("asked for %q", got)
	}

	v.Reply(routeRisk, 200, "["+riskRow("BTCUSDT", "BOTH", "0.000", "0.0", "0", "0")+"]")
	if p, err := c.FetchPosition(context.Background(), btc); err != nil || p != nil {
		t.Errorf("got %+v, %v; want none", p, err)
	}
}

// A read that failed, or one that cannot be told as positions, must not pass for
// a flat account: a caller would take the leg for closed.
func TestPrivateFetchPositionsErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"refused":     {401, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`},
		"not a list":  {200, `{}`},
		"not objects": {200, `[1]`},
		"no amount":   {200, `[{"symbol":"BTCUSDT"}]`},
		"hedge mode":  {200, "[" + riskRow("BTCUSDT", "LONG", "0.010", "95000", "475", "951") + "," + riskRow("BTCUSDT", "SHORT", "-0.010", "95000", "475", "-951") + "]"},
	} {
		t.Run(name, func(t *testing.T) {
			c, v, _ := positionClient(t)
			v.Reply(routeRisk, tc.status, tc.body)
			if p, err := c.FetchPosition(context.Background(), btc); err == nil {
				t.Errorf("got %+v, want an error", p)
			}
			// Both sides of a hedge are positions to the account-wide read.
			if name == "hedge mode" {
				return
			}
			if got, err := c.FetchPositions(context.Background()); err == nil {
				t.Errorf("got %+v, want an error", got)
			}
		})
	}
}

func TestPrivateFetchBalance(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeBalance, 200, `[{"accountAlias":"a","asset":"USDT","balance":"20.50","crossWalletBalance":"20.50",`+
		`"availableBalance":"15.50","maxWithdrawAmount":"15.50","updateTime":1700000000000}]`)

	got, err := c.FetchBalance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	signedRequest(t, v.Only(routeBalance), agent)
	var usdt base.Balance
	for _, b := range got {
		if b.Currency == "USDT" {
			usdt = b
		}
	}
	if usdt.Free.String() != "15.5" || usdt.Total.String() != "20.5" || usdt.Used.String() != "5" {
		t.Errorf("balance = %+v", usdt)
	}
}

func TestPrivateSetMarginMode(t *testing.T) {
	const success = `{"code":200,"msg":"success"}`
	c, v, agent := privateClient(t)
	v.Reply(routeMargin, 200, success)
	v.Reply(routeLeverage, 200, `{"leverage":2,"symbol":"BTCUSDT"}`)

	if err := c.SetMarginMode(context.Background(), btc, "isolated", 2); err != nil {
		t.Fatal(err)
	}
	if p := signedRequest(t, v.Only(routeMargin), agent); p.Get("marginType") != "ISOLATED" || p.Get("symbol") != "BTCUSDT" {
		t.Errorf("sent %v", p)
	}
	if p := signedRequest(t, v.Only(routeLeverage), agent); p.Get("leverage") != "2" {
		t.Errorf("sent %v", p)
	}

	// Already in that mode: not an error, and the leverage is still set.
	v.Forget()
	v.Reply(routeMargin, 400, `{"code":-4046,"msg":"No need to change margin type."}`)
	if err := c.SetMarginMode(context.Background(), btc, "cross", 3); err != nil {
		t.Fatal(err)
	}
	if got := v.Only(routeMargin).Form(t).Get("marginType"); got != "CROSSED" {
		t.Errorf("marginType = %q", got)
	}
	v.Only(routeLeverage)

	// Any other refusal is one, and no leverage is set after it.
	v.Forget()
	v.Reply(routeMargin, 400, `{"code":-4048,"msg":"Margin type cannot be changed if there exists position."}`)
	if err := c.SetMarginMode(context.Background(), btc, "isolated", 2); err == nil {
		t.Error("a refused margin mode was not an error")
	}
	if sent := v.Sent(routeLeverage); len(sent) != 0 {
		t.Errorf("leverage was set %d times after a refusal", len(sent))
	}
}

func TestPrivateTransferIsolatedMargin(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeTransfer, 200, `{"amount":1.5,"code":200,"msg":"Successfully modify position margin.","type":1}`)

	for amount, want := range map[float64][2]string{1.23456789: {"1", "1.23456789"}, -0.5: {"2", "0.5"}} {
		v.Forget()
		if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, amount); err != nil {
			t.Fatal(err)
		}
		p := signedRequest(t, v.Only(routeTransfer), agent)
		if p.Get("type") != want[0] || p.Get("amount") != want[1] || p.Get("symbol") != "BTCUSDT" {
			t.Errorf("%v: sent %v", amount, p)
		}
	}

	v.Reply(routeTransfer, 400, `{"code":-4051,"msg":"Isolated balance insufficient."}`)
	if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, -100); err == nil {
		t.Error("a refused transfer was not an error")
	}
}

func TestPrivateFundingHistory(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeIncome, 200, privatetest.Encode(t, []map[string]any{{
		"symbol": "BTCUSDT", "incomeType": "FUNDING_FEE", "income": "-0.0123", "asset": "USDT",
		"time": time.Now().Add(-time.Hour).UnixMilli(), "tranId": "9005", "tradeId": "",
	}}))

	got, err := c.fetchFundingHistory(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	p := signedRequest(t, v.Only(routeIncome), agent)
	since, _ := strconv.ParseInt(p.Get("startTime"), 10, 64)
	if age := time.Since(time.UnixMilli(since)); p.Get("incomeType") != "FUNDING_FEE" || p.Get("limit") != "1000" || age < 47*time.Hour || age > 49*time.Hour {
		t.Errorf("sent %v", p)
	}
	if e := got[0]; e.ID != "9005" || e.Symbol != btc || e.Amount.String() != "-0.0123" || e.Currency != "USDT" {
		t.Errorf("entry = %+v", e)
	}
}

func TestPrivateFetchLedger(t *testing.T) {
	c, v, agent := privateClient(t)
	v.File(routeIncome, "income.json")
	since := time.Now().Add(-2 * time.Hour)
	until := time.Now()

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: since, Until: until})
	if err != nil {
		t.Fatal(err)
	}
	p := signedRequest(t, v.Only(routeIncome), agent)
	for key, want := range map[string]string{
		"limit": "1000", "startTime": strconv.FormatInt(since.UnixMilli(), 10), "endTime": strconv.FormatInt(until.UnixMilli(), 10),
	} {
		if got := p.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if p.Has("incomeType") {
		t.Errorf("asked for one kind of income: %v", p)
	}
	if page.Full || len(page.Entries) != 6 {
		t.Fatalf("page = %d entries, full %v, want 6 and not full", len(page.Entries), page.Full)
	}
	keys := map[string]bool{}
	for _, e := range page.Entries {
		keys[e.Key] = true
		switch e.Type {
		case "COMMISSION":
			if !e.Fee.Equal(e.Change) || !e.PricePnL.IsZero() || e.Symbol != btc {
				t.Errorf("commission = %+v", e)
			}
		case "REALIZED_PNL":
			if e.PricePnL.String() != "0.3" || e.TradeID != "104" {
				t.Errorf("realized pnl = %+v", e)
			}
		case "FUNDING_FEE":
			if e.Funding.String() != "-0.0123" {
				t.Errorf("funding = %+v", e)
			}
		case "TRANSFER":
			if e.Symbol != "" || e.Change.String() != "100" || e.Other().IsZero() {
				t.Errorf("transfer = %+v", e)
			}
		}
	}
	if len(keys) != 6 {
		t.Errorf("keys = %v, want one for each row", keys)
	}
}

func TestPrivateFetchLedgerSaysWhenThePageIsFull(t *testing.T) {
	c, v, _ := privateClient(t)
	rows := make([]map[string]any, ledgerFetchLimit)
	for i := range rows {
		rows[i] = map[string]any{
			"symbol": "BTCUSDT", "incomeType": "COMMISSION", "income": "-0.01", "asset": "USDT",
			"time": 1700000000000 + i, "tranId": 9000 + i, "tradeId": strconv.Itoa(i),
		}
	}
	v.Reply(routeIncome, 200, privatetest.Encode(t, rows))

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Full || len(page.Entries) != ledgerFetchLimit {
		t.Fatalf("page = %d entries, full %v", len(page.Entries), page.Full)
	}
}

// A read that failed is not an account with no rows: the span would count as
// read.
func TestPrivateFetchLedgerErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"refused":    {401, `{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action."}`},
		"not a list": {200, `{}`},
	} {
		c, v, _ := privateClient(t)
		v.Reply(routeIncome, tc.status, tc.body)
		if page, err := c.FetchLedger(context.Background(), base.LedgerQuery{}); err == nil {
			t.Errorf("%s: got %+v, want an error", name, page)
		}
	}
}

// The canned income history, read as a position that traded it. The rows are
// found by trade ID, and the funding row by the time the leg held its contract.
func TestLedgerReconcilesWithItsPosition(t *testing.T) {
	c, v, _ := privateClient(t)
	v.File(routeIncome, "income.json")
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: time.Now().Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	got := reconciletest.Run(t, "aster", btc, page, []reconciletest.Fill{
		{TradeID: "101", Fee: "0.038"},
		{TradeID: "102", Fee: "0.0003", FeeCurrency: "ASTER"},
		{TradeID: "103", Fee: "0.0095", Close: true},
		{TradeID: "104", Fee: "0", Close: true},
	}, "0.3", "-0.0123")

	if got.Position.Status != domain.ReconcileMatches || len(got.Position.Issues) != 0 {
		t.Fatalf("status = %s, issues = %v, want matches", got.Position.Status, got.Position.Issues)
	}
	if n := len(got.Position.Entries); n != 5 {
		t.Errorf("matched %d rows, want the 4 trades and the funding", n)
	}
	if len(got.Unowned) != 1 || got.Unowned[0].Type != "TRANSFER" {
		t.Errorf("unowned = %+v, want the transfer", got.Unowned)
	}
}

// Every signed request has a nonce of its own, however close together they are:
// Aster refuses one it has seen.
func TestPrivateNoncesDiffer(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(routeBalance, 200, `[]`)
	for range 5 {
		if _, err := c.FetchBalance(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for _, r := range v.Sent(routeBalance) {
		seen[signedRequest(t, r, agent).Get("nonce")] = true
	}
	if len(seen) != 5 {
		t.Errorf("%d nonces for 5 requests", len(seen))
	}

	var last int64
	for range 10000 {
		n := nextNonce()
		if n <= last {
			t.Fatalf("nonce %d after %d", n, last)
		}
		last = n
	}
}

func TestCheckCredential(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	secret := hex.EncodeToString(crypto.FromECDSA(key))
	own := crypto.PubkeyToAddress(key.PublicKey).Hex()

	for name, tc := range map[string]struct {
		account, secret, want string
	}{
		"good":                    {mainWallet, secret, ""},
		"good with 0x":            {mainWallet, "0x" + secret, ""},
		"no address":              {"", secret, "main wallet's address"},
		"a key as the address":    {"0x" + secret, secret, "main wallet's address"},
		"no key":                  {mainWallet, "", "API wallet's private key"},
		"an address as the key":   {mainWallet, mainWallet, "API wallet's private key"},
		"the main wallet's own":   {own, secret, "never of the main wallet"},
		"the same in other case":  {strings.ToLower(own), secret, "never of the main wallet"},
		"a key that is no number": {mainWallet, strings.Repeat("f", 64), "API wallet's private key"},
	} {
		err := CheckCredential(tc.account, tc.secret)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want one saying %q", name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error holds the key", name)
		}
	}
}

// A client with a credential it cannot use signs nothing and sends nothing.
func TestPrivateClientWithAnUnusableCredential(t *testing.T) {
	v := recordedVenue(t)
	c := New(discardLogger(), WithAPIKey(mainWallet), WithSecret("not a key"))
	v.Install(c.api)

	if c.HasCredentials() {
		t.Error("HasCredentials with a key that is none")
	}
	if _, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, clientID); !errors.Is(err, base.ErrOrderRejected) {
		t.Errorf("err = %v, want a refusal", err)
	}
	if _, err := c.Positions(context.Background()); err == nil {
		t.Error("Positions started")
	}
	for _, r := range v.Sent("") {
		if !strings.HasSuffix(r.Path, "/exchangeInfo") {
			t.Errorf("sent %s %s", r.Method, r.Path)
		}
	}
}
