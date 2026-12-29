package whitebit

// The private calls against a fake WhiteBIT. The reply files in testdata/private
// are made up: they have the shape the venue's documentation gives, and the
// summary, the balances and the "not found" errors also the shape the test
// account's replies had on 2026-12-29. No trade, order, position or funding
// payment of a real account has been seen, so a test that passes here says
// nothing of what the venue really sends for them.

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

const (
	orderRoute       = "POST whitebit.com" + pathMarketOrder
	openOrdersRoute  = "POST whitebit.com" + pathOpenOrders
	orderLogRoute    = "POST whitebit.com" + pathOrderHistory
	dealsRoute       = "POST whitebit.com" + pathExecutedHistory
	positionsRoute   = "POST whitebit.com" + pathPositions
	pnlRoute         = "POST whitebit.com" + pathPositionsHistory
	fundingRoute     = "POST whitebit.com" + pathFundingHistory
	summaryRoute     = "POST whitebit.com" + pathSummary
	balanceRoute     = "POST whitebit.com" + pathBalanceSummary
	hedgeRoute       = "POST whitebit.com" + pathHedgeMode
	leverageRoute    = "POST whitebit.com" + pathLeverage
	transfersRoute   = "POST whitebit.com" + pathTransferHistory
	tokenRoute       = "POST whitebit.com" + pathWebsocketToken
	notFoundInTheLog = `{"code":30,"message":"Validation failed","errors":{"orderHistory":["OrderHistory was not found."]}}`

	// fileSeconds is, in a reply file, the time the reply is served less an hour,
	// in seconds; a time a little after it keeps its distance.
	fileSeconds = 1_700_000_000
)

// served returns a reply file with its times moved to the last hour.
func served(t *testing.T, name string, at time.Time) string {
	t.Helper()
	body := privatetest.Read(t, name)
	for offset := range 500 {
		from := strconv.Itoa(fileSeconds + offset)
		body = strings.ReplaceAll(body, from, strconv.FormatInt(at.Unix()+int64(offset), 10))
	}
	return body
}

// account is a client with a made-up credential of a fake WhiteBIT that lists BTC
// and ETH.
func account(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	v := venue(t, listed("BTC_PERP", nil), listed("ETH_PERP", nil))
	c := New(discardLogger(), WithAPIKey("made-up-key"), WithSecret("made-up-secret"))
	v.Install(c.api)
	v.Install(c.private)
	return c, v
}

// params is the body of a request.
func params(t *testing.T, r privatetest.Request) map[string]any {
	t.Helper()
	var out map[string]any
	r.JSON(t, &out)
	return out
}

// A request is a POST whose body names the path and a nonce, signed whole.
func TestPrivateRequestsAreSigned(t *testing.T) {
	type seen struct {
		header http.Header
		body   []byte
		path   string
	}
	var requests []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, seen{header: r.Header.Clone(), body: body, path: r.URL.Path})
		_, _ = w.Write([]byte(`{"hedgeMode":false}`))
	}))
	defer srv.Close()

	c := New(discardLogger(), WithAPIKey("made-up-key"), WithSecret("made-up-secret"))
	c.private.baseURL = srv.URL
	for range 3 {
		if _, err := c.private.object(context.Background(), pathHedgeMode, map[string]any{"market": "BTC_PERP"}); err != nil {
			t.Fatal(err)
		}
	}

	last := int64(0)
	for _, r := range requests {
		var body struct {
			Request     string `json:"request"`
			Nonce       int64  `json:"nonce"`
			NonceWindow bool   `json:"nonceWindow"`
			Market      string `json:"market"`
		}
		if err := json.Unmarshal(r.body, &body); err != nil {
			t.Fatal(err)
		}
		if body.Request != pathHedgeMode || r.path != pathHedgeMode || !body.NonceWindow || body.Market != "BTC_PERP" {
			t.Errorf("body %s", r.body)
		}
		if body.Nonce <= last || time.Since(time.UnixMilli(body.Nonce)).Abs() > 5*time.Second {
			t.Errorf("nonce %d after %d: want a newer time of the venue's window", body.Nonce, last)
		}
		last = body.Nonce
		payload := base64.StdEncoding.EncodeToString(r.body)
		mac := hmac.New(sha512.New, []byte("made-up-secret"))
		mac.Write([]byte(payload))
		if got := r.header.Get("X-TXC-PAYLOAD"); got != payload {
			t.Errorf("payload %q is not the body", got)
		}
		if got := r.header.Get("X-TXC-SIGNATURE"); got != hex.EncodeToString(mac.Sum(nil)) {
			t.Errorf("signature %q", got)
		}
		if got := r.header.Get("X-TXC-APIKEY"); got != "made-up-key" {
			t.Errorf("key %q", got)
		}
	}
}

