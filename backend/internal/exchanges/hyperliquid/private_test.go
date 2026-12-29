// Private paths against canned replies: the requests the adapter sends and what
// it makes of the answers, with no credentials and no network. The shape of the
// reads was seen on public accounts on 2026-12-29; what the exchange endpoint
// answers is written from the venue's documentation. See
// internal/exchanges/base/privatetest.

package hyperliquid

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/pkg/reconcile/reconciletest"
)

const (
	mainWallet = "0xABCDEF1111111111111111111111111111111111"
	clientID   = "g0123456789abcdef0123456789abcde"
	cloid      = "0xe0123456789abcdef0123456789abcde"

	exchangeRoute = "POST api.hyperliquid.xyz/exchange"

	btcBook = `{"coin":"BTC","time":1,"levels":[[{"px":"94999.0","sz":"1","n":1}],[{"px":"95001.0","sz":"1","n":1}]]}`
)

// privateClient is a client with a credential made for the test, whose API
// wallet is returned, against a fake Hyperliquid. Any action it is not told to
// expect fails the test, those CCXT would send of its own among them.
func privateClient(t *testing.T) (*Client, *infoVenue, common.Address) {
	t.Helper()
	v := newInfoVenue(t)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	c := New(discardLogger(), WithAPIKey(mainWallet), WithSecret("0x"+hex.EncodeToString(crypto.FromECDSA(key))))
	v.Install(c.api)
	c.configure = func(api *ccxtpro.Hyperliquid) { v.Install(api) }
	v.reply("l2Book", 200, btcBook)
	return c, v, crypto.PubkeyToAddress(key.PublicKey)
}

// The venue's signature, made here from its documentation alone: the action in
// msgpack with its fields in the venue's order, the nonce and a zero byte for "no
// vault" are hashed, and the hash is signed as the connectionId of an EIP-712
// "Agent". pack and digest are checked against the vectors of the venue's SDK.

type field struct {
	key   string
	value any
}

func pack(v any) []byte {
	switch v := v.(type) {
	case []field:
		out := []byte{0x80 | byte(len(v))}
		for _, f := range v {
			out = append(append(out, pack(f.key)...), pack(f.value)...)
		}
		return out
	case []any:
		out := []byte{0x90 | byte(len(v))}
		for _, item := range v {
			out = append(out, pack(item)...)
		}
		return out
	case string:
		if len(v) < 32 {
			return append([]byte{0xa0 | byte(len(v))}, v...)
		}
		return append([]byte{0xd9, byte(len(v))}, v...)
	case bool:
		if v {
			return []byte{0xc3}
		}
		return []byte{0xc2}
	case int64:
		switch {
		case v >= 0 && v < 1<<7:
			return []byte{byte(v)}
		case v >= 0 && v < 1<<8:
			return []byte{0xcc, byte(v)}
		case v >= 0 && v < 1<<16:
			return binary.BigEndian.AppendUint16([]byte{0xcd}, uint16(v))
		case v >= 0 && v < 1<<32:
			return binary.BigEndian.AppendUint32([]byte{0xce}, uint32(v))
		case v >= 0:
			return binary.BigEndian.AppendUint64([]byte{0xcf}, uint64(v))
		case v >= -1<<5:
			return []byte{byte(v)}
		case v >= -1<<7:
			return []byte{0xd0, byte(v)}
		case v >= -1<<15:
			return binary.BigEndian.AppendUint16([]byte{0xd1}, uint16(v))
		case v >= -1<<31:
			return binary.BigEndian.AppendUint32([]byte{0xd2}, uint32(v))
		}
		return binary.BigEndian.AppendUint64([]byte{0xd3}, uint64(v))
	}
	panic(reflect.TypeOf(v))
}

func actionHash(action []field, nonce int64) []byte {
	return crypto.Keccak256(append(binary.BigEndian.AppendUint64(pack(action), uint64(nonce)), 0))
}

