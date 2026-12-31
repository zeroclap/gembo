package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// wsTestStore extends mockStore to return test data for WS tests.
type wsTestStore struct {
	mockStore
	arb *domain.Arbitrage
}

func (s *wsTestStore) GetArbitrage(_ context.Context, _ domain.ArbitrageType, _, _, _ string) (*domain.Arbitrage, error) {
	return s.arb, nil
}

// mockExchange implements exchange.Exchange for test registry.
type mockExchange struct{ id string }

func (m *mockExchange) ID() string                                       { return m.id }
func (m *mockExchange) Run(context.Context) error                        { return nil }
func (m *mockExchange) Markets(context.Context) ([]domain.Market, error) { return nil, nil }
func (m *mockExchange) Tickers(context.Context, []string) (<-chan domain.Ticker, error) {
	return nil, nil
}
func (m *mockExchange) FundingRates(context.Context) (<-chan domain.FundingRate, error) {
	return nil, nil
}

func skipWithoutRedis(t testing.TB) *goredis.Client {
	t.Helper()
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 15})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rc.Ping(ctx).Err(); err != nil {
		t.Skipf("skipping: redis unavailable: %v", err)
	}
	return rc
}

func TestArbitrageWS_SubscribeAndReceiveSnapshot(t *testing.T) {
	rc := skipWithoutRedis(t)
	defer rc.Close()

	st := &wsTestStore{
		arb: &domain.Arbitrage{
			Type:      domain.ArbitrageTypeFunding,
			Symbol:    "BTC/USDT:USDT",
			ExchangeA: "binance",
			ExchangeB: "bybit",
			Funding: &domain.FundingArbitrage{
				Long:  domain.ArbitrageLeg{ExchangeID: "binance", Rate8h: decimal.NewFromFloat(0.001)},
				Short: domain.ArbitrageLeg{ExchangeID: "bybit", Rate8h: decimal.NewFromFloat(0.002)},
				APR:   decimal.NewFromFloat(12.5),
			},
		},
	}

	reg := base.NewRegistry()
	reg.Register(&mockExchange{id: "binance"})
	reg.Register(&mockExchange{id: "bybit"})

	h := NewHandler(reg, st, WithRedis(rc), WithJWTSecret(testJWTSecret), WithTokenTTL(time.Hour), WithTokenDenylist(newFakeDenylist()))
	srv := httptest.NewServer(h)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/arbitrage/ws"
	dialHdr := http.Header{"Authorization": {"Bearer " + testToken()}}
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, dialHdr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.Close()

	// Subscribe.
	if err := ws.WriteJSON(map[string]interface{}{
		"type": "subscribe",
		"data": map[string]string{
			"symbol":     "BTC/USDT:USDT",
			"exchange_a": "binance",
			"exchange_b": "bybit",
		},
	}); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}

	// Read snapshot — single arbitrage message.
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, msg, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}

	var envelope struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(msg, &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if envelope.Type != "arbitrage" {
		t.Fatalf("expected type 'arbitrage', got %q", envelope.Type)
	}

	var update domain.Arbitrage
	if err := json.Unmarshal(envelope.Data, &update); err != nil {
		t.Fatalf("unmarshal arbitrage: %v", err)
	}
	if update.Funding == nil {
		t.Fatal("expected non-nil funding arbitrage in snapshot")
	}
}

// wsFundingRow is a funding opportunity of a pair, as the worker publishes it.
func wsFundingRow(symbol, exA, exB string, updated time.Time) domain.Arbitrage {
	return domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding, Symbol: symbol, ExchangeA: exA, ExchangeB: exB, UpdatedAt: updated,
		Funding: &domain.FundingArbitrage{
			Long:  domain.ArbitrageLeg{ExchangeID: exA, Rate8h: decimal.NewFromFloat(0.001)},
			Short: domain.ArbitrageLeg{ExchangeID: exB, Rate8h: decimal.NewFromFloat(0.003)},
			APR:   decimal.NewFromFloat(15.0),
		},
	}
}