func TestPrivateCallsNeedACredential(t *testing.T) {
	v := venue(t, listed("BTC_PERP", nil))
	c := client(t, v)
	v.Install(c.private)
	if c.HasCredentials() {
		t.Error("a client with no key says it has a credential")
	}
	if _, err := c.FetchBalance(context.Background()); err == nil {
		t.Error("a balance was read with no credential")
	}
	_, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.001, "g1")
	if !errors.Is(err, base.ErrOrderRejected) {
		t.Errorf("an order with no credential: %v, want refused", err)
	}
	if _, err := c.Positions(context.Background()); err == nil {
		t.Error("a position stream was started with no credential")
	}
	if got := v.Sent(orderRoute); len(got) != 0 {
		t.Errorf("sent %d orders", len(got))
	}
}

// What goes out for an open and a close, and what is read back.
func TestMarketOrders(t *testing.T) {
	c, v := account(t)
	v.Reply(orderRoute, 200, served(t, "market_order.json", time.Now()))

	got, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.001, "gopen1")
	if err != nil {
		t.Fatal(err)
	}
	sent := params(t, v.Only(orderRoute))
	for key, want := range map[string]any{"market": "BTC_PERP", "side": "buy", "amount": "0.001", "clientOrderId": "gopen1"} {
		if sent[key] != want {
			t.Errorf("sent %s = %v, want %v", key, sent[key], want)
		}
	}
	for _, key := range []string{"reduceOnly", "positionSide"} {
		if _, ok := sent[key]; ok {
			t.Errorf("an open was sent with %s", key)
		}
	}
	want := domain.ExchangeOrder{ExchangeID: "whitebit", ExchangeOrderID: "5001", ClientOrderID: "gopen1", Symbol: btc, Side: domain.OrderSideBuy}
	if got.ExchangeID != want.ExchangeID || got.ExchangeOrderID != want.ExchangeOrderID ||
		got.ClientOrderID != want.ClientOrderID || got.Symbol != btc || got.Side != want.Side || got.Status != "closed" {
		t.Errorf("order = %+v", got)
	}
	for name, d := range map[string][2]decimal.Decimal{
		"filled":    {got.FilledQty, decimal.RequireFromString("0.001")},
		"requested": {got.RequestedQty, decimal.RequireFromString("0.001")},
		"average":   {got.AveragePrice, decimal.NewFromInt(45000)},
		"cost":      {got.Cost, decimal.NewFromInt(45)},
		"fee":       {got.FeeCost, decimal.RequireFromString("0.02475")},
	} {
		if !d[0].Equal(d[1]) {
			t.Errorf("%s = %s, want %s", name, d[0], d[1])
		}
	}

	v.Forget()
	v.Reply(orderRoute, 200, strings.ReplaceAll(strings.ReplaceAll(served(t, "market_order.json", time.Now()),
		`"gopen1"`, `"gclose1"`), `"buy"`, `"sell"`))
	if _, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.001, "gclose1"); err != nil {
		t.Fatal(err)
	}
	if sent := params(t, v.Only(orderRoute)); sent["reduceOnly"] != true || sent["side"] != "sell" {
		t.Errorf("a close was sent as %v, want reduce-only", sent)
	}
}