func digest(connectionID []byte) []byte {
	k := func(parts ...[]byte) []byte { return crypto.Keccak256(parts...) }
	domainSeparator := k(
		k([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")),
		k([]byte("Exchange")), k([]byte("1")), common.LeftPadBytes(big.NewInt(1337).Bytes(), 32), make([]byte, 32))
	agent := k(k([]byte("Agent(string source,bytes32 connectionId)")), k([]byte("a")), connectionID)
	return k([]byte{0x19, 0x01}, domainSeparator, agent)
}

func wantOrder(asset int64, buy bool, price, size string, reduceOnly bool, tif, cloid string) []field {
	order := []field{{"a", asset}, {"b", buy}, {"p", price}, {"s", size}, {"r", reduceOnly},
		{"t", []field{{"limit", []field{{"tif", tif}}}}}}
	if cloid != "" {
		order = append(order, field{"c", cloid})
	}
	return []field{{"type", "order"}, {"orders", []any{order}}, {"grouping", "na"}}
}

// The vectors are of tests/signing_test.py of hyperliquid-python-sdk.
func TestTheTestsSignatureIsTheVenues(t *testing.T) {
	hash := actionHash(wantOrder(4, true, "1670.1", "0.0147", false, "Ioc", ""), 1677777606040)
	if got := hex.EncodeToString(hash); got != "0fcbeda5ae3c4950a548021552a4fea2226858c4453571bf3f24ba017eac2908" {
		t.Errorf("action hash = %s", got)
	}

	key, err := crypto.HexToECDSA("0123456789012345678901234567890123456789012345678901234567890123")
	if err != nil {
		t.Fatal(err)
	}
	for cloid, want := range map[string][2]string{
		"": {"d65369825a9df5d80099e513cce430311d7d26ddf477f5b3a33d2806b100d78e",
			"2b54116ff64054968aa237c20ca9ff68000f977c93289157748a3162b6ea940e"},
		"0x00000000000000000000000000000001": {"41ae18e8239a56cacbc5dad94d45d0b747e5da11ad564077fcac71277a946e3",
			"3c61f667e747404fe7eea8f90ab0e76cc12ce60270438b2058324681a00116da"},
	} {
		sig, err := crypto.Sign(digest(actionHash(wantOrder(1, true, "100", "100", false, "Gtc", cloid), 0)), key)
		if err != nil {
			t.Fatal(err)
		}
		for i, part := range [][]byte{sig[:32], sig[32:64]} {
			number, _ := new(big.Int).SetString(want[i], 16)
			if new(big.Int).SetBytes(part).Cmp(number) != 0 {
				t.Errorf("cloid %q: part %d = %x, want %s", cloid, i, part, want[i])
			}
		}
	}
}

// signedAction checks that r is want, signed by the API wallet, with a nonce that
// is the time and nothing beside it.
func signedAction(t *testing.T, r privatetest.Request, agent common.Address, want []field) int64 {
	t.Helper()
	var sent struct {
		Action    any   `json:"action"`
		Nonce     int64 `json:"nonce"`
		Signature struct {
			R string `json:"r"`
			S string `json:"s"`
			V byte   `json:"v"`
		} `json:"signature"`
	}
	r.JSON(t, &sent)
	if got, _ := json.Marshal(sent.Action); string(got) != string(asJSON(t, want)) {
		t.Errorf("sent the action\n%s\nwant\n%s", got, asJSON(t, want))
	}
	sig := append(common.LeftPadBytes(common.FromHex(sent.Signature.R), 32), common.LeftPadBytes(common.FromHex(sent.Signature.S), 32)...)
	pub, err := crypto.SigToPub(digest(actionHash(want, sent.Nonce)), append(sig, sent.Signature.V-27))
	if err != nil {
		t.Fatal(err)
	}
	if got := crypto.PubkeyToAddress(*pub); got != agent {
		t.Errorf("the action is signed by %s, want the API wallet %s", got, agent)
	}
	if off := time.Since(time.UnixMilli(sent.Nonce)); off > time.Minute || off < -time.Minute {
		t.Errorf("nonce = %d, want the time in milliseconds", sent.Nonce)
	}
	if strings.Contains(strings.ToLower(r.Body), strings.ToLower(mainWallet)) {
		t.Error("the action names the main wallet")
	}
	return sent.Nonce
}

// asJSON is an action as JSON with its keys sorted, as encoding/json sorts a map's.
func asJSON(t *testing.T, v any) []byte {
	t.Helper()
	var plain func(any) any
	plain = func(v any) any {
		switch v := v.(type) {
		case []field:
			out := map[string]any{}
			for _, f := range v {
				out[f.key] = plain(f.value)
			}
			return out
		case []any:
			out := make([]any, len(v))
			for i := range v {
				out[i] = plain(v[i])
			}
			return out
		}
		return v
	}
	out, err := json.Marshal(plain(v))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func orderReply(status string) string {
	return `{"status":"ok","response":{"type":"order","data":{"statuses":[` + status + `]}}}`
}

func TestPrivateCreateMarketOrder(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(exchangeRoute, 200, orderReply(`{"filled":{"totalSz":"0.01","avgPx":"95001.5","oid":77738308}}`))

	got, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, clientID)
	if err != nil {
		t.Fatal(err)
	}
	// 5 % past the best ask, to a whole number above five figures.
	signedAction(t, v.Only(exchangeRoute), agent, wantOrder(0, true, "99752", "0.01", false, "Ioc", cloid))
	if got.ExchangeOrderID != "77738308" || got.ClientOrderID != clientID || got.Status != "closed" || got.Symbol != btc ||
		got.FilledQty.String() != "0.01" || got.AveragePrice.String() != "95001.5" || got.Side != domain.OrderSideBuy {
		t.Errorf("order = %+v", got)
	}
}

func TestPrivateCloseMarketOrderIsReduceOnly(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(exchangeRoute, 200, orderReply(`{"filled":{"totalSz":"0.01","avgPx":"94999","oid":77738309}}`))

	if _, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, clientID); err != nil {
		t.Fatal(err)
	}
	signedAction(t, v.Only(exchangeRoute), agent, wantOrder(0, false, "90249", "0.01", true, "Ioc", cloid))
}

// The venue names a contract by its index and kPEPE is the third.
func TestPrivateOrderOfAThousandUnitContract(t *testing.T) {
	c, v, agent := privateClient(t)
	v.reply("l2Book", 200, `{"coin":"kPEPE","time":1,"levels":[[{"px":"0.011999"}],[{"px":"0.012001"}]]}`)
	v.Reply(exchangeRoute, 200, orderReply(`{"filled":{"totalSz":"900","avgPx":"0.012","oid":5}}`))

	if _, err := c.CreateMarketOrder(context.Background(), pepe, domain.OrderSideBuy, 900, clientID); err != nil {
		t.Fatal(err)
	}
	signedAction(t, v.Only(exchangeRoute), agent, wantOrder(2, true, "0.012602", "900", false, "Ioc", cloid))
	if asked := v.asked("l2Book"); len(asked) != 1 || asked[0]["coin"] != "kPEPE" {
		t.Errorf("asked for the book of %v", asked)
	}
}

func TestLimitIsAPriceTheVenueTakes(t *testing.T) {
	for _, tc := range []struct {
		best         string
		sizeDecimals int32
		buy, sell    string
	}{
		{"95001", 5, "99752", "90250"},
		{"3456.7", 4, "3629.6", "3283.8"},
		{"123.456", 2, "129.63", "117.28"},
		{"9.9", 1, "10.395", "9.405"},
		{"0.012001", 0, "0.012602", "0.0114"},
		{"0.00001234", 0, "0.000013", "0.000011"},
		{"0.000001", 0, "0.000002", "0.000001"}, // never nothing
		{"0.5", 6, "1", "1"},
	} {
		k := contract{sizeDecimals: tc.sizeDecimals}
		if got := k.limit(dec(tc.best), true).String(); got != tc.buy {
			t.Errorf("buy at %s: %s, want %s", tc.best, got, tc.buy)
		}
		if got := k.limit(dec(tc.best), false).String(); got != tc.sell {
			t.Errorf("sell at %s: %s, want %s", tc.best, got, tc.sell)
		}
	}
}

// What a failed call says about the order (issue #67).
func TestPrivateOrderErrors(t *testing.T) {
	type verdict struct{ rejected, duplicate, alreadyClosed bool }
	for name, tc := range map[string]struct {
		body   string
		status int
		lost   bool
		want   verdict
	}{
		"refused for margin":     {body: orderReply(`{"error":"Insufficient margin to place order. asset=0"}`), want: verdict{rejected: true}},
		"nothing in the book":    {body: orderReply(`{"error":"Order could not immediately match against any resting orders. asset=0"}`), want: verdict{rejected: true}},
		"under the minimum":      {body: orderReply(`{"error":"Order must have minimum value of $10. asset=0"}`), want: verdict{rejected: true}},
		"a text CCXT has not":    {body: orderReply(`{"error":"Something new."}`), want: verdict{rejected: true}},
		"nothing to reduce":      {body: orderReply(`{"error":"Reduce only order would increase position. asset=0"}`), want: verdict{alreadyClosed: true}},
		"a duplicate client ID":  {body: orderReply(`{"error":"Duplicate cloid."}`), want: verdict{duplicate: true}},
		"an unapproved wallet":   {body: `{"status":"err","response":"User or API Wallet 0x01 does not exist."}`, want: verdict{rejected: true}},
		"no deposit":             {body: `{"status":"err","response":"Must deposit before performing actions. User: 0x01"}`, want: verdict{rejected: true}},
		"a nonce taken before":   {body: `{"status":"err","response":"Invalid nonce: duplicate nonce 1"}`},
		"an empty reply":         {body: `{}`},
		"no status of the order": {body: orderReply(``)},
		"a status not known":     {body: orderReply(`"waitingForFill"`)},
		"not JSON":               {body: `oops`},
		"unavailable":            {body: `{"error":"x"}`, status: http.StatusBadGateway},
		"no reply":               {lost: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, v, _ := privateClient(t)
			if tc.lost {
				v.Lose(exchangeRoute)
			} else {
				v.Reply(exchangeRoute, max(200, tc.status), tc.body)
			}
			got, err := c.CloseMarketOrder(context.Background(), btc, domain.OrderSideSell, 0.01, clientID)
			if err == nil {
				t.Fatalf("got %+v, want an error", got)
			}
			said := verdict{
				errors.Is(err, base.ErrOrderRejected),
				errors.Is(err, base.ErrDuplicateClientOrderID),
				errors.Is(err, base.ErrPositionAlreadyClosed),
			}
			if said != tc.want {
				t.Errorf("said %+v, want %+v: %v", said, tc.want, err)
			}
		})
	}
}

