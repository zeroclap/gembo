//go:build !race

// Not built with the race detector, for the reason gate's reconnect_test.go is
// not: CCXT writes its connection timer fields without a lock while a connection
// fails, as this one does when the test ends. The race that matters, on the calls
// that wait, is guardPositions's, and private_test.go tests it.

package hyperliquid

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"
	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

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
		// The venue states the positions again and again, and one that comes while
		// no call waits is lost.
		state, again := "", time.NewTicker(20*time.Millisecond)
		defer again.Stop()
		for {
			select {
			case state = <-send:
			case <-again.C:
				if state == "" {
					continue
				}
				_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"channel":"clearinghouseState","data":{"dex":"","user":"`+
					strings.ToLower(mainWallet)+`","clearinghouseState":`+state+`}}`))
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
	deadline := time.Now().Add(10 * time.Second)
	for got = next("none"); len(got) != 0; got = next("none") {
		if time.Now().After(deadline) {
			t.Fatalf("positions = %+v, want none", got)
		}
	}
}
