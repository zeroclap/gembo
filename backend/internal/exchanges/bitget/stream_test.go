package bitget

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

// fakeStream is Bitget's public WebSocket as its documentation describes it, as
// far as the adapter uses it: it answers "ping", acknowledges a subscription
// and keeps pushing its ticker.
type fakeStream struct {
	mu          sync.Mutex
	connections []*subscriptions
}

type subscriptions struct {
	args  []map[string]string
	times []time.Time
}

// bookless is a contract whose ticker the fake sends with no bid and no ask.
const bookless = "S007USDT"

func (f *fakeStream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = ws.Close() }()

	subs := &subscriptions{}
	f.mu.Lock()
	f.connections = append(f.connections, subs)
	f.mu.Unlock()

	var write sync.Mutex
	send := func(data []byte) error {
		write.Lock()
		defer write.Unlock()
		return ws.WriteMessage(websocket.TextMessage, data)
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			f.mu.Lock()
			args := subs.args
			f.mu.Unlock()
			for _, arg := range args {
				ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
				bid, ask := "99", "101"
				if arg["instId"] == bookless {
					bid, ask = "0", "0"
				}
				push, _ := json.Marshal(map[string]any{
					"action": "snapshot",
					"arg":    arg,
					"data": []any{map[string]string{
						"instId": arg["instId"], "lastPr": "100", "bidPr": bid, "askPr": ask,
						"bidSz": "1.5", "askSz": "2", "high24h": "110", "low24h": "90",
						"change24h": "0.01", "baseVolume": "10", "quoteVolume": "1000", "ts": ts,
					}},
				})
				if send(push) != nil {
					return
				}
			}
		}
	}()

	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if string(data) == "ping" {
			if send([]byte("pong")) != nil {
				return
			}
			continue
		}
		var request struct {
			Op   string              `json:"op"`
			Args []map[string]string `json:"args"`
		}
		if json.Unmarshal(data, &request) != nil || request.Op != "subscribe" {
			continue
		}
		for _, arg := range request.Args {
			f.mu.Lock()
			subs.args = append(subs.args, arg)
			subs.times = append(subs.times, time.Now())
			f.mu.Unlock()
			ack, _ := json.Marshal(map[string]any{"event": "subscribe", "arg": arg})
			if send(ack) != nil {
				return
			}
		}
	}
}

// Every contract with a book gets its quotes, sizes in base units, over
// connections that hold at most shardSize contracts and subscribe them spaced.
func TestTickers(t *testing.T) {
	fake := &fakeStream{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	url := "ws" + strings.TrimPrefix(server.URL, "http")

	const count = shardSize + 5
	var rows []any
	var symbols []string
	for i := range count {
		baseCoin := fmt.Sprintf("S%03d", i)
		rows = append(rows, contract(baseCoin))
		symbols = append(symbols, baseCoin+"/USDT:USDT")
	}
	v := privatetest.New(t)
	v.Reply(contractsRoute, 200, envelope(t, rows))

	c := New(discardLogger())
	v.Install(c.api)
	c.configure = func(api *ccxtpro.Bitget) {
		v.Install(api)
		api.Urls["api"].(map[string]any)["ws"].(map[string]any)["public"] = url
		// CCXT dials a ws:// URL only with a proxy setting, even an empty one.
		api.HttpProxy = ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ch, err := c.Tickers(ctx, symbols)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]domain.Ticker{}
	for len(got) < count-1 {
		ticker, ok := <-ch
		if !ok {
			t.Fatalf("tickers of %d contracts, want %d", len(got), count-1)
		}
		got[ticker.Symbol] = ticker
	}
	if _, published := got["S007/USDT:USDT"]; published {
		t.Error("a contract with no bid and no ask was published")
	}
	q := got["S000/USDT:USDT"]
	if q.ExchangeID != "bitget" || q.Bid.String() != "99" || q.Ask.String() != "101" || q.Price.String() != "100" ||
		q.Volume24h.String() != "10" || q.High24h.String() != "110" || q.Low24h.String() != "90" {
		t.Errorf("ticker: %+v", q)
	}
	if !q.BidQty.Valid || q.BidQty.Decimal.String() != "1.5" || !q.AskQty.Valid || q.AskQty.Decimal.String() != "2" {
		t.Errorf("sizes %v / %v, want 1.5 and 2", q.BidQty, q.AskQty)
	}
	// Bitget states a fraction.
	if !q.Change24h.Valid || q.Change24h.Decimal.String() != "1" {
		t.Errorf("change_24h %v, want 1", q.Change24h)
	}
	if age := time.Since(q.SourceTime); age < 0 || age > 10*time.Second {
		t.Errorf("source time %s is not the venue's", q.SourceTime)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	var sizes []int
	for _, conn := range fake.connections {
		sizes = append(sizes, len(conn.args))
		for _, arg := range conn.args {
			if arg["instType"] != "USDT-FUTURES" || arg["channel"] != "ticker" || arg["instId"] == "" {
				t.Fatalf("subscribed %v", arg)
			}
		}
		// The pacer's turns are subscribeGap apart. A send can be late for its
		// turn, so the whole run of them is measured, with one gap of leeway.
		if n := len(conn.times); n > 1 {
			if took, want := conn.times[n-1].Sub(conn.times[0]), time.Duration(n-2)*subscribeGap; took < want {
				t.Errorf("%d subscribe messages in %s, want at least %s", n, took, want)
			}
		}
	}
	if len(sizes) != 2 || sizes[0]+sizes[1] != count || max(sizes[0], sizes[1]) != shardSize {
		t.Errorf("connections hold %v contracts, want %d and %d", sizes, shardSize, count-shardSize)
	}
}
