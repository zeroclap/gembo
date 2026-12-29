package hyperliquid

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

// The fakes follow the venue's published API and what it was observed to do
// (issue #246, 2026-12-27). testdata/fixtures holds what it answered.

const (
	btc  = "BTC/USDT:USDT" // Gembo's names, not CCXT's
	eth  = "ETH/USDT:USDT"
	pepe = "1000PEPE/USDT:USDT" // the venue's kPEPE

	infoRoute = "POST api.hyperliquid.xyz/info"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// metaAndAssetCtxs is the list of the contracts and, in the same order, the
// state of each. OLD is delisted; ETH has no middle price.
const metaAndAssetCtxs = `[
 {"universe":[
   {"name":"BTC","szDecimals":5,"maxLeverage":50},
   {"name":"ETH","szDecimals":4,"maxLeverage":50},
   {"name":"kPEPE","szDecimals":0,"maxLeverage":10},
   {"name":"OLD","szDecimals":1,"maxLeverage":3,"isDelisted":true}
  ],"collateralToken":0},
 [
  {"funding":"0.0000125","midPx":"100000.5","markPx":"100002","oraclePx":"99999","dayBaseVlm":"1234.5","prevDayPx":"99000","impactPxs":["99990","100010"]},
  {"funding":"-0.00002","midPx":null,"markPx":"3000.1","oraclePx":"3000","dayBaseVlm":"5000","prevDayPx":"2900"},
  {"funding":"0.0000125","midPx":"0.012","markPx":"0.012","oraclePx":"0.012","dayBaseVlm":"5","prevDayPx":"0.01"},
  {"funding":"0","midPx":"1","markPx":"1","oraclePx":"1","dayBaseVlm":"0","prevDayPx":"1"}
 ]
]`

const spotMeta = `{"tokens":[{"name":"USDC","szDecimals":8,"weiDecimals":8,"index":0,"tokenId":"0x6d1e7cde53ba9467b783cb7c530ce054","isCanonical":true}],"universe":[]}`

// infoVenue answers the venue's one info endpoint by the type of the request.
type infoVenue struct {
	*privatetest.Venue
	t *testing.T

	mu      sync.Mutex
	replies map[string]func(body map[string]any) (int, string)
}

func newInfoVenue(t *testing.T) *infoVenue {
	t.Helper()
	v := &infoVenue{Venue: privatetest.New(t), t: t, replies: map[string]func(map[string]any) (int, string){}}
	v.reply("metaAndAssetCtxs", 200, metaAndAssetCtxs)
	v.reply("spotMeta", 200, spotMeta)
	v.Handle(infoRoute, func(r privatetest.Request) (int, string) {
		var body map[string]any
		r.JSON(t, &body)
		kind, _ := body["type"].(string)
		v.mu.Lock()
		answer := v.replies[kind]
		v.mu.Unlock()
		if answer == nil {
			t.Errorf("no reply for an info request of type %q", kind)
			return http.StatusNotImplemented, `"no reply"`
		}
		return answer(body)
	})
	return v
}

func (v *infoVenue) reply(kind string, status int, body string) {
	v.handle(kind, func(map[string]any) (int, string) { return status, body })
}

func (v *infoVenue) handle(kind string, answer func(map[string]any) (int, string)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.replies[kind] = answer
}

// asked returns the bodies of the requests of a type, or of every request when
// kind is empty.
func (v *infoVenue) asked(kind string) []map[string]any {
	var out []map[string]any
	for _, r := range v.Sent(infoRoute) {
		var body map[string]any
		if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
			v.t.Fatalf("request body %q: %v", r.Body, err)
		}
		if kind == "" || body["type"] == kind {
			out = append(out, body)
		}
	}
	return out
}

// client is a client of the fake, on its own instance and on those it builds
// later.
func (v *infoVenue) client() *Client {
	c := New(discardLogger())
	v.Install(c.api)
	c.configure = func(api *ccxtpro.Hyperliquid) { v.Install(api) }
	return c
}

// loaded is a client that has read its markets, as Tickers and FundingRates do.
func (v *infoVenue) loaded() *Client {
	v.t.Helper()
	c := v.client()
	if err := c.markets.Load(c.loadMarkets); err != nil {
		v.t.Fatalf("load markets: %v", err)
	}
	return c
}

// quick makes a client's stream replace a failed connection at once.
func quick(c *Client) {
	c.bookPace = 0
	c.wsTiming = wsfeed.Timing{Reconnect: 10 * time.Millisecond, ReconnectMax: 20 * time.Millisecond}
}

// fakeStream is the venue's bbo stream as far as the adapter uses it: it takes
// the subscriptions and pings, answers them as documented, and sends what a test
// tells it to.
type fakeStream struct {
	srv *httptest.Server

	mu      sync.Mutex
	dials   []*fakeDial
	unknown string // a coin the venue does not know: asking for it closes the connection
}

type fakeDial struct {
	ws      *websocket.Conn
	unknown func(coin string) bool

	writeMu sync.Mutex
	mu      sync.Mutex
	coins   []string // subscribed, in the order asked
	pings   int
}

func newFakeStream(t *testing.T) *fakeStream {
	t.Helper()
	f := &fakeStream{}
	upgrader := websocket.Upgrader{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		d := &fakeDial{ws: ws, unknown: f.unknows}
		f.mu.Lock()
		f.dials = append(f.dials, d)
		f.mu.Unlock()
		d.serve()
		_ = ws.Close()
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// forget makes the venue no longer know coin.
func (f *fakeStream) forget(coin string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unknown = coin
}

func (f *fakeStream) unknows(coin string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return coin == f.unknown
}

func (f *fakeStream) url() string { return "ws" + strings.TrimPrefix(f.srv.URL, "http") }

func (f *fakeStream) dial(n int) *fakeDial {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n >= len(f.dials) {
		return nil
	}
	return f.dials[n]
}

func (d *fakeDial) serve() {
	for {
		var req struct {
			Method       string `json:"method"`
			Subscription struct {
				Type string `json:"type"`
				Coin string `json:"coin"`
			} `json:"subscription"`
		}
		if err := d.ws.ReadJSON(&req); err != nil {
			return
		}
		switch req.Method {
		case "ping":
			d.mu.Lock()
			d.pings++
			d.mu.Unlock()
			_ = d.send(`{"channel":"pong"}`)
		case "subscribe":
			if req.Subscription.Type != "bbo" {
				_ = d.send(`{"channel":"error","data":"Invalid subscription type"}`)
				continue
			}
			if d.unknown(req.Subscription.Coin) {
				return // the venue closes the connection, without a word
			}
			d.mu.Lock()
			d.coins = append(d.coins, req.Subscription.Coin)
			d.mu.Unlock()
			_ = d.send(`{"channel":"subscriptionResponse","data":{"method":"subscribe","subscription":{"type":"bbo"}}}`)
		}
	}
}

func (d *fakeDial) send(s string) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	return d.ws.WriteMessage(websocket.TextMessage, []byte(s))
}

func (d *fakeDial) subscribed() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.coins...)
}

func (d *fakeDial) pinged() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pings
}

// drop closes the connection from the server's side.
func (d *fakeDial) drop() {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	_ = d.ws.Close()
}

// eventually waits for ok, which tests read state a goroutine writes.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("after 10 s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