// An order that cannot be sent as it was asked for is not sent.
func TestPrivateOrderNotSent(t *testing.T) {
	for name, tc := range map[string]struct {
		symbol, id string
		amount     float64
		book       string
	}{
		"another form of client ID": {btc, "order-1", 0.01, btcBook},
		"no client ID":              {btc, "", 0.01, btcBook},
		"a size between steps":      {btc, clientID, 0.0100001, btcBook},
		"no size":                   {btc, clientID, 0, btcBook},
		"a contract it has not":     {"NOPE/USDT:USDT", clientID, 1, btcBook},
		"CCXT's name of a contract": {"BTC/USDC:USDC", clientID, 0.01, btcBook},
		"a book with no asks":       {btc, clientID, 0.01, `{"levels":[[{"px":"1"}],[]]}`},
		"a book it cannot read":     {btc, clientID, 0.01, `{}`},
	} {
		c, v, _ := privateClient(t)
		v.reply("l2Book", 200, tc.book)
		_, err := c.CreateMarketOrder(context.Background(), tc.symbol, domain.OrderSideBuy, tc.amount, tc.id)
		if !errors.Is(err, base.ErrOrderRejected) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
		if sent := v.Sent(exchangeRoute); len(sent) != 0 {
			t.Errorf("%s: sent %d actions", name, len(sent))
		}
	}
}

// Every client order ID Gembo derives becomes a cloid, and is found again in it.
func TestCloid(t *testing.T) {
	if got := cloidOf(clientID); got != cloid || clientIDOf(got) != clientID {
		t.Errorf("cloid = %s, and back %s", got, clientIDOf(got))
	}
	for _, other := range []string{"", "0x00000000000000000000000000000001"} {
		if got := clientIDOf(other); got != other {
			t.Errorf("%q became %q", other, got)
		}
	}
}

// orderStatus is the venue's reply about order 5003, a sell of 0.01 BTC placed
// when user_fills.json's fills were made.
func orderStatus(status, left string) string {
	at := strconv.FormatInt(time.Now().Add(-time.Hour).UnixMilli(), 10)
	return `{"status":"order","order":{"order":{"coin":"BTC","side":"A","limitPx":"90250.0","sz":"` + left +
		`","oid":5003,"timestamp":` + at + `,"triggerCondition":"N/A","isTrigger":false,"triggerPx":"0.0","children":[],` +
		`"isPositionTpsl":false,"reduceOnly":true,"orderType":"Limit","origSz":"0.01","tif":"Ioc","cloid":"` + cloid +
		`"},"status":"` + status + `","statusTimestamp":` + at + `}}`
}

func TestPrivateFetchOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		status, left          string
		state, filled, avg, f string
	}{
		"filled":                      {"filled", "0.0", "closed", "0.01", "95070", "0.427815"},
		"cancelled with none filled":  {"iocCancelRejected", "0.01", "rejected", "0", "0", "0"},
		"cancelled for margin":        {"marginCanceled", "0.01", "canceled", "0", "0", "0"},
		"resting":                     {"open", "0.01", "open", "0", "0", "0"},
		"a status that is not known":  {"somethingNew", "0.01", "open", "0", "0", "0"},
		"fills not all listed so far": {"filled", "-0.001", "open", "0.011", "0", "0"},
	} {
		c, v, _ := privateClient(t)
		v.reply("orderStatus", 200, orderStatus(tc.status, tc.left))
		v.reply("userFillsByTime", 200, privatetest.Read(t, "user_fills.json"))

		got, err := c.FetchOrder(context.Background(), "5003", btc)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got.Status != tc.state || got.FilledQty.String() != tc.filled || got.AveragePrice.String() != tc.avg ||
			got.FeeCost.String() != tc.f || got.ExchangeOrderID != "5003" || got.ClientOrderID != clientID ||
			got.Side != domain.OrderSideSell || got.RequestedQty.String() != "0.01" || got.Symbol != btc {
			t.Errorf("%s: order = %+v", name, got)
		}
		asked := v.asked("orderStatus")
		if len(asked) != 1 || asked[0]["oid"] != 5003.0 || asked[0]["user"] != strings.ToLower(mainWallet) {
			t.Errorf("%s: asked %v", name, asked)
		}
	}
}

