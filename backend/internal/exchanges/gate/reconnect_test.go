//go:build !race

// Not built with the race detector: CCXT writes its connection timer fields
// without a lock while a connection fails, which this test provokes on purpose.
// The races that matter are checked on live data by `make reconnect-check`.

package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/exchanges/base/wsfeed"
)

// fakeGate is Gate's futures WebSocket as far as the adapter uses it: it
// acknowledges subscriptions and keeps pushing both channels. During an outage
// it drops every connection and refuses new ones, some of them slowly.
type fakeGate struct {
	refuse atomic.Bool
	dials  atomic.Int64

	mu    sync.Mutex
	conns map[*websocket.Conn]struct{}
}

func (f *fakeGate) open() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

func (f *fakeGate) outage(d time.Duration) {
	f.refuse.Store(true)
	f.mu.Lock()
	for ws := range f.conns {
		_ = ws.UnderlyingConn().Close()
	}
	f.mu.Unlock()
	time.AfterFunc(d, func() { f.refuse.Store(false) })
}

func (f *fakeGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.dials.Add(1)
	if f.refuse.Load() {
		if rand.IntN(2) == 0 {
			time.Sleep(rand.N(300 * time.Millisecond))
		}
		http.Error(w, "refused", http.StatusServiceUnavailable)
		return
	}
	upgrader := websocket.Upgrader{}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	f.mu.Lock()
	f.conns[ws] = struct{}{}
	f.mu.Unlock()

	var (
		subsMu sync.Mutex
		subs   [][2]string // channel, contract
		write  sync.Mutex
	)
	send := func(v any) error {
		write.Lock()
		defer write.Unlock()
		return ws.WriteJSON(v)
	}
	envelope := func(channel, event string, result any) map[string]any {
		now := time.Now()
		return map[string]any{"time": now.Unix(), "time_ms": now.UnixMilli(), "channel": channel, "event": event, "result": result}
	}

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		next := 0
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			subsMu.Lock()
			current := subs
			subsMu.Unlock()
			for range min(len(current), len(current)/50+1) {
				next = (next + 1) % len(current)
				channel, id := current[next][0], current[next][1]
				var result any = map[string]any{"t": time.Now().UnixMilli(), "u": 1, "s": id, "b": "99", "B": 1, "a": "101", "A": 1}
				if channel == "futures.tickers" {
					result = []any{map[string]any{"contract": id, "last": "100", "change_percentage": "1", "volume_24h": "10"}}
				}
				if send(envelope(channel, "update", result)) != nil {
					return
				}
			}
		}
	}()
	defer func() {
		close(done)
		f.mu.Lock()
		delete(f.conns, ws)
		f.mu.Unlock()
		_ = ws.Close()
	}()

	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var request struct {
			ID      any      `json:"id"`
			Channel string   `json:"channel"`
			Event   string   `json:"event"`
			Payload []string `json:"payload"`
		}
		if json.Unmarshal(data, &request) != nil || request.Event != "subscribe" {
			continue
		}
		subsMu.Lock()
		for _, id := range request.Payload {
			subs = append(subs, [2]string{request.Channel, id})
		}
		subsMu.Unlock()
		ack := envelope(request.Channel, "subscribe", map[string]any{"status": "success"})
		ack["id"] = request.ID
		if send(ack) != nil {
			return
		}
	}
}