// What a failed call says of the order: a refusal only where the venue read it
// and said no, or where it was never sent.
func TestOrderErrors(t *testing.T) {
	body := func(code int, field string) string {
		return `{"code":` + strconv.Itoa(code) + `,"message":"Validation failed","errors":{"` + field + `":["no"]}}`
	}
	// unknown is the order whose result nothing says.
	var unknown error
	for _, tc := range []struct {
		name   string
		status int
		body   string
		closes bool
		want   error
	}{
		{"not enough balance", 422, body(10, "amount"), false, base.ErrOrderRejected},
		{"a bad size", 422, body(32, "amount"), false, base.ErrOrderRejected},
		{"would open the other side", 422, body(115, "reduceOnly"), false, base.ErrOrderRejected},
		{"nothing to reduce", 422, body(116, "reduceOnly"), true, base.ErrPositionAlreadyClosed},
		{"116 for an open", 422, body(116, "reduceOnly"), false, base.ErrOrderRejected},
		{"an ID in use", 422, body(36, "clientOrderId"), false, base.ErrDuplicateClientOrderID},
		{"an ID in use on a close", 422, body(30, "clientOrderId"), true, base.ErrDuplicateClientOrderID},
		{"too many requests", 429, `{"code":0,"message":"Too many requests."}`, false, base.ErrOrderRejected},
		{"too many requests, from in front", 429, `<html>slow down</html>`, false, base.ErrOrderRejected},
		{"no such key", 401, `{"code":0,"message":"Unauthorized"}`, false, base.ErrOrderRejected},
		{"no permission", 403, `{"code":0,"message":"Forbidden"}`, true, base.ErrOrderRejected},
		{"a server error", 500, `{"code":0,"message":"Internal error"}`, false, unknown},
		{"unavailable", 503, `{"code":0,"message":"Service unavailable"}`, true, unknown},
		{"a request timeout", 408, `{"code":0,"message":"Request timeout"}`, false, unknown},
		{"a proxy's error page", 422, `<html>bad</html>`, false, unknown},
		{"a redirect", 302, ``, false, unknown},
		{"a reply that does not parse", 200, `{"orderId":`, false, unknown},
		{"a reply with no order ID", 200, `{"status":"FILLED"}`, true, unknown},
		{"a reply of another order", 200, `{"orderId":7,"clientOrderId":"other","market":"BTC_PERP","side":"buy","dealMoney":"1","dealStock":"1","dealFee":"0","status":"FILLED"}`, false, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, v := account(t)
			v.Reply(orderRoute, tc.status, tc.body)
			send := c.CreateMarketOrder
			if tc.closes {
				send = c.CloseMarketOrder
			}
			got, err := send(context.Background(), btc, domain.OrderSideBuy, 0.001, "g1")
			if err == nil || got != nil {
				t.Fatalf("order = %+v, err = %v, want a failed call", got, err)
			}
			for _, sentinel := range []error{base.ErrOrderRejected, base.ErrDuplicateClientOrderID, base.ErrPositionAlreadyClosed, base.ErrOrderNotFound} {
				if errors.Is(err, sentinel) != (sentinel == tc.want) {
					t.Errorf("%v: is %q = %v", err, sentinel, errors.Is(err, sentinel))
				}
			}
			if n := len(v.Sent(orderRoute)); n != 1 {
				t.Errorf("sent %d times, want once", n)
			}
		})
	}
}

func TestOrderWhoseReplyIsLostIsNotARefusal(t *testing.T) {
	c, v := account(t)
	v.Lose(orderRoute)
	_, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.001, "g1")
	if err == nil || errors.Is(err, base.ErrOrderRejected) {
		t.Fatalf("err = %v, want an unknown order", err)
	}
	if n := len(v.Sent(orderRoute)); n != 1 {
		t.Errorf("sent %d times, want once", n)
	}
}

// A call that could not connect sent nothing.
func TestOrderThatNeverLeftIsARefusal(t *testing.T) {
	c, _ := account(t)
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	c.private.httpClient = newPrivateHTTPClient()
	c.private.baseURL = "http://" + address
	if _, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.001, "g1"); !errors.Is(err, base.ErrOrderRejected) {
		t.Errorf("err = %v, want refused", err)
	}
}

// An order that is on its way is not called off with the context.
func TestOrderIsSentOnADoneContext(t *testing.T) {
	c, v := account(t)
	v.Reply(orderRoute, 200, served(t, "market_order.json", time.Now()))
	if err := c.markets.Load(c.api.LoadMarkets); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.CreateMarketOrder(ctx, btc, domain.OrderSideBuy, 0.001, "gopen1"); err != nil {
		t.Fatal(err)
	}
}

func TestUnusableOrdersAreNotSent(t *testing.T) {
	c, v := account(t)
	for name, send := range map[string]func() error{
		"no client order ID": func() error {
			_, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 1, "")
			return err
		},
		"an ID the venue does not take": func() error {
			_, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 1, "a b")
			return err
		},
		"no size": func() error {
			_, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0, "g1")
			return err
		},
		"a negative size": func() error {
			_, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, -1, "g1")
			return err
		},
		"no side": func() error {
			_, err := c.CreateMarketOrder(context.Background(), btc, "", 1, "g1")
			return err
		},
		"a contract the venue does not list": func() error {
			_, err := c.CreateMarketOrder(context.Background(), "NOPE/USDT:USDT", domain.OrderSideBuy, 1, "g1")
			return err
		},
	} {
		if err := send(); !errors.Is(err, base.ErrOrderRejected) {
			t.Errorf("%s: %v, want refused", name, err)
		}
	}
	if n := len(v.Sent(orderRoute)); n != 0 {
		t.Errorf("sent %d orders", n)
	}
}