// What an order took before the rest was cancelled is what it filled.
func TestPrivateFetchOrderFilledInPart(t *testing.T) {
	c, v, _ := privateClient(t)
	v.reply("orderStatus", 200, strings.Replace(orderStatus("canceled", "0.005"), `"origSz":"0.01"`, `"origSz":"0.015"`, 1))
	v.reply("userFillsByTime", 200, privatetest.Read(t, "user_fills.json"))

	got, err := c.FetchOrder(context.Background(), "5003", btc)
	if err != nil || got.Status != "closed" || got.FilledQty.String() != "0.01" || got.RequestedQty.String() != "0.015" {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestPrivateFetchOrderByClientID(t *testing.T) {
	c, v, _ := privateClient(t)
	v.reply("orderStatus", 200, orderStatus("open", "0.01"))
	got, err := c.FetchOrderByClientID(context.Background(), clientID, btc)
	if err != nil || got.ExchangeOrderID != "5003" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if asked := v.asked("orderStatus"); asked[0]["oid"] != cloid {
		t.Errorf("asked for %v", asked[0]["oid"])
	}

	v.reply("orderStatus", 200, `{"status":"unknownOid"}`)
	if _, err := c.FetchOrderByClientID(context.Background(), clientID, btc); !errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("err = %v, want not found", err)
	}
	for _, failed := range []string{`{}`, `null`, `[]`, `{"status":"order"}`, orderStatus("open", "x")} {
		v.reply("orderStatus", 200, failed)
		if _, err := c.FetchOrderByClientID(context.Background(), clientID, btc); err == nil || errors.Is(err, base.ErrOrderNotFound) {
			t.Errorf("%s: err = %v: a lookup that failed is not an order that does not exist", failed, err)
		}
	}
	v.reply("orderStatus", 500, `null`)
	if _, err := c.FetchOrderByClientID(context.Background(), clientID, btc); err == nil || errors.Is(err, base.ErrOrderNotFound) {
		t.Errorf("err = %v: a lookup that failed is not an order that does not exist", err)
	}
}

func TestPrivateFetchTrades(t *testing.T) {
	c, v, _ := privateClient(t)
	v.reply("userFillsByTime", 200, privatetest.Read(t, "user_fills.json"))
	since := time.Now().Add(-2 * time.Hour)

	got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "5003", Since: since})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	asked := v.asked("userFillsByTime")
	if len(asked) != 1 || asked[0]["user"] != strings.ToLower(mainWallet) || asked[0]["startTime"] != float64(since.UnixMilli()) {
		t.Errorf("asked %v", asked)
	}
	first := got[0]
	if first.ID != "103" || first.OrderID != "5003" || first.Side != domain.OrderSideSell || first.Amount.String() != "0.004" ||
		first.Price.String() != "95100" || first.FeeCost.String() != "0.17118" || first.FeeCurrency != "USDC" ||
		first.Liquidity != "taker" || first.Forced != "" || first.Symbol != btc || len(first.Raw) == 0 {
		t.Errorf("trade = %+v", first)
	}

	if got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, Since: since}); err != nil || len(got) != 3 {
		t.Errorf("got %d trades of the contract, %v, want 3", len(got), err)
	}
}

// A liquidation marks both of its sides, and only the account that was liquidated
// lost its position. The rows are cut down from a public account's.
func TestPrivateFetchTradesMarksWhatTheVenueClosed(t *testing.T) {
	c, v, _ := privateClient(t)
	row := func(tid, dir, more string) string {
		return `{"coin":"BTC","px":"1","sz":"1","side":"B","time":1700000000000,"dir":"` + dir +
			`","closedPnl":"-1","oid":9,"crossed":false,"fee":"0.0","tid":` + tid + `,"feeToken":"USDC"` + more + `}`
	}
	liquidation := func(user string) string {
		return `,"liquidation":{"liquidatedUser":"` + user + `","markPx":"1","method":"backstop"}`
	}
	v.reply("userFillsByTime", 200, "["+strings.Join([]string{
		row("1", "Liquidated Isolated Short", liquidation(strings.ToLower(mainWallet))),
		row("2", "Close Short", liquidation("0x2222222222222222222222222222222222222222")),
		row("3", "Auto-Deleveraging", ""),
		row("4", "Close Short", ""),
	}, ",")+"]")

	got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc})
	if err != nil || len(got) != 4 {
		t.Fatalf("got %+v, %v", got, err)
	}
	for i, want := range []domain.ForcedClose{domain.ForcedLiquidation, "", domain.ForcedADL, ""} {
		if got[i].Forced != want {
			t.Errorf("trade %s: forced = %q, want %q", got[i].ID, got[i].Forced, want)
		}
	}
}

// A page that is full is followed by the next, from the time it ends at.
func TestPrivateFetchTradesReadsEveryPage(t *testing.T) {
	c, v, _ := privateClient(t)
	const total = fillsPageMax + 700
	v.handle("userFillsByTime", func(body map[string]any) (int, string) {
		start, _ := body["startTime"].(float64)
		rows := []map[string]any{}
		for i := range total {
			if at := 1700000000000 + i/2; at >= int(start) && len(rows) < fillsPageMax { // two at a time
				rows = append(rows, map[string]any{"coin": "BTC", "px": "1", "sz": "1", "side": "B", "time": at,
					"dir": "Open Long", "closedPnl": "0", "oid": 1, "crossed": true, "fee": "0.1", "tid": i + 1, "feeToken": "USDC"})
			}
		}
		return 200, privatetest.Encode(t, rows)
	})
	got, err := c.FetchTrades(context.Background(), base.TradeQuery{Symbol: btc, OrderID: "1", Since: time.UnixMilli(1700000000000)})
	if err != nil || len(got) != total {
		t.Fatalf("got %d trades, %v, want %d", len(got), err, total)
	}
}