// wsPublishLoop publishes payload on channel every 20 ms until it is stopped: a
// test cannot tell when the server has subscribed, so it publishes until it has.
func wsPublishLoop(rc *goredis.Client, channel string, payload []byte) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case <-done:
				return
			default:
				rc.Publish(context.Background(), channel, payload)
				time.Sleep(20 * time.Millisecond)
			}
		}
	}()
	return func() { close(done); <-finished }
}

// wsReceived is one message the server sent, with its data read as far as the
// tests look.
type wsReceived struct {
	Type string
	Data struct {
		Type      domain.ArbitrageType     `json:"type"`
		Symbol    string                   `json:"symbol"`
		ExchangeA string                   `json:"exchange_a"`
		ExchangeB string                   `json:"exchange_b"`
		Funding   *domain.FundingArbitrage `json:"funding"`
		Removed   bool                     `json:"removed"`
		UpdatedAt time.Time                `json:"updated_at"`
	}
}

// wsClient reads what the server sends in the background, because a read that
// times out ends a gorilla connection for good: a test reads from what has
// arrived, as often as it likes.
type wsClient struct {
	*websocket.Conn
	in chan wsReceived
}

func newWSClient(ws *websocket.Conn) *wsClient {
	c := &wsClient{Conn: ws, in: make(chan wsReceived, 1024)}
	go func() {
		defer close(c.in)
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var envelope struct {
				Type string          `json:"type"`
				Data json.RawMessage `json:"data"`
			}
			if json.Unmarshal(msg, &envelope) != nil {
				continue
			}
			r := wsReceived{Type: envelope.Type}
			_ = json.Unmarshal(envelope.Data, &r.Data)
			c.in <- r
		}
	}()
	return c
}

// readFor returns what the server sends in the next d.
func (c *wsClient) readFor(d time.Duration) []wsReceived {
	var got []wsReceived
	timeout := time.After(d)
	for {
		select {
		case m, ok := <-c.in:
			if !ok {
				return got
			}
			got = append(got, m)
		case <-timeout:
			return got
		}
	}
}

// wsConnect opens the pair feed of a handler on st and subscribes to a pair.
func wsConnect(t *testing.T, rc *goredis.Client, st store.Store, symbol, exA, exB string) *wsClient {
	t.Helper()
	reg := base.NewRegistry()
	reg.Register(&mockExchange{id: "binance"})
	reg.Register(&mockExchange{id: "bybit"})
	h := NewHandler(reg, st, WithRedis(rc), WithJWTSecret(testJWTSecret), WithTokenTTL(time.Hour), WithTokenDenylist(newFakeDenylist()))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/arbitrage/ws"
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer " + testToken()}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	wsSubscribe(t, ws, symbol, exA, exB)
	return newWSClient(ws)
}

func wsSubscribe(t *testing.T, ws *websocket.Conn, symbol, exA, exB string) {
	t.Helper()
	if err := ws.WriteJSON(map[string]any{
		"type": "subscribe",
		"data": map[string]string{"symbol": symbol, "exchange_a": exA, "exchange_b": exB},
	}); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}
}

func TestArbitrageWS_PubSubForward(t *testing.T) {
	rc := skipWithoutRedis(t)
	defer func() { _ = rc.Close() }()

	// The store holds nothing, so there is no snapshot: the client hears what is
	// published on its pair's channel.
	ws := wsConnect(t, rc, &wsTestStore{}, "BTC/USDT:USDT", "binance", "bybit")

	arbJSON, _ := json.Marshal(wsFundingRow("BTC/USDT:USDT", "binance", "bybit", time.Now()))
	stop := wsPublishLoop(rc, rediskey.ArbitragePairPubSub("funding", "BTC/USDT:USDT", "binance", "bybit"), arbJSON)
	defer stop()

	// Read messages until we get the forwarded arbitrage update.
	var found bool
	for _, m := range ws.readFor(300 * time.Millisecond) {
		if m.Type == "arbitrage" && m.Data.Type == domain.ArbitrageTypeFunding {
			found = true
			if m.Data.Funding == nil || m.Data.Funding.Timing == nil {
				t.Error("the feed's row does not say when to enter (issue #366)")
			}
		}
	}
	if !found {
		t.Fatal("never received funding arbitrage update via Pub/Sub")
	}
}