// A finished order is found in the history and an open one among the open. One
// the venue lists in neither is not said to be missing, ever.
func TestFetchOrderByClientID(t *testing.T) {
	c, v := account(t)
	v.Reply(openOrdersRoute, 200, `[]`)
	v.Reply(orderLogRoute, 200, served(t, "order_history.json", time.Now()))
	got, err := c.FetchOrderByClientID(context.Background(), "gopen1", btc)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExchangeOrderID != "5001" || got.Status != "closed" || !got.FilledQty.Equal(decimal.RequireFromString("0.001")) ||
		!got.AveragePrice.Equal(decimal.NewFromInt(45000)) || !got.RequestedQty.IsZero() {
		t.Errorf("order = %+v", got)
	}
	for _, route := range []string{openOrdersRoute, orderLogRoute} {
		if sent := params(t, v.Only(route)); sent["clientOrderId"] != "gopen1" || sent["market"] != "BTC_PERP" {
			t.Errorf("%s asked %v", route, sent)
		}
	}

	v.Reply(orderLogRoute, 422, notFoundInTheLog)
	v.Reply(openOrdersRoute, 200, `[{"orderId":5009,"clientOrderId":"gwork","market":"BTC_PERP","side":"buy","amount":"0.002","dealMoney":"45","dealStock":"0.001","dealFee":"0.02","left":"0.001","status":"PARTIALLY_FILLED"}]`)
	got, err = c.FetchOrderByClientID(context.Background(), "gwork", btc)
	if err != nil || got.Status != "open" || !got.RequestedQty.Equal(decimal.RequireFromString("0.002")) {
		t.Errorf("open order = %+v, err = %v", got, err)
	}

	for name, history := range map[string]struct {
		status int
		body   string
	}{
		"the venue says it found none": {422, notFoundInTheLog},
		"an empty list":                {200, `[]`},
		"a list of other orders":       {200, served(t, "order_history.json", time.Now())},
		"a failed read":                {503, `{"code":0,"message":"unavailable"}`},
	} {
		v.Reply(openOrdersRoute, 200, `[]`)
		v.Reply(orderLogRoute, history.status, history.body)
		got, err := c.FetchOrderByClientID(context.Background(), "gmissing", btc)
		if err == nil || got != nil {
			t.Errorf("%s: order = %+v, err = %v", name, got, err)
		}
		if errors.Is(err, base.ErrOrderNotFound) {
			t.Errorf("%s: %v says the order does not exist", name, err)
		}
	}
}

// position-manager reads an order right after it sent it, before the venue's
// history has it: the reply that sent it is the venue's word on it.
func TestFetchOrderFallsBackToItsReply(t *testing.T) {
	c, v := account(t)
	v.Reply(orderRoute, 200, served(t, "market_order.json", time.Now()))
	v.Reply(openOrdersRoute, 200, `[]`)
	v.Reply(orderLogRoute, 200, `[]`)
	if _, err := c.FetchOrder(context.Background(), "5001", btc); err == nil {
		t.Fatal("an order that was never seen was read")
	} else if errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("%v says the order does not exist", err)
	}
	if _, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.001, "gopen1"); err != nil {
		t.Fatal(err)
	}
	got, err := c.FetchOrder(context.Background(), "5001", btc)
	if err != nil || got.Status != "closed" || !got.FilledQty.Equal(decimal.RequireFromString("0.001")) {
		t.Fatalf("order = %+v, err = %v", got, err)
	}
	if _, err := c.FetchOrderByClientID(context.Background(), "gopen1", btc); err == nil {
		t.Error("a lookup by client order ID answered from memory: it asks the venue")
	}
	// The history, once it has it, is what is read.
	v.Reply(orderLogRoute, 200, served(t, "order_history.json", time.Now()))
	v.Forget()
	if _, err := c.FetchOrder(context.Background(), "5001", btc); err != nil {
		t.Fatal(err)
	}
	if got := params(t, v.Only(orderLogRoute))["orderId"]; got != float64(5001) {
		t.Errorf("asked for order %v", got)
	}
}

func TestOnlyTheNewestRepliesAreKept(t *testing.T) {
	c := New(discardLogger())
	for i := range finalRepliesKept + 10 {
		c.keepFinal(domain.ExchangeOrder{ExchangeOrderID: strconv.Itoa(i), Symbol: btc})
	}
	if len(c.final) != finalRepliesKept || len(c.finalIDs) != finalRepliesKept {
		t.Errorf("kept %d and %d IDs, want %d", len(c.final), len(c.finalIDs), finalRepliesKept)
	}
	if _, ok := c.finalReply("0", btc); ok {
		t.Error("the oldest is still kept")
	}
	if _, ok := c.finalReply(strconv.Itoa(finalRepliesKept+9), eth); ok {
		t.Error("a reply of another symbol answered")
	}
}