const positions = `{"marginSummary":{"accountValue":"99.5","totalNtlPos":"1300.0","totalRawUsd":"0","totalMarginUsed":"60.0"},` +
	`"crossMarginSummary":{"accountValue":"50.0","totalNtlPos":"0","totalRawUsd":"0","totalMarginUsed":"0"},` +
	`"crossMaintenanceMarginUsed":"0.0","withdrawable":"39.5","assetPositions":[` +
	`{"type":"oneWay","position":{"coin":"BTC","szi":"-0.01","leverage":{"type":"isolated","value":20,"rawUsd":"998.0"},` +
	`"entryPx":"95000.0","positionValue":"951.0","unrealizedPnl":"-1.0","returnOnEquity":"-0.02","liquidationPx":"97619.04",` +
	`"marginUsed":"47.0","maxLeverage":50,"cumFunding":{"allTime":"0","sinceOpen":"0","sinceChange":"0"}}},` +
	`{"type":"oneWay","position":{"coin":"kPEPE","szi":"30000","leverage":{"type":"cross","value":10},` +
	`"entryPx":"0.0115","positionValue":"360.0","unrealizedPnl":"15.0","returnOnEquity":"0.4","liquidationPx":null,` +
	`"marginUsed":"36.0","maxLeverage":10,"cumFunding":{}}}],"time":1700000000000}`

func TestPrivateFetchPositions(t *testing.T) {
	c, v, _ := privateClient(t)
	v.reply("clearinghouseState", 200, positions)

	got, err := c.FetchPositions(context.Background())
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v, %v", got, err)
	}
	p := got[0]
	if p.Symbol != btc || p.Side != domain.PositionSideShort || p.Contracts.String() != "0.01" ||
		p.EntryPrice.String() != "95000" || p.MarkPrice.String() != "95100" || p.UnrealizedPnL.String() != "-1" ||
		p.MarginMode != "isolated" || p.Leverage.String() != "20" || p.Collateral.String() != "47" ||
		p.InitialMargin.String() != "48" || p.Notional.String() != "951" || p.LiquidationPrice.String() != "97619.04" ||
		!p.MaintenanceMargin.IsZero() {
		t.Errorf("position = %+v", p)
	}
	if p := got[1]; p.Symbol != pepe || p.Side != domain.PositionSideLong || p.MarkPrice.String() != "0.012" ||
		p.MarginMode != "cross" || !p.LiquidationPrice.IsZero() || p.InitialMargin.String() != "36" {
		t.Errorf("position = %+v", p)
	}

	if one, err := c.FetchPosition(context.Background(), pepe); err != nil || one == nil || one.Symbol != pepe {
		t.Errorf("got %+v, %v", one, err)
	}
	if none, err := c.FetchPosition(context.Background(), eth); err != nil || none != nil {
		t.Errorf("got %+v, %v, want none", none, err)
	}
}

// A read that failed, or one that cannot be told as positions, must not pass for
// a flat account: a caller would take the leg for closed.
func TestPrivateFetchPositionsErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"refused":       {422, `"Failed to deserialize the JSON body into the target type"`},
		"empty":         {200, `null`},
		"an object":     {200, `{}`},
		"a list":        {200, `[]`},
		"no size":       {200, strings.Replace(positions, `"szi":"-0.01",`, ``, 1)},
		"no contract":   {200, strings.Replace(positions, `"coin":"BTC"`, `"coin":""`, 1)},
		"another dex's": {200, strings.Replace(positions, `"coin":"BTC"`, `"coin":"xyz:BTC"`, 1)},
	} {
		c, v, _ := privateClient(t)
		v.reply("clearinghouseState", tc.status, tc.body)
		if got, err := c.FetchPosition(context.Background(), eth); err == nil {
			t.Errorf("%s: got %+v, want an error", name, got)
		}
		if got, err := c.FetchPositions(context.Background()); err == nil {
			t.Errorf("%s: got %+v, want an error", name, got)
		}
	}
}

func TestPrivateFetchBalance(t *testing.T) {
	const spot = `{"balances":[{"coin":"HYPE","token":150,"hold":"0.0","total":"3.0","entryNtl":"60.0"},` +
		`{"coin":"USDC","token":0,"hold":"4.5","total":"24.5","entryNtl":"0.0"}]}`
	for mode, want := range map[string][3]string{ // total, free, used
		"default":         {"85.5", "39.5", "46"}, // 99.5 less an unrealized 14
		"disabled":        {"85.5", "39.5", "46"},
		"unifiedAccount":  {"24.5", "20", "4.5"},
		"portfolioMargin": {"24.5", "20", "4.5"},
	} {
		c, v, _ := privateClient(t)
		v.reply("userAbstraction", 200, `"`+mode+`"`)
		v.reply("clearinghouseState", 200, positions)
		v.reply("spotClearinghouseState", 200, spot)
		got, err := c.FetchBalance(context.Background())
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: got %+v, %v", mode, got, err)
		}
		b := got[0]
		if b.Currency != "USDC" || b.Total.String() != want[0] || b.Free.String() != want[1] || b.Used.String() != want[2] {
			t.Errorf("%s: balance = %+v, want %v", mode, b, want)
		}
	}

	// Without the mode either balance could be the wrong one.
	for _, mode := range []string{`"somethingNew"`, `null`, `{}`} {
		c, v, _ := privateClient(t)
		v.reply("userAbstraction", 200, mode)
		if got, err := c.FetchBalance(context.Background()); err == nil {
			t.Errorf("%s: got %+v, want an error", mode, got)
		}
	}
}

const done = `{"status":"ok","response":{"type":"default"}}`

