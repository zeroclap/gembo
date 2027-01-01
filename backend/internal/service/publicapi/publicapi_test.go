package publicapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
	"github.com/zeroclap/gembo/internal/store/redismarket"
)

const btc = "BTC/USDT:USDT"

// testRedis is a database of its own on a local Redis, emptied before and
// after; the tests that need one are skipped where there is none.
func testRedis(t *testing.T) *goredis.Client {
	t.Helper()
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 12})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rc.Ping(ctx).Err(); err != nil {
		_ = rc.Close()
		t.Skipf("skipping: redis unavailable: %v", err)
	}
	if err := rc.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("clear the test database: %v", err)
	}
	t.Cleanup(func() {
		_ = rc.FlushDB(context.Background()).Err()
		_ = rc.Close()
	})
	return rc
}

// opportunities are a funding and a spread opportunity of each pair.
func opportunities(t *testing.T, pairs ...[2]string) []domain.Arbitrage {
	t.Helper()
	now := time.Now().UTC()
	d := decimal.RequireFromString
	quote := domain.QuoteTimes{SourceTime: now, ReceivedAt: now}
	var out []domain.Arbitrage
	for _, p := range pairs {
		leg := func(id string) domain.ArbitrageLeg {
			return domain.ArbitrageLeg{
				ExchangeID: id, FundingRate: d("0.0001"), IntervalHours: 8, Rate8h: d("0.0001"),
				NextFundingAt: now.Add(3 * time.Hour), Bid: d("100"), Ask: d("101"), Price: d("100.5"), Quote: quote,
			}
		}
		funding := domain.Arbitrage{
			Type: domain.ArbitrageTypeFunding, Symbol: btc, ExchangeA: p[0], ExchangeB: p[1], UpdatedAt: now,
			Funding: &domain.FundingArbitrage{Long: leg(p[0]), Short: leg(p[1]), NetRate8h: d("0.0002"), APR: d("21.9")},
		}
		spread := domain.Arbitrage{
			Type: domain.ArbitrageTypeSpread, Symbol: btc, ExchangeA: p[0], ExchangeB: p[1], UpdatedAt: now,
			Spread: &domain.SpreadArbitrage{
				BuyExchangeID: p[0], SellExchangeID: p[1], BuyBid: d("99"), BuyAsk: d("100"), SellBid: d("102"), SellAsk: d("103"),
				BuyQuote: quote, SellQuote: quote, SpreadPct: d("2"), NetSpreadPct: d("1.8"),
			},
		}
		for _, a := range []domain.Arbitrage{funding, spread} {
			if err := a.Identify(); err != nil {
				t.Fatal(err)
			}
			out = append(out, a)
		}
	}
	return out
}