func TestSetMarginMode(t *testing.T) {
	const notHedged = `{"hedgeMode":false}`
	c, v := account(t)
	v.Reply(hedgeRoute, 200, notHedged)
	v.Reply(summaryRoute, 200, served(t, "summary.json", time.Now()))
	v.Reply(leverageRoute, 200, `{"leverage":3}`)
	ctx := context.Background()

	if err := c.SetMarginMode(ctx, btc, "isolated", 2); err == nil || !strings.Contains(err.Error(), "cross_margin_exchanges") {
		t.Errorf("isolated: %v, want a refusal that names the setting", err)
	}
	if err := c.SetMarginMode(ctx, btc, "cross", 4); err == nil {
		t.Error("a leverage the venue does not take was accepted")
	}
	if err := c.SetMarginMode(ctx, btc, "cross", 0); err != nil {
		t.Error(err)
	}
	if n := len(v.Sent("")) - len(v.Sent(marketsRoute)); n != 0 {
		t.Errorf("sent %d private requests before anything had to be", n)
	}

	// The account is at 2x already, so nothing is changed.
	if err := c.SetMarginMode(ctx, btc, "cross", 2); err != nil {
		t.Fatal(err)
	}
	if n := len(v.Sent(leverageRoute)); n != 0 {
		t.Errorf("set the leverage %d times where it was already set", n)
	}
	if err := c.SetMarginMode(ctx, btc, "cross", 3); err != nil {
		t.Fatal(err)
	}
	if got := params(t, v.Only(leverageRoute))["leverage"]; got != float64(3) {
		t.Errorf("set leverage %v, want 3", got)
	}

	v.Forget()
	v.Reply(leverageRoute, 422, `{"code":113,"message":"Validation failed","errors":{"leverage":["there are open positions"]}}`)
	if err := c.SetMarginMode(ctx, btc, "cross", 3); err == nil || !strings.Contains(err.Error(), "whole account") {
		t.Errorf("err = %v", err)
	}
	v.Forget()
	for _, hedge := range []string{`{"hedgeMode":true}`, `{}`} {
		v.Reply(hedgeRoute, 200, hedge)
		if err := c.SetMarginMode(ctx, btc, "cross", 3); err == nil {
			t.Errorf("hedge mode %s was accepted", hedge)
		}
	}
	if n := len(v.Sent(leverageRoute)); n != 0 {
		t.Errorf("an account in hedge mode had its leverage set %d times", n)
	}
	if err := c.TransferIsolatedMargin(ctx, btc, domain.PositionSideLong, 1); err == nil {
		t.Error("margin was added to a position on a venue with none")
	}
}

func TestPositions(t *testing.T) {
	c, v := account(t)
	v.Reply(positionsRoute, 200, served(t, "positions.json", time.Now()))
	v.Reply(summaryRoute, 200, served(t, "summary.json", time.Now()))
	ctx := context.Background()

	got, err := c.FetchPositions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("positions = %+v, want the two perpetuals and no spot margin one", got)
	}
	long, short := got[0], got[1]
	if long.Symbol != btc || long.Side != domain.PositionSideLong || !long.Contracts.Equal(decimal.RequireFromString("0.001")) ||
		!long.EntryPrice.Equal(decimal.NewFromInt(45000)) || long.MarginMode != "cross" ||
		!long.Leverage.Equal(decimal.NewFromInt(2)) || !long.UnrealizedPnL.Equal(decimal.RequireFromString("0.25")) ||
		!long.LiquidationPrice.Equal(decimal.NewFromInt(23000)) || !long.InitialMargin.Equal(decimal.RequireFromString("22.5")) {
		t.Errorf("long = %+v", long)
	}
	if short.Symbol != eth || short.Side != domain.PositionSideShort || !short.Contracts.Equal(decimal.RequireFromString("0.01")) ||
		!short.LiquidationPrice.IsZero() {
		t.Errorf("short = %+v", short)
	}

	one, err := c.FetchPosition(ctx, eth)
	if err != nil || one == nil || one.Side != domain.PositionSideShort {
		t.Errorf("position of ETH = %+v, err = %v", one, err)
	}

	v.Reply(positionsRoute, 200, `[]`)
	v.Forget()
	if one, err := c.FetchPosition(ctx, btc); err != nil || one != nil {
		t.Errorf("flat: %+v, %v", one, err)
	}
	if got := params(t, v.Only(positionsRoute))["market"]; got != "BTC_PERP" {
		t.Errorf("asked for %v", got)
	}

	// A reply that is not a list of readable positions is never "flat".
	for _, body := range []string{
		`{}`, `{"result":[]}`, `null`,
		`[{"market":"BTC_PERP","basePrice":"1"}]`,
		`[{"market":"BTC_PERP","amount":"x","basePrice":"1"}]`,
		`[{"market":"BTC_PERP","amount":"1","basePrice":""}]`,
		`[{"amount":"1","basePrice":"1"}]`,
	} {
		v.Reply(positionsRoute, 200, body)
		if got, err := c.FetchPositions(ctx); err == nil {
			t.Errorf("%s was read as %+v", body, got)
		}
	}
	// Two positions of one market are hedge mode.
	v.Reply(positionsRoute, 200, `[{"market":"BTC_PERP","amount":"1","basePrice":"1"},{"market":"BTC_PERP","amount":"-1","basePrice":"1"}]`)
	if _, err := c.FetchPosition(ctx, btc); err == nil {
		t.Error("two positions of one market were read as one")
	}
}