func TestPrivateSetMarginMode(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(exchangeRoute, 200, done)
	leverage := func(asset int64, cross bool, x int64) []field {
		return []field{{"type", "updateLeverage"}, {"asset", asset}, {"isCross", cross}, {"leverage", x}}
	}

	if err := c.SetMarginMode(context.Background(), eth, "isolated", 2); err != nil {
		t.Fatal(err)
	}
	signedAction(t, v.Only(exchangeRoute), agent, leverage(1, false, 2))

	// With no leverage given, the one in force is sent with the mode.
	v.Forget()
	v.reply("activeAssetData", 200, `{"user":"0x01","coin":"ETH","leverage":{"type":"isolated","value":7},"maxTradeSzs":["0","0"]}`)
	if err := c.SetMarginMode(context.Background(), eth, "cross", 0); err != nil {
		t.Fatal(err)
	}
	signedAction(t, v.Only(exchangeRoute), agent, leverage(1, true, 7))

	for _, refused := range []string{`{"status":"err","response":"Cannot switch leverage type with open position."}`, `{}`} {
		v.Reply(exchangeRoute, 200, refused)
		if err := c.SetMarginMode(context.Background(), eth, "isolated", 2); err == nil {
			t.Errorf("%s was not an error", refused)
		}
	}
	v.Forget()
	if err := c.SetMarginMode(context.Background(), eth, "portfolio", 2); err == nil || len(v.Sent(exchangeRoute)) != 0 {
		t.Errorf("err = %v, sent %d", err, len(v.Sent(exchangeRoute)))
	}
}

func TestPrivateTransferIsolatedMargin(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(exchangeRoute, 200, done)
	for amount, units := range map[float64]int64{1.23456789: 1234567, -0.5: -500000, -5000: -5000000000, 0.0001: 100} {
		v.Forget()
		if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, amount); err != nil {
			t.Fatal(err)
		}
		signedAction(t, v.Only(exchangeRoute), agent,
			[]field{{"type", "updateIsolatedMargin"}, {"asset", int64(0)}, {"isBuy", true}, {"ntli", units}})
	}
	v.Forget()
	if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, 0); err == nil || len(v.Sent(exchangeRoute)) != 0 {
		t.Errorf("no amount: err = %v, sent %d", err, len(v.Sent(exchangeRoute)))
	}
	v.Reply(exchangeRoute, 200, `{"status":"err","response":"Insufficient margin."}`)
	if err := c.TransferIsolatedMargin(context.Background(), btc, domain.PositionSideLong, -100); err == nil {
		t.Error("a refused transfer was not an error")
	}
}

func TestPrivateFundingHistory(t *testing.T) {
	c, v, _ := privateClient(t)
	v.reply("userFunding", 200, privatetest.Read(t, "user_funding.json"))
	got, err := c.fetchFundingHistory(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("got %+v, %v", got, err)
	}
	since, _ := v.asked("userFunding")[0]["startTime"].(float64)
	if age := time.Since(time.UnixMilli(int64(since))); age < 47*time.Hour || age > 49*time.Hour {
		t.Errorf("asked for the last %s", age)
	}
	if e := got[0]; !strings.HasSuffix(e.ID, ":BTC") || e.Symbol != btc || e.Amount.String() != "-0.0123" || e.Currency != "USDC" {
		t.Errorf("entry = %+v", e)
	}
}

func ledgerVenue(t *testing.T) (*Client, *infoVenue) {
	t.Helper()
	c, v, _ := privateClient(t)
	v.reply("userFillsByTime", 200, privatetest.Read(t, "user_fills.json"))
	v.reply("userFunding", 200, privatetest.Read(t, "user_funding.json"))
	v.reply("userNonFundingLedgerUpdates", 200, privatetest.Read(t, "user_transfers.json"))
	v.reply("userAbstraction", 200, `"default"`)
	return c, v
}

func TestPrivateFetchLedger(t *testing.T) {
	c, v := ledgerVenue(t)
	since, until := time.Now().Add(-2*time.Hour), time.Now()

	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: since, Until: until})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"userFillsByTime", "userFunding", "userNonFundingLedgerUpdates"} {
		asked := v.asked(kind)
		if len(asked) != 1 || asked[0]["startTime"] != float64(since.UnixMilli()) || asked[0]["endTime"] != float64(until.UnixMilli()) {
			t.Errorf("asked %v", asked)
		}
	}
	keys, sum := map[string]bool{}, dec("0")
	for _, e := range page.Entries {
		keys[e.Key] = true
		sum = sum.Add(e.Change)
		if e.Currency != "USDC" || e.Timestamp.IsZero() || len(e.Raw) == 0 {
			t.Errorf("entry = %+v", e)
		}
		if (e.Type == "fill" || e.Type == "funding") != e.Other().IsZero() {
			t.Errorf("%s moves %s that is no P&L", e.Type, e.Other())
		}
	}
	// Three fills, a payment, a deposit and a withdrawal; no spot trade, no
	// builder's dex and no staked token.
	if page.Full || len(keys) != 6 || len(page.Entries) != 6 {
		t.Fatalf("page = %d entries with %d keys, full %v, want 6 and not full", len(page.Entries), len(keys), page.Full)
	}
	if want := dec("0.7").Sub(dec("0.855315")).Sub(dec("0.0123")).Add(dec("57")).Sub(dec("10")); !sum.Equal(want) {
		t.Errorf("the rows add up to %s, want %s", sum, want)
	}
}

func TestPrivateFetchLedgerSaysWhenAPageIsFull(t *testing.T) {
	rows := func(n int, row string) string {
		return "[" + strings.TrimSuffix(strings.Repeat(row+",", n), ",") + "]"
	}
	fill := `{"coin":"@1","time":1}`
	payment := `{"time":1,"delta":{"coin":"xyz:A"}}`
	transfer := `{"time":1,"delta":{"type":"spotGenesis"}}`
	for name, reply := range map[string][2]string{
		"fills":     {"userFillsByTime", rows(fillsPageMax, fill)},
		"funding":   {"userFunding", rows(fundingPageMax, payment)},
		"transfers": {"userNonFundingLedgerUpdates", rows(fundingPageMax, transfer)},
	} {
		c, v := ledgerVenue(t)
		v.reply(reply[0], 200, reply[1])
		// Rows that are not Gembo's fill a page all the same.
		if page, err := c.FetchLedger(context.Background(), base.LedgerQuery{}); err != nil || !page.Full {
			t.Errorf("%s: full = %v, %v", name, page.Full, err)
		}
	}
}