// A client hears of its pair and no other (issue #250): not another symbol, not
// another pair of venues, and no decoding of them either, since their channels are
// not subscribed to.
func TestArbitrageWS_ForwardsItsPairOnly(t *testing.T) {
	rc := skipWithoutRedis(t)
	defer func() { _ = rc.Close() }()
	ws := wsConnect(t, rc, &wsTestStore{}, "BTC/USDT:USDT", "binance", "bybit")

	now := time.Now()
	for _, other := range []domain.Arbitrage{
		wsFundingRow("ETH/USDT:USDT", "binance", "bybit", now), // another symbol
		wsFundingRow("BTC/USDT:USDT", "binance", "okx", now),   // another pair of venues
	} {
		payload, _ := json.Marshal(other)
		stop := wsPublishLoop(rc, rediskey.ArbitragePairPubSub("funding", other.Symbol, other.ExchangeA, other.ExchangeB), payload)
		defer stop()
	}
	// The pair the client asked for, named the other way round: the same channel.
	own, _ := json.Marshal(wsFundingRow("BTC/USDT:USDT", "binance", "bybit", now))
	stop := wsPublishLoop(rc, rediskey.ArbitragePairPubSub("funding", "BTC/USDT:USDT", "bybit", "binance"), own)
	defer stop()

	got := ws.readFor(500 * time.Millisecond)
	if len(got) == 0 {
		t.Fatal("the client heard nothing of its own pair")
	}
	for _, m := range got {
		if m.Data.Symbol != "BTC/USDT:USDT" || m.Data.ExchangeA != "binance" || m.Data.ExchangeB != "bybit" {
			t.Errorf("the client was sent %s of %s %s-%s, which is not its pair", m.Type, m.Data.Symbol, m.Data.ExchangeA, m.Data.ExchangeB)
		}
	}
}

func TestArbitrageWS_PassesARemovalOn(t *testing.T) {
	rc := skipWithoutRedis(t)
	defer func() { _ = rc.Close() }()
	ws := wsConnect(t, rc, &wsTestStore{}, "BTC/USDT:USDT", "binance", "bybit")

	gone, _ := json.Marshal(domain.ArbitrageRemoval{
		Removed: true, Type: domain.ArbitrageTypeSpread, Symbol: "BTC/USDT:USDT", ExchangeA: "binance", ExchangeB: "bybit", RemovedAt: time.Now(),
	})
	stop := wsPublishLoop(rc, rediskey.ArbitragePairPubSub("spread", "BTC/USDT:USDT", "binance", "bybit"), gone)
	defer stop()

	var removals []wsReceived
	for _, m := range ws.readFor(300 * time.Millisecond) {
		if m.Type == "arbitrage_removed" {
			removals = append(removals, m)
		}
	}
	if len(removals) == 0 {
		t.Fatal("the client was not told that the opportunity was removed")
	}
	if m := removals[0]; m.Data.Type != domain.ArbitrageTypeSpread || m.Data.Symbol != "BTC/USDT:USDT" || !m.Data.Removed {
		t.Errorf("the removal says %+v, want the spread of BTC/USDT:USDT removed", m.Data)
	}
}