func TestBalance(t *testing.T) {
	c, v := account(t)
	v.Reply(balanceRoute, 200, served(t, "balance_summary.json", time.Now()))
	v.Reply(summaryRoute, 200, served(t, "summary.json", time.Now()))
	got, err := c.FetchBalance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("balances = %+v", got)
	}
	usdt := got[1]
	// What is free of USDT is what margin is free.
	if usdt.Currency != "USDT" || !usdt.Total.Equal(decimal.NewFromInt(100)) ||
		!usdt.Free.Equal(decimal.NewFromInt(70)) || !usdt.Used.Equal(decimal.NewFromInt(30)) {
		t.Errorf("USDT = %+v", usdt)
	}
	if got[0].Currency != "BTC" || !got[0].Free.Equal(decimal.RequireFromString("0.5")) {
		t.Errorf("BTC = %+v", got[0])
	}
	v.Reply(balanceRoute, 200, `{}`)
	if _, err := c.FetchBalance(context.Background()); err == nil {
		t.Error("an object was read as no balances")
	}
}

func TestFetchTrades(t *testing.T) {
	c, v := account(t)
	now := time.Now().Add(-time.Hour)
	v.Reply(dealsRoute, 200, served(t, "executed_history.json", now))

	got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: now.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "101" || got[1].ID != "103" {
		t.Fatalf("trades = %+v, want the two, oldest first", got)
	}
	open := got[0]
	if open.OrderID != "5001" || open.Symbol != btc || open.Side != domain.OrderSideBuy || open.Liquidity != "taker" ||
		!open.Price.Equal(decimal.NewFromInt(45000)) || !open.Amount.Equal(decimal.RequireFromString("0.001")) ||
		!open.FeeCost.Equal(decimal.RequireFromString("0.02475")) || open.FeeCurrency != "USDT" || open.Forced != "" ||
		!open.Timestamp.Equal(time.UnixMicro((now.Unix()+100)*1_000_000+500_000).UTC()) {
		t.Errorf("trade = %+v", open)
	}
	one, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "5002", Since: now.Add(-time.Hour)})
	if err != nil || len(one) != 1 || one[0].ID != "103" {
		t.Errorf("trades of one order = %+v, err = %v", one, err)
	}

	for prefix, want := range map[string]domain.ForcedClose{
		"liquidation_5002_!": domain.ForcedLiquidation,
		"adl_5002_!":         domain.ForcedADL,
		"gclose1":            "",
		"":                   "",
	} {
		v.Reply(dealsRoute, 200, strings.ReplaceAll(served(t, "executed_history.json", now), `"gclose1"`, `"`+prefix+`"`))
		got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "5002"})
		if err != nil || len(got) != 1 {
			t.Fatalf("%q: %+v, %v", prefix, got, err)
		}
		if got[0].Forced != want {
			t.Errorf("an order of %q is marked %q, want %q", prefix, got[0].Forced, want)
		}
	}

	v.Reply(dealsRoute, 200, `{"BTC_PERP":[{"id":1,"orderId":2,"side":"buy","amount":"1","price":"0","fee":"0","time":1}]}`)
	if _, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc}); err == nil {
		t.Error("a trade with no price was read")
	}
}

