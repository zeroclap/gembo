//go:build !race

// Not built with the race detector, for the reason gate's reconnect_test.go is
// not: CCXT writes its connection timer fields without a lock while a connection
// fails, which this test provokes on purpose.

package htx

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

// fakeHTX is HTX's market WebSocket as documented: every frame is gzipped, it
// pings and expects the same number back, it acknowledges a subscription by its
// id, and it refuses a contract it does not list with an error message.
type fakeHTX struct {
	pongs, refusals atomic.Int64

	mu    sync.Mutex
	subs  []string // every channel asked for, in order
	conns []*websocket.Conn
}

func (f *fakeHTX) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	upgrader := websocket.Upgrader{}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = ws.Close() }()
	f.mu.Lock()
	f.conns = append(f.conns, ws)
	f.mu.Unlock()

	var write sync.Mutex
	send := func(message string) error {
		var packed bytes.Buffer
		z := gzip.NewWriter(&packed)
		_, _ = z.Write([]byte(message))
		_ = z.Close()
		write.Lock()
		defer write.Unlock()
		return ws.WriteMessage(websocket.BinaryMessage, packed.Bytes())
	}
	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var request struct {
			Sub  string `json:"sub"`
			ID   any    `json:"id"`
			Pong int64  `json:"pong"`
		}
		if json.Unmarshal(data, &request) != nil {
			continue
		}
		if request.Pong == 1781250000000 {
			f.pongs.Add(1)
		}
		if request.Sub == "" {
			continue
		}
		f.mu.Lock()
		f.subs = append(f.subs, request.Sub)
		f.mu.Unlock()
		if strings.Contains(request.Sub, "DOGE") {
			f.refusals.Add(1)
			_ = send(fmt.Sprintf(`{"id":"%v","status":"error","err-code":"bad-request","err-msg":"invalid topic %s","ts":1}`, request.ID, request.Sub))
			continue
		}
		_ = send(fmt.Sprintf(`{"id":"%v","status":"ok","subbed":%q,"ts":1}`, request.ID, request.Sub))
		_ = send(`{"ping":1781250000000}`)
		go func() {
			for i := 0; ; i++ {
				// Both sides, and then a book with no ask.
				ask := `[13072.3,205]`
				if i%4 == 3 {
					ask = `false`
				}
				now := time.Now().UnixMilli()
				if send(fmt.Sprintf(`{"ch":%q,"ts":%d,"tick":{"mrid":%d,"id":1603707934,"bid":[13064,38],"ask":%s,"ts":%d,"version":%d,"ch":%q}}`,
					request.Sub, now, i, ask, now, i, request.Sub)) != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}
}

// The whole path against a local server: the .bbo channel is asked for, gzipped
// frames are read, pings answered, sizes converted, a refused contract harms no
// other and does not end the process, and a dropped connection is replaced.
func TestTickersFromAFakeVenue(t *testing.T) {
	fake := &fakeHTX{}
	server := httptest.NewServer(fake)
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http")

	c, v := fakeClient(t)
	v.Reply(tickersRoute, 200, `{"status":"ok","ts":1,"ticks":[{"id":1,"ts":1,"ask":[1,1],"bid":[1,1],"open":"1","close":"13070",
		"low":"1","high":"14000","amount":"10","vol":"1","trade_turnover":"1","business_type":"swap","contract_code":"BTC-USDT"}]}`)
	c.configure = func(api *ccxtpro.Htx) {
		v.Install(api)
		ws := api.Urls["api"].(map[string]any)["ws"].(map[string]any)["api"].(map[string]any)["swap"].(map[string]any)["linear"].(map[string]any)
		ws["public"] = url
		// CCXT dials a ws:// URL only with a proxy setting, even an empty one.
		api.HttpProxy = ""
	}
	c.wsTiming = wsfeed.Timing{
		Warmup: 500 * time.Millisecond, Idle: 2 * time.Second, Check: 50 * time.Millisecond,
		Reconnect: 100 * time.Millisecond, ReconnectMax: 500 * time.Millisecond,
		Rejected: 200 * time.Millisecond, RejectedMax: 500 * time.Millisecond,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ch, err := c.Tickers(ctx, []string{btc, doge, nvda})
	if err != nil {
		t.Fatal(err)
	}
	next := func(what string, ok func(domain.Ticker) bool) domain.Ticker {
		t.Helper()
		for {
			select {
			case tk, open := <-ch:
				if !open {
					t.Fatalf("the channel closed before %s", what)
				}
				if tk.Symbol == doge {
					t.Errorf("a ticker of the refused contract: %+v", tk)
				}
				if ok(tk) {
					return tk
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	tk := next("a full BTC ticker", func(tk domain.Ticker) bool {
		return tk.Symbol == btc && tk.Price.IsPositive() && tk.Ask.IsPositive()
	})
	if tk.Bid.String() != "13064" || tk.Ask.String() != "13072.3" || tk.BidQty.Decimal.String() != "0.038" ||
		tk.AskQty.Decimal.String() != "0.205" || tk.Price.String() != "13070" || time.Since(tk.SourceTime) > 5*time.Second {
		t.Errorf("ticker %+v", tk)
	}
	oneSided := next("a book with no ask", func(tk domain.Ticker) bool { return tk.Symbol == btc && tk.Ask.IsZero() })
	if oneSided.Bid.String() != "13064" || oneSided.AskQty.Valid {
		t.Errorf("one-sided book %+v", oneSided)
	}
	next("a ticker of the other contract", func(tk domain.Ticker) bool { return tk.Symbol == nvda })
	next("the refusal of a contract", func(domain.Ticker) bool { return fake.refusals.Load() > 0 })
	refused := time.Now()
	next("BTC after the refusal, on the same connection", func(tk domain.Ticker) bool {
		return tk.Symbol == btc && tk.SourceTime.After(refused.Add(50*time.Millisecond))
	})

	fake.mu.Lock()
	conns := slices.Clone(fake.conns)
	fake.mu.Unlock()
	if len(conns) != 1 {
		t.Errorf("%d connections, want one", len(conns))
	}
	for _, ws := range conns {
		_ = ws.UnderlyingConn().Close()
	}
	dropped := time.Now()
	next("BTC after the connection was dropped", func(tk domain.Ticker) bool {
		return tk.Symbol == btc && tk.SourceTime.After(dropped.Add(50*time.Millisecond))
	})

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.conns) < 2 {
		t.Error("the dropped connection was not replaced")
	}
	for _, sub := range fake.subs {
		if !strings.HasPrefix(sub, "market.") || !strings.HasSuffix(sub, "-USDT.bbo") {
			t.Errorf("subscribed to %q, want a .bbo channel", sub)
		}
	}
	if fake.pongs.Load() == 0 {
		t.Error("no ping was answered")
	}
}