// fakeMarkets are n copies of the recorded BTC contract under other names.
func fakeMarkets(t *testing.T, n int) ([]ccxt.MarketInterface, []string) {
	t.Helper()
	raw, err := os.ReadFile("testdata/fixtures/markets.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string]ccxt.MarketInterface
	if err := json.Unmarshal(raw, &recorded); err != nil {
		t.Fatal(err)
	}
	var markets []ccxt.MarketInterface
	var symbols []string
	for i := range n {
		m := recorded["BTC/USDT:USDT"]
		base := fmt.Sprintf("S%03d", i)
		id, symbol, lower := base+"_USDT", base+"/USDT:USDT", strings.ToLower(base+"_USDT")
		m.Id, m.Symbol, m.BaseCurrency, m.BaseId, m.LowercaseId = &id, &symbol, &base, &base, &lower
		markets = append(markets, m)
		symbols = append(symbols, symbol)
	}
	return markets, symbols
}

// TestTickersResumeAfterRepeatedOutages is the reproduction of issue #40
// against a local server: five outages in a row, after which every symbol must
// again get both price and book updates. Without replacing the CCXT instance
// some calls never return.
func TestTickersResumeAfterRepeatedOutages(t *testing.T) {
	const (
		symbolCount = 100
		outage      = 500 * time.Millisecond
		recovery    = 10 * time.Second
	)
	fake := &fakeGate{conns: map[*websocket.Conn]struct{}{}}
	server := httptest.NewServer(fake)
	defer server.Close()
	url := "ws" + strings.TrimPrefix(server.URL, "http")

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.configure = func(api *ccxtpro.Gate) {
		api.Urls["api"].(map[string]any)["swap"] = map[string]any{"usdt": url, "btc": url}
		// CCXT dials a ws:// URL only with a proxy setting, even an empty one.
		api.HttpProxy = ""
	}
	c.wsTiming = wsfeed.Timing{
		Warmup:       500 * time.Millisecond,
		Idle:         time.Second,
		Check:        50 * time.Millisecond,
		Reconnect:    100 * time.Millisecond,
		ReconnectMax: 500 * time.Millisecond,
	}
	markets, symbols := fakeMarkets(t, symbolCount)
	c.api.SetMarkets(ccxt.MarketInterfacesToList(markets), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates, err := c.Tickers(ctx, symbols)
	if err != nil {
		t.Fatal(err)
	}

	// A book update moves QuoteReceivedAt, a price update leaves it.
	var mu sync.Mutex
	price, book := map[string]time.Time{}, map[string]time.Time{}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		quoted := map[string]time.Time{}
		for u := range updates {
			mu.Lock()
			if u.QuoteReceivedAt.Equal(quoted[u.Symbol]) {
				price[u.Symbol] = time.Now()
			} else {
				book[u.Symbol] = time.Now()
				quoted[u.Symbol] = u.QuoteReceivedAt
			}
			mu.Unlock()
		}
	}()

	behind := func(since time.Time) []string {
		mu.Lock()
		defer mu.Unlock()
		var out []string
		for _, symbol := range symbols {
			if !price[symbol].After(since) {
				out = append(out, "price "+symbol)
			}
			if !book[symbol].After(since) {
				out = append(out, "book "+symbol)
			}
		}
		return out
	}
	waitForAll := func(since time.Time) []string {
		deadline := time.Now().Add(recovery)
		for {
			missing := behind(since)
			if len(missing) == 0 || time.Now().After(deadline) {
				return missing
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	if missing := waitForAll(time.Time{}); len(missing) > 0 {
		t.Fatalf("%d streams never started, e.g. %v", len(missing), missing[:min(len(missing), 5)])
	}

	// The gaps follow the issue's: 12, 8, 25 and 13 s, a tenth of each.
	for _, gap := range []time.Duration{0, 1200, 800, 2500, 1300} {
		time.Sleep(gap*time.Millisecond + rand.N(200*time.Millisecond))
		fake.outage(outage)
	}
	time.Sleep(outage)
	over := time.Now()

	if missing := waitForAll(over); len(missing) > 0 {
		t.Errorf("%d streams did not resume in %s, e.g. %v", len(missing), recovery, missing[:min(len(missing), 5)])
	}
	t.Logf("all streams resumed %s after the last outage, %d dials", time.Since(over).Round(time.Millisecond), fake.dials.Load())

	// Replaced instances must not keep their connections.
	waitUntil(t, "one connection", func() bool { return fake.open() <= 1 })
	cancel()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("the ticker channel was not closed")
	}
	waitUntil(t, "no connection after cancel", func() bool { return fake.open() == 0 })
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Errorf("timed out waiting for %s", what)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