// The venue answers for 31 days at a time and six months back.
func TestTradesAreReadInWindowsAndPages(t *testing.T) {
	c, v := account(t)
	var spans [][2]float64
	v.Handle(dealsRoute, func(r privatetest.Request) (int, string) {
		var p map[string]any
		r.JSON(t, &p)
		from, to := p["startDate"].(float64), p["endDate"].(float64)
		if p["offset"].(float64) == 0 {
			spans = append(spans, [2]float64{from, to})
		}
		if p["limit"].(float64) != tradesPage {
			t.Errorf("limit %v", p["limit"])
		}
		return 200, `[]`
	})
	if _, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: time.Now().Add(-100 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if len(spans) != 4 {
		t.Fatalf("%d windows for 100 days, want 4", len(spans))
	}
	for i, s := range spans {
		if s[1]-s[0] > (31 * 24 * time.Hour).Seconds() {
			t.Errorf("window %d is %v s, over 31 days", i, s[1]-s[0])
		}
		if i > 0 && s[0] > spans[i-1][1] {
			t.Errorf("window %d leaves a gap", i)
		}
	}
	spans = nil
	if _, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: time.Now().Add(-400 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if oldest := time.Unix(int64(spans[0][0]), 0); time.Since(oldest) > historyReach {
		t.Errorf("asked from %v, before the venue's history", oldest)
	}

	// A full page is followed by the next.
	var offsets []float64
	v.Handle(dealsRoute, func(r privatetest.Request) (int, string) {
		var p map[string]any
		r.JSON(t, &p)
		offset := p["offset"].(float64)
		offsets = append(offsets, offset)
		n := tradesPage
		if offset > 0 {
			n = 1
		}
		rows := make([]map[string]any, n)
		for i := range rows {
			rows[i] = map[string]any{"id": int(offset) + i + 1, "orderId": 9, "side": "buy", "amount": "1", "price": "1", "fee": "0", "time": time.Now().Unix()}
		}
		return 200, privatetest.Encode(t, rows)
	})
	got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: time.Now().Add(-time.Hour)})
	if err != nil || len(got) != tradesPage+1 || len(offsets) != 2 || offsets[1] != tradesPage {
		t.Errorf("%d trades in pages at %v, err = %v", len(got), offsets, err)
	}
}

func TestFundingHistory(t *testing.T) {
	c, v := account(t)
	at := time.Now().Add(-time.Hour)
	v.Reply(dealsRoute, 200, served(t, "executed_history.json", at))
	v.Reply(positionsRoute, 200, `[{"market":"ETH_PERP","amount":"1","basePrice":"1"},{"market":"BTC_USDT","amount":"1","basePrice":"1"}]`)
	asked := map[string]int{}
	v.Handle(fundingRoute, func(r privatetest.Request) (int, string) {
		var p map[string]any
		r.JSON(t, &p)
		market := p["market"].(string)
		asked[market]++
		if market != "BTC_PERP" {
			return 200, `{"limit":100,"offset":0}`
		}
		return 200, served(t, "funding_payments.json", at)
	})

	got, err := c.fetchFundingHistory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 2 || asked["BTC_PERP"] != 1 || asked["ETH_PERP"] != 1 {
		t.Errorf("asked %v, want the traded market and the held one", asked)
	}
	if len(got) != 1 || got[0].Symbol != btc || got[0].Currency != "USDT" ||
		!got[0].Amount.Equal(decimal.RequireFromString("-0.0123")) || got[0].ID == "" ||
		!got[0].Timestamp.Equal(time.Unix(at.Unix()+120, 0).UTC()) {
		t.Errorf("payments = %+v", got)
	}

	for _, body := range []string{`{}`, `{"records":{}}`, `{"records":[{"market":"ETH_PERP","fundingTime":"1","fundingAmount":"1"}]}`, `{"records":[{"market":"BTC_PERP","fundingAmount":"1"}]}`} {
		v.Reply(fundingRoute, 200, body)
		if _, err := c.fetchFundingHistory(context.Background()); err == nil {
			t.Errorf("%s was read", body)
		}
	}
}

// ledgerVenue answers every list the ledger is put together from.
func ledgerVenue(t *testing.T, at time.Time) (*Client, *privatetest.Venue) {
	t.Helper()
	c, v := account(t)
	v.Reply(dealsRoute, 200, served(t, "executed_history.json", at))
	v.Reply(pnlRoute, 200, served(t, "positions_history.json", at))
	v.Reply(positionsRoute, 200, `[]`)
	v.Reply(fundingRoute, 200, served(t, "funding_payments.json", at))
	v.Reply(transfersRoute, 200, served(t, "transfers.json", at))
	return c, v
}