func TestArbitrageWS_MovesToTheChannelsOfANewPair(t *testing.T) {
	rc := skipWithoutRedis(t)
	defer func() { _ = rc.Close() }()
	ws := wsConnect(t, rc, &wsTestStore{}, "BTC/USDT:USDT", "binance", "bybit")

	now := time.Now()
	first, _ := json.Marshal(wsFundingRow("BTC/USDT:USDT", "binance", "bybit", now))
	second, _ := json.Marshal(wsFundingRow("ETH/USDT:USDT", "binance", "bybit", now))
	stopFirst := wsPublishLoop(rc, rediskey.ArbitragePairPubSub("funding", "BTC/USDT:USDT", "binance", "bybit"), first)
	defer stopFirst()
	stopSecond := wsPublishLoop(rc, rediskey.ArbitragePairPubSub("funding", "ETH/USDT:USDT", "binance", "bybit"), second)
	defer stopSecond()

	if got := ws.readFor(200 * time.Millisecond); len(got) == 0 || got[0].Data.Symbol != "BTC/USDT:USDT" {
		t.Fatalf("before it moved, the client heard %+v, want BTC", got)
	}

	wsSubscribe(t, ws.Conn, "ETH/USDT:USDT", "binance", "bybit")
	// Until the first of the new pair arrives the old one may still be in flight.
	moved := false
	deadline := time.Now().Add(3 * time.Second)
	for !moved && time.Now().Before(deadline) {
		for _, m := range ws.readFor(100 * time.Millisecond) {
			moved = moved || m.Data.Symbol == "ETH/USDT:USDT"
		}
	}
	if !moved {
		t.Fatal("the client never heard of the pair it moved to")
	}
	for _, m := range ws.readFor(300 * time.Millisecond) {
		if m.Data.Symbol != "ETH/USDT:USDT" {
			t.Errorf("after it moved, the client was sent %s of %s", m.Type, m.Data.Symbol)
		}
	}
}

// An update published before the snapshot was read can reach the client after it
// (the subscription is made first so that none is missed). It must not take the
// client back to an older state.
func TestArbitrageWS_DoesNotTakeTheClientBackBeforeItsSnapshot(t *testing.T) {
	rc := skipWithoutRedis(t)
	defer func() { _ = rc.Close() }()

	now := time.Now().UTC()
	snapshot := wsFundingRow("BTC/USDT:USDT", "binance", "bybit", now)
	st := &wsTestStore{arb: &snapshot}
	ws := wsConnect(t, rc, st, "BTC/USDT:USDT", "binance", "bybit")

	older, _ := json.Marshal(wsFundingRow("BTC/USDT:USDT", "binance", "bybit", now.Add(-time.Minute)))
	oldGone, _ := json.Marshal(domain.ArbitrageRemoval{
		Removed: true, Type: domain.ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT", ExchangeA: "binance", ExchangeB: "bybit", RemovedAt: now.Add(-time.Minute),
	})
	newer, _ := json.Marshal(wsFundingRow("BTC/USDT:USDT", "binance", "bybit", now.Add(time.Minute)))
	channel := rediskey.ArbitragePairPubSub("funding", "BTC/USDT:USDT", "binance", "bybit")
	stopOld := wsPublishLoop(rc, channel, older)
	defer stopOld()
	stopGone := wsPublishLoop(rc, channel, oldGone)
	defer stopGone()
	time.Sleep(200 * time.Millisecond)
	stopNew := wsPublishLoop(rc, channel, newer)
	defer stopNew()

	var sawNewer bool
	for _, m := range ws.readFor(500 * time.Millisecond) {
		if m.Type == "arbitrage_removed" {
			t.Error("a removal older than the snapshot was sent")
		}
		if m.Type == "arbitrage" && m.Data.UpdatedAt.Before(now) {
			t.Errorf("an update of %s was sent after the snapshot of %s", m.Data.UpdatedAt, now)
		}
		sawNewer = sawNewer || (m.Type == "arbitrage" && m.Data.UpdatedAt.After(now))
	}
	if !sawNewer {
		t.Error("the client never heard of the newer update")
	}
}