// A read that failed is not an account with no rows: the span would count as
// read.
func TestPrivateFetchLedgerErrors(t *testing.T) {
	for _, kind := range []string{"userFillsByTime", "userFunding", "userNonFundingLedgerUpdates"} {
		for _, body := range []string{`{}`, `null`, `[1]`, `[{"coin":"BTC","delta":{"coin":"BTC"}}]`} {
			c, v := ledgerVenue(t)
			v.reply(kind, 200, body)
			if page, err := c.FetchLedger(context.Background(), base.LedgerQuery{}); err == nil {
				t.Errorf("%s answering %s: got %+v, want an error", kind, body, page)
			}
		}
	}
	// A fee in another coin would be counted as USDC.
	c, v := ledgerVenue(t)
	v.reply("userFillsByTime", 200, strings.Replace(privatetest.Read(t, "user_fills.json"), `"USDC"`, `"HYPE"`, 1))
	if _, err := c.FetchLedger(context.Background(), base.LedgerQuery{}); err == nil {
		t.Error("a fee in HYPE was read as USDC")
	}
}

// What each kind of transfer does to the balance Gembo reads, on an account that
// keeps spot apart and on one that does not.
func TestTransferChange(t *testing.T) {
	const other = "0x2222222222222222222222222222222222222222"
	me := strings.ToLower(mainWallet)
	for _, tc := range []struct {
		row          string
		apart, share string // "" for a row that is not the balance's
	}{
		{`{"type":"deposit","usdc":"57.0"}`, "57", "57"},
		{`{"type":"withdraw","usdc":"9.0","fee":"1.0"}`, "-10", "-10"},
		{`{"type":"internalTransfer","usdc":"5","fee":"1","user":"` + me + `","destination":"` + other + `"}`, "-6", "-6"},
		{`{"type":"internalTransfer","usdc":"5","fee":"1","user":"` + other + `","destination":"` + me + `"}`, "5", "5"},
		{`{"type":"subAccountTransfer","usdc":"1.0","user":"` + me + `","destination":"` + other + `"}`, "-1", "-1"},
		{`{"type":"accountClassTransfer","usdc":"500.0","toPerp":false}`, "-500", ""},
		{`{"type":"accountClassTransfer","usdc":"500.0","toPerp":true}`, "500", ""},
		{`{"type":"spotTransfer","token":"USDC","amount":"50.0","user":"` + me + `","destination":"` + other + `","fee":"0.0","feeToken":""}`, "", "-50"},
		{`{"type":"spotTransfer","token":"MAX","amount":"50.0","user":"` + other + `","destination":"` + me + `"}`, "", ""},
		{`{"type":"send","token":"USDC","amount":"20.65","user":"` + other + `","destination":"` + me + `","sourceDex":"spot","destinationDex":""}`, "20.65", "20.65"},
		{`{"type":"send","token":"USDC","amount":"2","user":"` + me + `","destination":"` + me + `","sourceDex":"","destinationDex":"xyz"}`, "-2", ""},
		{`{"type":"rewardsClaim","token":"USDC","amount":"1.5"}`, "", "1.5"},
		{`{"type":"vaultDeposit","usdc":"5.0"}`, "-5", "-5"},
		{`{"type":"vaultWithdraw","user":"` + me + `","netWithdrawnUsd":"14.9"}`, "14.9", "14.9"},
		{`{"type":"liquidation","accountValue":"4688.6"}`, "", ""},
	} {
		var row transfer
		if err := json.Unmarshal([]byte(tc.row), &row); err != nil {
			t.Fatal(err)
		}
		for shared, want := range map[bool]string{false: tc.apart, true: tc.share} {
			change, ours := row.change(mainWallet, shared)
			if ours != (want != "") || (ours && change.String() != want) {
				t.Errorf("%s, one balance %v: %s, %v, want %q", tc.row, shared, change, ours, want)
			}
		}
	}
}