func TestLedger(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	c, v := ledgerVenue(t, at)
	since := at
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: since})
	if err != nil {
		t.Fatal(err)
	}
	if page.Full {
		t.Error("a short ledger says it may hold more")
	}
	types := map[string]int{}
	sum := decimal.Zero
	keys := map[string]bool{}
	for i, e := range page.Entries {
		types[e.Type]++
		sum = sum.Add(e.Change)
		if e.Key == "" || keys[e.Key] || e.Currency != "USDT" || e.Timestamp.IsZero() || !e.Other().IsZero() && e.Type != rowTransfer {
			t.Errorf("row %+v", e)
		}
		keys[e.Key] = true
		if i > 0 && e.Timestamp.Before(page.Entries[i-1].Timestamp) {
			t.Error("rows are not oldest first")
		}
	}
	// Two fees, the close's P&L (the open realized none), one payment, and the
	// transfers into and out of collateral, not the one past it.
	if types[rowFee] != 2 || types[rowPnL] != 1 || types[rowFunding] != 1 || types[rowTransfer] != 2 {
		t.Fatalf("rows = %v", types)
	}
	want := decimal.RequireFromString("-0.02475").Add(decimal.RequireFromString("-0.025135")).
		Add(decimal.RequireFromString("0.7")).Add(decimal.RequireFromString("-0.0123")).Add(decimal.NewFromInt(95))
	if !sum.Equal(want) {
		t.Errorf("the rows move %s, want %s", sum, want)
	}
	if got := params(t, v.Only(pnlRoute))["startDate"].(float64); since.Unix()-int64(got) != int64(positionsLookback.Seconds()) {
		t.Errorf("the positions history was asked from %v", got)
	}

	// The same rows have the same keys when read again.
	again, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: since})
	if err != nil {
		t.Fatal(err)
	}
	for i := range again.Entries {
		if again.Entries[i].Key != page.Entries[i].Key {
			t.Errorf("key %q became %q", page.Entries[i].Key, again.Entries[i].Key)
		}
	}
}

// A key without the transfer permission, as Gembo's should be, gives a ledger
// with no transfers. Any other failure fails the read.
func TestLedgerWithoutTheTransferPermission(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	c, v := ledgerVenue(t, at)
	v.Reply(transfersRoute, 403, `{"code":0,"message":"This action is unauthorized."}`)
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: at})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range page.Entries {
		if e.Type == rowTransfer {
			t.Errorf("row %+v", e)
		}
	}
	if len(page.Entries) != 4 {
		t.Errorf("%d rows, want the other 4", len(page.Entries))
	}
	v.Reply(transfersRoute, 503, `{"code":0,"message":"unavailable"}`)
	if _, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: at}); err == nil {
		t.Error("a failed read of the transfers was taken as none")
	}
}

// The canned lists, read as a position that traded them.
func TestLedgerReconcilesWithItsPosition(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	c, _ := ledgerVenue(t, at)
	// From the open on: the helper takes the first row's time for the position's,
	// and the close within a minute of it.
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: at.Add(100 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	got := reconciletest.Run(t, exchangeID, btc, page, []reconciletest.Fill{
		{TradeID: "101", OrderID: "5001", Fee: "0.02475", FeeCurrency: "USDT"},
		{TradeID: "103", OrderID: "5002", Fee: "0.025135", FeeCurrency: "USDT", Close: true},
	}, "0.7", "-0.0123")

	if got.Position.Status != domain.ReconcileMatches || len(got.Position.Issues) != 0 {
		t.Fatalf("status = %s, issues = %v, want matches", got.Position.Status, got.Position.Issues)
	}
	if n := len(got.Position.Entries); n != 4 {
		t.Errorf("matched %d rows, want the 2 fees, the P&L and the funding", n)
	}
	if len(got.Unowned) != 1 || got.Unowned[0].Type != rowTransfer {
		t.Errorf("unowned = %+v, want the transfer out", got.Unowned)
	}
}

// The venue states no listing date, so a suite asks whether a contract was traded
// on a given day.
func TestTradedOn(t *testing.T) {
	c, v := account(t)
	const route = "GET whitebit.com" + pathKline
	at := time.Unix(1_700_000_000, 0)
	candle := func(volume string) string {
		return `[1699990000,"1","1","1","1","` + volume + `","0"]`
	}
	for rows, want := range map[string]bool{
		``:                                 false,
		candle("0") + "," + candle("0"):    false,
		candle("0") + "," + candle("12.5"): true,
	} {
		v.Reply(route, 200, `{"success":true,"message":null,"result":[`+rows+`]}`)
		if got, err := c.TradedOn(context.Background(), btc, at); err != nil || got != want {
			t.Errorf("%q: %v, %v, want %v", rows, got, err, want)
		}
	}
	asked := v.Sent(route)[0].Query
	if asked.Get("market") != "BTC_PERP" || asked.Get("start") != "1699913600" || asked.Get("end") != "1700000000" {
		t.Errorf("asked %v", asked)
	}
	for _, reply := range []string{
		`{}`, `{"success":false,"result":[]}`, `{"success":true,"result":[[1699990000,"1"]]}`,
		`{"success":true,"result":[` + candle("much") + `]}`,
	} {
		v.Reply(route, 200, reply)
		if _, err := c.TradedOn(context.Background(), btc, at); err == nil {
			t.Errorf("%s was read", reply)
		}
	}
	v.Reply(route, 503, `{}`)
	if _, err := c.TradedOn(context.Background(), btc, at); err == nil {
		t.Error("a failed read was taken as an answer")
	}
}