// seed stores opportunities of a pair of listed venues, bybit and okx, and of one
// with a venue that is not served, and a market and a ticker of each.
func seed(t *testing.T, rc *goredis.Client) {
	t.Helper()
	ctx := context.Background()
	st := redistore.New(rc)
	for _, a := range opportunities(t, [2]string{"bybit", "okx"}, [2]string{"bybit", "gate"}) {
		if err := st.SetArbitrage(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"bybit", "okx", "gate"} {
		if err := st.SetMarket(ctx, domain.Market{ExchangeID: id, Symbol: btc}); err != nil {
			t.Fatal(err)
		}
		if err := st.SetTicker(ctx, domain.Ticker{ExchangeID: id, Symbol: btc, Price: decimal.NewFromInt(100)}); err != nil {
			t.Fatal(err)
		}
	}
}

// newHandler serves bybit and okx from rc.
func newHandler(t *testing.T, rc *goredis.Client, opts ...Option) *Handler {
	t.Helper()
	h, err := New(redismarket.New(rc), append([]Option{WithVenues("okx", "bybit"), WithUpdates(rc)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// reply is an envelope.
type reply struct {
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Next string `json:"next"`
}

func serve(t *testing.T, h http.Handler, r *http.Request) (*httptest.ResponseRecorder, reply) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out reply
	if strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: %v: %s", r.Method, r.URL, err, w.Body)
		}
	}
	return w, out
}

func get(t *testing.T, h http.Handler, target string) (*httptest.ResponseRecorder, reply) {
	t.Helper()
	return serve(t, h, httptest.NewRequest(http.MethodGet, target, nil))
}

// The route list is short and read-only, and a change to it is a decision: this
// test holds it.
func TestTheRouteList(t *testing.T) {
	h, err := New(redismarket.New(nil))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range h.routes() {
		got = append(got, r.pattern)
		if r.cost == nil || r.handler == nil {
			t.Errorf("%s has no cost or no handler", r.pattern)
		}
	}
	want := []string{
		"GET /v1/health",
		"GET /v1/exchanges",
		"GET /v1/tickers",
		"GET /v1/exchanges/{exchange}/markets",
		"GET /v1/exchanges/{exchange}/markets/{symbol}",
		"GET /v1/exchanges/{exchange}/tickers",
		"GET /v1/exchanges/{exchange}/tickers/{symbol}",
		"GET /v1/exchanges/{exchange}/funding-rates",
		"GET /v1/exchanges/{exchange}/funding-rates/{symbol}",
		"GET /v1/arbitrage/funding",
		"POST /v1/arbitrage/funding/simulate",
		"GET /v1/arbitrage/spread",
		"POST /v1/arbitrage/spread/simulate",
		"GET /v1/arbitrage/ws",
	}
	if !slices.Equal(got, want) {
		t.Errorf("routes are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Nothing of an account, an order or an operator is served, whatever it carries.
func TestItServesNothingPrivate(t *testing.T) {
	h := newHandler(t, testRedis(t))
	for _, r := range []string{
		"GET /v1/balances", "GET /v1/exchanges/bybit/balances", "GET /v1/account", "GET /v1/positions",
		"POST /v1/positions", "POST /v1/deals", "GET /v1/order-guard", "POST /v1/order-guard/resume",
		"GET /v1/wallets", "POST /v1/moves", "GET /v1/notifications", "POST /v1/auth/login",
		"POST /v1/auth/session", "DELETE /v1/flush",
		"POST /v1/arbitrage/funding", "DELETE /v1/exchanges/bybit/markets",
	} {
		method, path, _ := strings.Cut(r, " ")
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer anything")
		w, _ := serve(t, h, req)
		if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d, want 404 or 405", r, w.Code)
		}
	}
}

// Everything is served to anyone, and only of the venues named.
func TestItServesItsVenuesOnly(t *testing.T) {
	rc := testRedis(t)
	seed(t, rc)
	h := newHandler(t, rc, WithLimits(Limits{Burst: 1000}))

	w, out := get(t, h, "/v1/exchanges")
	if w.Code != http.StatusOK || string(out.Data) != `["bybit","okx"]` {
		t.Fatalf("exchanges: %d %s", w.Code, out.Data)
	}

	for _, path := range []string{
		"/v1/exchanges/bybit/markets", "/v1/exchanges/bybit/markets/BTC%2FUSDT:USDT",
		"/v1/exchanges/okx/tickers", "/v1/exchanges/okx/tickers/BTC%2FUSDT:USDT",
		"/v1/exchanges/okx/funding-rates",
	} {
		if w, out := get(t, h, path); w.Code != http.StatusOK {
			t.Errorf("%s: %d %+v", path, w.Code, out.Error)
		}
	}
	for _, path := range []string{
		"/v1/exchanges/gate/markets", "/v1/exchanges/gate/markets/BTC%2FUSDT:USDT",
		"/v1/exchanges/gate/tickers", "/v1/exchanges/gate/tickers/BTC%2FUSDT:USDT",
		"/v1/exchanges/gate/funding-rates", "/v1/exchanges/gate/funding-rates/BTC%2FUSDT:USDT",
	} {
		if w, _ := get(t, h, path); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, w.Code)
		}
	}
	if _, out := get(t, h, "/v1/tickers"); strings.Contains(string(out.Data), "gate") || !strings.Contains(string(out.Data), "okx") {
		t.Errorf("all tickers: %s", out.Data)
	}

	for _, strategy := range []string{"funding", "spread"} {
		for _, query := range []string{"", "?symbol=BTC%2FUSDT:USDT", "?limit=1000"} {
			path := "/v1/arbitrage/" + strategy + query
			w, out := get(t, h, path)
			var rows []domain.Arbitrage
			if err := json.Unmarshal(out.Data, &rows); err != nil || w.Code != http.StatusOK {
				t.Fatalf("%s: %d %v", path, w.Code, err)
			}
			if len(rows) != 1 || rows[0].ExchangeA != "bybit" || rows[0].ExchangeB != "okx" {
				t.Errorf("%s: %+v", path, rows)
			}
		}
	}

	simulate := func(path, body string) (int, reply) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		w, out := serve(t, h, req)
		return w.Code, out
	}
	code, out := simulate("/v1/arbitrage/funding/simulate",
		`{"symbol":"BTC/USDT:USDT","long_exchange_id":"bybit","short_exchange_id":"okx","position_size":"1000"}`)
	if code != http.StatusOK || !strings.Contains(string(out.Data), `"best_prices_only":true`) {
		t.Errorf("funding simulation: %d %s %+v", code, out.Data, out.Error)
	}
	code, out = simulate("/v1/arbitrage/spread/simulate",
		`{"symbol":"BTC/USDT:USDT","buy_exchange_id":"bybit","sell_exchange_id":"okx","position_size":"1000","target_spread_pct":"0"}`)
	if code != http.StatusOK || !strings.Contains(string(out.Data), `"best_prices_only":true`) {
		t.Errorf("spread simulation: %d %s %+v", code, out.Data, out.Error)
	}
	for path, body := range map[string]string{
		"/v1/arbitrage/funding/simulate": `{"symbol":"BTC/USDT:USDT","long_exchange_id":"bybit","short_exchange_id":"gate","position_size":"1000"}`,
		"/v1/arbitrage/spread/simulate":  `{"symbol":"BTC/USDT:USDT","buy_exchange_id":"bybit","sell_exchange_id":"gate","position_size":"1000","target_spread_pct":"0"}`,
	} {
		if code, out := simulate(path, body); code != http.StatusNotFound {
			t.Errorf("%s of a venue not served: %d %+v", path, code, out.Error)
		}
	}
}

func TestHealth(t *testing.T) {
	for env, want := range map[config.Env]string{config.EnvCI: "ci", "": "prod"} {
		opts := []Option{}
		if env != "" {
			opts = append(opts, WithEnvironment(env))
		}
		h := newHandler(t, testRedis(t), opts...)
		w, out := get(t, h, "/v1/health")
		if w.Code != http.StatusOK || string(out.Data) != `{"status":"ok","environment":"`+want+`"}` {
			t.Errorf("health: %d %s", w.Code, out.Data)
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Error("no nosniff")
		}
	}
}

func TestABodyOverTheLimitIsRefused(t *testing.T) {
	h := newHandler(t, testRedis(t))
	body := `{"symbol":"` + strings.Repeat("A", maxBody) + `"}`
	for _, path := range []string{"/v1/arbitrage/funding/simulate", "/v1/arbitrage/spread/simulate"} {
		w, out := serve(t, h, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %+v", path, w.Code, out.Error)
		}
	}
}

// A client address has a burst of units and then as many as its rate gives; a
// whole list costs more than one thing.
func TestTheRateOfAnAddress(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	rc := testRedis(t)
	h := newHandler(t, rc,
		WithLimits(Limits{RequestsPerMinute: 60, Burst: 20}),
		func(o *options) { o.now = func() time.Time { return now } })

	from := func(addr, target string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.RemoteAddr = addr + ":1234"
		w, _ := serve(t, h, r)
		return w
	}
	// Two whole lists are the whole burst.
	for range 2 {
		if w := from("192.0.2.1", "/v1/arbitrage/funding"); w.Code != http.StatusOK {
			t.Fatalf("within the burst: %d", w.Code)
		}
	}
	w := from("192.0.2.1", "/v1/exchanges")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" ||
		!strings.Contains(w.Body.String(), `"rate_limited"`) {
		t.Fatalf("over the burst: %d %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	// Another address has its own.
	if w := from("192.0.2.2", "/v1/exchanges"); w.Code != http.StatusOK {
		t.Errorf("another address: %d", w.Code)
	}
	// A unit a second, and a request that is no route's costs one too.
	now = now.Add(time.Second)
	if w := from("192.0.2.1", "/nothing/here"); w.Code != http.StatusNotFound {
		t.Errorf("a second later: %d", w.Code)
	}
	if w := from("192.0.2.1", "/nothing/here"); w.Code != http.StatusTooManyRequests {
		t.Errorf("and no more: %d", w.Code)
	}
	// A refused request takes nothing: ten seconds give a whole list again.
	now = now.Add(5 * time.Second)
	if w := from("192.0.2.1", "/v1/tickers"); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "5" {
		t.Errorf("half a list's worth: %d %q", w.Code, w.Header().Get("Retry-After"))
	}
	now = now.Add(5 * time.Second)
	if w := from("192.0.2.1", "/v1/tickers"); w.Code != http.StatusOK {
		t.Errorf("a list's worth: %d", w.Code)
	}
}

func TestWhatAReadCosts(t *testing.T) {
	for query, want := range map[string]int{
		"":                     costAll,
		"?symbol=BTC":          costOne,
		"?symbol=BTC&limit=10": costOne,
		"?limit=1":             costOne,
		"?limit=200":           2,
		"?limit=1000":          6,
		"?limit=1001":          costOne, // refused before anything is read
		"?limit=x":             costOne,
		"?after=x":             costAll,
	} {
		if got := opportunityCost(httptest.NewRequest(http.MethodGet, "/v1/arbitrage/funding"+query, nil)); got != want {
			t.Errorf("%q costs %d, want %d", query, got, want)
		}
	}
}

// Only so many whole lists are made at once.
func TestWholeReadsWaitTheirTurn(t *testing.T) {
	rc := testRedis(t)
	seed(t, rc)
	h := newHandler(t, rc, WithLimits(Limits{Burst: 100}))

	for range maxWholeReads {
		h.whole <- struct{}{}
	}
	// One thing is served all the same.
	if w, _ := get(t, h, "/v1/exchanges/bybit/markets/BTC%2FUSDT:USDT"); w.Code != http.StatusOK {
		t.Fatalf("one market: %d", w.Code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/arbitrage/funding", nil).WithContext(ctx))
	if w.Body.Len() != 0 {
		t.Errorf("a client that left was answered: %s", w.Body)
	}
	w2, out := get(t, h, "/v1/arbitrage/funding")
	if w2.Code != http.StatusServiceUnavailable || out.Error == nil || out.Error.Code != "busy" || w2.Header().Get("Retry-After") == "" {
		t.Errorf("with no slot: %d %+v", w2.Code, out.Error)
	}

	<-h.whole
	w3, out := get(t, h, "/v1/arbitrage/funding")
	if w3.Code != http.StatusOK || !strings.Contains(string(out.Data), "bybit") ||
		w3.Header().Get("Content-Type") != "application/json; charset=utf-8" || w3.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("with a slot: %d %s %v", w3.Code, out.Data, w3.Header())
	}
}

// dial opens the feed of a server from addr, as a proxy would name it.
func dial(url, addr string, header http.Header) (*websocket.Conn, *http.Response, error) {
	h := http.Header{"X-Forwarded-For": {addr}}
	for k, v := range header {
		h[k] = v
	}
	return websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(url, "http")+"/v1/arbitrage/ws", h)
}

// server serves h behind a proxy on this machine.
func server(t *testing.T, rc *goredis.Client, limits Limits, opts ...Option) *httptest.Server {
	t.Helper()
	proxy, err := parsePrefix("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	limits.TrustedProxies = []netip.Prefix{proxy}
	srv := httptest.NewServer(newHandler(t, rc, append(opts, WithLimits(limits))...))
	t.Cleanup(srv.Close)
	return srv
}

func TestTheOpenFeedsOfAnAddressAndOfAll(t *testing.T) {
	srv := server(t, testRedis(t), Limits{SocketsPerAddress: 2, MaxSockets: 3})

	open := func(addr string, wantStatus int, wantCode string) *websocket.Conn {
		t.Helper()
		conn, resp, err := dial(srv.URL, addr, nil)
		if wantStatus == http.StatusSwitchingProtocols {
			if err != nil {
				t.Fatalf("dial from %s: %v", addr, err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			return conn
		}
		if err == nil {
			_ = conn.Close()
			t.Fatalf("dial from %s: opened, want %d", addr, wantStatus)
		}
		var out reply
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != wantStatus || out.Error == nil || out.Error.Code != wantCode {
			t.Errorf("dial from %s: %d %+v, want %d %s", addr, resp.StatusCode, out.Error, wantStatus, wantCode)
		}
		return nil
	}
	first := open("192.0.2.1", http.StatusSwitchingProtocols, "")
	open("192.0.2.1", http.StatusSwitchingProtocols, "")
	open("192.0.2.1", http.StatusTooManyRequests, "too_many_sockets")
	open("192.0.2.2", http.StatusSwitchingProtocols, "")
	open("192.0.2.3", http.StatusServiceUnavailable, "busy")

	// A closed one is given back.
	_ = first.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, _, err := dial(srv.URL, "192.0.2.1", nil)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no feed after one closed: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWhichPagesMayOpenTheFeed(t *testing.T) {
	srv := server(t, testRedis(t), Limits{}, WithWebOrigins("https://app.example.com"))
	for origin, want := range map[string]bool{
		"":                          true,
		srv.URL:                     true, // this host's
		"https://app.example.com":   true,
		"https://other.example.com": false,
		"null":                      false,
	} {
		header := http.Header{}
		if origin != "" {
			header.Set("Origin", origin)
		}
		conn, _, err := dial(srv.URL, "192.0.2.1", header)
		if err == nil {
			_ = conn.Close()
		}
		if (err == nil) != want {
			t.Errorf("origin %q: opened %t, want %t", origin, err == nil, want)
		}
	}
}

// The feed gives a pair of venues that are served, and no other, and moves to
// another pair no sooner than resubscribeInterval.
func TestTheFeed(t *testing.T) {
	rc := testRedis(t)
	seed(t, rc)
	srv := server(t, rc, Limits{})
	conn, _, err := dial(srv.URL, "192.0.2.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	subscribe := func(symbol, a, b string) {
		t.Helper()
		msg := map[string]any{"type": "subscribe", "data": map[string]string{"symbol": symbol, "exchange_a": a, "exchange_b": b}}
		if err := conn.WriteJSON(msg); err != nil {
			t.Fatal(err)
		}
	}
	type message struct {
		Type string           `json:"type"`
		Data domain.Arbitrage `json:"data"`
	}
	read := func() message {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		var m message
		if err := conn.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	// A pair with a venue that is not served is not followed: the next answer is
	// of the pair asked for after it, both strategies of it.
	subscribe(btc, "bybit", "gate")
	subscribe(btc, "okx", "bybit")
	started := time.Now()
	for range 2 {
		if m := read(); m.Type != "arbitrage" || m.Data.ExchangeA != "bybit" || m.Data.ExchangeB != "okx" {
			t.Fatalf("got %+v", m)
		}
	}
	// A second subscription waits its turn, and then is the newest asked for.
	subscribe("ETH/USDT:USDT", "bybit", "okx")
	subscribe(btc, "bybit", "okx")
	for range 2 {
		if m := read(); m.Data.Symbol != btc {
			t.Fatalf("got %+v", m)
		}
	}
	if since := time.Since(started); since < resubscribeInterval-50*time.Millisecond {
		t.Errorf("moved after %s, sooner than %s", since, resubscribeInterval)
	}

	// A message over the limit ends the feed.
	subscribe(strings.Repeat("A", 8<<10), "bybit", "okx")
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
				t.Errorf("closed with %v", err)
			}
			break
		}
	}
}