// The canned lists, read as a position that traded them.
func TestLedgerReconcilesWithItsPosition(t *testing.T) {
	c, _ := ledgerVenue(t)
	page, err := c.FetchLedger(context.Background(), base.LedgerQuery{Since: time.Now().Add(-2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	got := reconciletest.Run(t, exchangeID, btc, page, []reconciletest.Fill{
		{TradeID: "101", OrderID: "5001", Fee: "0.4275"},
		{TradeID: "103", OrderID: "5003", Fee: "0.17118", Close: true},
		{TradeID: "104", OrderID: "5003", Fee: "0.256635", Close: true},
	}, "0.7", "-0.0123")

	if got.Position.Status != domain.ReconcileMatches || len(got.Position.Issues) != 0 {
		t.Fatalf("status = %s, issues = %v, want matches", got.Position.Status, got.Position.Issues)
	}
	if n := len(got.Position.Entries); n != 4 {
		t.Errorf("matched %d rows, want the 3 fills and the funding", n)
	}
	if len(got.Unowned) != 2 || got.Unowned[0].Type != "deposit" || got.Unowned[1].Type != "withdraw" {
		t.Errorf("unowned = %+v, want the deposit and the withdrawal", got.Unowned)
	}
}

// A coin's symbol is made of its name alone, and must be the one the market list
// gives the contract.
func TestSymbolOfCoinIsTheMarkets(t *testing.T) {
	api := ccxtpro.NewHyperliquid(nil)
	for coin, want := range map[string]string{
		"BTC": btc, "ETH": eth, "kPEPE": pepe, "HYPE": "HYPE/USDC:USDC", "PURR": "PURR/USDC:USDC",
		"KAS": "KAS/USDT:USDT", "S": "S/USDT:USDT",
	} {
		got, ok := symbolOfCoin(coin)
		if market := ccxtutil.SharedSymbol(exchangeID, contractNamed(*api.SafeCurrencyCode(coin), coin)); !ok || got != want || got != market {
			t.Errorf("%s: %q, want %q, and the market is %q", coin, got, want, market)
		}
	}
	for _, other := range []string{"", "@107", "PURR/USDC", "xyz:TSLA"} {
		if got, ok := symbolOfCoin(other); ok {
			t.Errorf("%q became %q", other, got)
		}
	}
}

// Every action has a nonce of its own, however close together they are: the venue
// refuses one it has seen.
func TestPrivateNoncesDiffer(t *testing.T) {
	c, v, agent := privateClient(t)
	v.Reply(exchangeRoute, 200, done)
	for range 5 {
		if err := c.SetMarginMode(context.Background(), btc, "cross", 3); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[int64]bool{}
	for _, r := range v.Sent(exchangeRoute) {
		seen[signedAction(t, r, agent, []field{{"type", "updateLeverage"}, {"asset", int64(0)}, {"isCross", true}, {"leverage", int64(3)}})] = true
	}
	if len(seen) != 5 {
		t.Errorf("%d nonces for 5 actions", len(seen))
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

// CCXT sends actions of its own from an instance that holds the key and loads its
// markets, so none has it.
func TestPrivateNoCCXTInstanceHoldsTheKey(t *testing.T) {
	c, v, _ := privateClient(t)
	if err := c.markets.Load(c.loadMarkets); err != nil {
		t.Fatal(err)
	}
	if err := c.WarmDepth(); err != nil {
		t.Fatal(err)
	}
	if sent := v.Sent(exchangeRoute); len(sent) != 0 {
		t.Errorf("loading markets sent %d actions, such as %s", len(sent), sent[0].Body)
	}
	for name, api := range map[string]*ccxtpro.Hyperliquid{"api": c.api, "a new instance": c.newAPI()} {
		if key := api.PrivateKey; key != nil && key != "" {
			t.Errorf("%s holds the key", name)
		}
	}
}

// A client with a credential it cannot use signs nothing and sends nothing.
func TestPrivateClientWithAnUnusableCredential(t *testing.T) {
	v := newInfoVenue(t)
	c := New(discardLogger(), WithAPIKey(mainWallet), WithSecret("not a key"))
	v.Install(c.api)
	c.configure = func(api *ccxtpro.Hyperliquid) { v.Install(api) }

	if c.HasCredentials() {
		t.Error("HasCredentials with a key that is none")
	}
	if _, err := c.CreateMarketOrder(context.Background(), btc, domain.OrderSideBuy, 0.01, clientID); !errors.Is(err, base.ErrOrderRejected) {
		t.Errorf("err = %v, want a refusal", err)
	}
	if err := c.SetMarginMode(context.Background(), btc, "cross", 2); err == nil {
		t.Error("SetMarginMode went through")
	}
	if _, err := c.FetchPositions(context.Background()); err == nil {
		t.Error("FetchPositions read an account")
	}
	if _, err := c.Positions(context.Background()); err == nil {
		t.Error("Positions started")
	}
	if sent := v.Sent(exchangeRoute); len(sent) != 0 {
		t.Errorf("sent %d actions", len(sent))
	}
}

// The position stream, through CCXT's own parser: each message holds every open
// position, in Gembo's names, and one without a position says that it closed.
func TestPrivatePositionStream(t *testing.T) {
	c, _, _ := privateClient(t)
	send := make(chan string, 2)
	subscribed := make(chan string, 1)
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		_, first, err := ws.ReadMessage()
		if err != nil {
			return
		}
		select {
		case subscribed <- string(first):
		default:
		}
		for {
			select {
			case state := <-send:
				_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"channel":"clearinghouseState","data":{"dex":"","user":"`+
					strings.ToLower(mainWallet)+`","clearinghouseState":`+state+`}}`))
			case <-r.Context().Done():
				return
			case <-t.Context().Done():
				return
			}
		}
	}))
	defer srv.Close()
	install := c.configure
	c.configure = func(api *ccxtpro.Hyperliquid) {
		install(api)
		api.Urls["api"].(map[string]any)["ws"] = map[string]any{"public": "ws" + strings.TrimPrefix(srv.URL, "http")}
		// CCXT dials a ws:// URL only with a proxy setting, even an empty one.
		api.HttpProxy = ""
	}

	ch, err := c.Positions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next := func(what string) []base.ExchangePosition {
		t.Helper()
		select {
		case got := <-ch:
			return got
		case <-time.After(10 * time.Second):
			t.Fatalf("no message in 10 s: %s", what)
			return nil
		}
	}
	send <- positions
	got := next("two positions")
	if len(got) != 2 || got[0].Symbol != btc || got[0].Side != domain.PositionSideShort || got[0].Contracts.String() != "0.01" ||
		got[0].EntryPrice.String() != "95000" || got[1].Symbol != pepe || got[1].Side != domain.PositionSideLong {
		t.Errorf("positions = %+v", got)
	}
	if first := <-subscribed; !strings.Contains(first, `"clearinghouseState"`) || !strings.Contains(first, strings.ToLower(mainWallet)) {
		t.Errorf("subscribed with %s", first)
	}
	send <- positions[:strings.Index(positions, `"assetPositions":[`)] + `"assetPositions":[],"time":1700000000001}`
	if got := next("none"); len(got) != 0 {
		t.Errorf("positions = %+v, want none", got)
	}
}

func TestTradedOn(t *testing.T) {
	v := newInfoVenue(t)
	c := v.client()
	at := time.UnixMilli(1700000000000)
	for reply, want := range map[string]bool{
		`[]`:                             false,
		`[{"t":1,"n":0},{"t":2,"n":0}]`:  false, // from before it was listed
		`[{"t":1,"n":0},{"t":2,"n":31}]`: true,
	} {
		v.reply("candleSnapshot", 200, reply)
		if got, err := c.TradedOn(context.Background(), pepe, at); err != nil || got != want {
			t.Errorf("%s: %v, %v, want %v", reply, got, err, want)
		}
	}
	req, _ := v.asked("candleSnapshot")[0]["req"].(map[string]any)
	if req["coin"] != "kPEPE" || req["endTime"] != 1700000000000.0 || req["startTime"] != 1699913600000.0 {
		t.Errorf("asked %v", req)
	}
	for _, reply := range []string{`null`, `{}`, `[{"t":1}]`} {
		v.reply("candleSnapshot", 200, reply)
		if _, err := c.TradedOn(context.Background(), btc, at); err == nil {
			t.Errorf("%s was read", reply)
		}
	}
}
