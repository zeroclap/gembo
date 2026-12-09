package e2eprivate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// fakeAPI is the REST API's routes, as far as the client uses them.
type fakeAPI struct {
	mu       sync.Mutex
	requests []string
	bodies   map[string]map[string]any
	auth     map[string]string
	query    map[string]string
	answers  map[string]string // "METHOD /path" -> data JSON
	status   map[string]int
	errCode  map[string]string
}

func newFakeAPI(t *testing.T) (*fakeAPI, *httptest.Server) {
	t.Helper()
	f := &fakeAPI{bodies: map[string]map[string]any{}, auth: map[string]string{}, query: map[string]string{},
		answers: map[string]string{}, status: map[string]int{}, errCode: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		key := r.Method + " " + r.URL.Path
		f.requests = append(f.requests, key)
		f.auth[key] = r.Header.Get("Authorization")
		f.query[key] = r.URL.RawQuery
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			f.bodies[key] = m
		}
		status := f.status[key]
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		if code := f.errCode[key]; code != "" {
			_, _ = io.WriteString(w, `{"data":null,"error":{"code":"`+code+`","message":"refused"},"ts":"x"}`)
			return
		}
		data := f.answers[key]
		if data == "" {
			data = "null"
		}
		_, _ = io.WriteString(w, `{"data":`+data+`,"error":null,"ts":"x"}`)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func signedIn(t *testing.T) (*HTTPAPI, *fakeAPI) {
	t.Helper()
	f, srv := newFakeAPI(t)
	f.answers["POST /v1/auth/login"] = `{"token":"tok"}`
	f.answers["POST /v1/account/credentials"] = `{"id":"cred-1"}`
	c := NewHTTPAPI(srv.URL)
	if err := c.SignIn(context.Background(), "op@localhost", "pw"); err != nil {
		t.Fatal(err)
	}
	return c, f
}

func TestSignInKeepsTheTokenAndSendsItAfterwards(t *testing.T) {
	c, f := signedIn(t)
	f.answers["GET /v1/positions/p1"] = `{"id":"p1","status":"open"}`
	if _, err := c.Position(context.Background(), "p1"); err != nil {
		t.Fatal(err)
	}
	if got := f.auth["GET /v1/positions/p1"]; got != "Bearer tok" {
		t.Errorf("authorization %q, want the token", got)
	}
	if f.bodies["POST /v1/auth/login"]["email"] != "op@localhost" {
		t.Errorf("login body %v", f.bodies["POST /v1/auth/login"])
	}
}

func TestSignInRefused(t *testing.T) {
	f, srv := newFakeAPI(t)
	f.status["POST /v1/auth/login"], f.errCode["POST /v1/auth/login"] = 401, "invalid_credentials"
	if err := NewHTTPAPI(srv.URL).SignIn(context.Background(), "a", "b"); err == nil {
		t.Error("a refused sign-in succeeded")
	}
}

func TestCreateSendsTheCredentialsTheSizeAndTheThresholds(t *testing.T) {
	c, f := signedIn(t)
	ctx := context.Background()
	for _, venue := range []string{"bybit", "okx"} {
		f.answers["POST /v1/account/credentials"] = `{"id":"cred-` + venue + `"}`
		if err := c.AddCredential(ctx, domain.ExchangeCredential{ExchangeID: venue, APIKey: "k", APISecret: "s"}); err != nil {
			t.Fatal(err)
		}
	}
	f.status["POST /v1/positions"] = 201
	f.answers["POST /v1/positions"] = `{"id":"p1","status":"pending"}`
	_, err := c.Create(ctx, OpenRequest{
		Symbol: "SOL/USDT:USDT", Long: "bybit", Short: "okx", Quantity: dec("3"), Leverage: 2,
		Target: dec("0.05"), StopLoss: dec("0.2"), MaxHold: 45 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	b := f.bodies["POST /v1/positions"]
	for k, want := range map[string]any{
		"symbol": "SOL/USDT:USDT", "long_exchange_id": "bybit", "short_exchange_id": "okx",
		"long_credential_id": "cred-bybit", "short_credential_id": "cred-okx",
		"size_type": "quantity", "requested_size": "3", "leverage": float64(2),
		"target_spread_pct": "0.05", "stop_loss_spread_pct": "0.2", "max_hold_duration": float64(45),
	} {
		if b[k] != want {
			t.Errorf("%s = %v, want %v", k, b[k], want)
		}
	}
	// A funding position carries no thresholds at all.
	if _, err := c.Create(ctx, OpenRequest{Symbol: "SOL/USDT:USDT", Long: "bybit", Short: "okx", Quantity: dec("1"), Leverage: 2}); err != nil {
		t.Fatal(err)
	}
	b = f.bodies["POST /v1/positions"]
	for _, k := range []string{"target_spread_pct", "stop_loss_spread_pct", "max_hold_duration"} {
		if _, ok := b[k]; ok {
			t.Errorf("a funding position was sent with %s", k)
		}
	}
}

func TestCreateWithoutAStoredCredentialSendsNothing(t *testing.T) {
	c, f := signedIn(t)
	if _, err := c.Create(context.Background(), OpenRequest{Symbol: "X", Long: "bybit", Short: "okx", Quantity: dec("1")}); err == nil {
		t.Error("an open without credentials was sent")
	}
	if len(f.requests) != 1 { // only the sign-in
		t.Errorf("requests %v", f.requests)
	}
}

func TestAnErrorOfTheAPIKeepsItsCodeAndStatus(t *testing.T) {
	c, f := signedIn(t)
	f.errCode["GET /v1/positions/p9"], f.status["GET /v1/positions/p9"] = "not_found", 404
	_, err := c.Position(context.Background(), "p9")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 404 || ae.Code != "not_found" {
		t.Errorf("got %v, want an APIError with the status and code", err)
	}
}

func TestHaltCloseActiveAndFundingRoutes(t *testing.T) {
	c, f := signedIn(t)
	ctx := context.Background()
	if err := c.Halt(ctx, "e2e"); err != nil {
		t.Fatal(err)
	}
	if f.bodies["POST /v1/order-guard/halt"]["reason"] != "e2e" {
		t.Errorf("halt body %v", f.bodies["POST /v1/order-guard/halt"])
	}
	f.status["POST /v1/positions/p1/close"] = 202
	if err := c.Close(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	f.answers["GET /v1/positions"] = `[{"id":"p1","status":"closing"}]`
	active, err := c.Active(ctx)
	if err != nil || len(active) != 1 {
		t.Fatalf("got %+v, %v", active, err)
	}
	if q := f.query["GET /v1/positions"]; !strings.Contains(q, "pending") || strings.Contains(q, "closed") || strings.Contains(q, "failed") {
		t.Errorf("query %q, want every status but closed and failed", q)
	}
	f.answers["GET /v1/positions/p1/funding"] = `[{"position_id":"p1","leg":"long","payment":"-0.1"}]`
	paid, err := c.Funding(ctx, "p1")
	if err != nil || len(paid) != 1 || !paid[0].Payment.Equal(dec("-0.1")) {
		t.Errorf("got %+v, %v", paid, err)
	}
	if c.Token() != "tok" {
		t.Errorf("token %q, want the one the sign-in gave", c.Token())
	}
}

func TestSnapshotJoinsMarketsTickersAndFunding(t *testing.T) {
	c, f := signedIn(t)
	for _, v := range []string{"bybit", "okx"} {
		f.answers["GET /v1/exchanges/"+v+"/markets"] = `[{"exchange_id":"` + v + `","symbol":"SOL/USDT:USDT"},{"exchange_id":"` + v + `","symbol":"ADA/USDT:USDT"}]`
		f.answers["GET /v1/exchanges/"+v+"/tickers"] = `[{"symbol":"SOL/USDT:USDT","bid":"8","ask":"8.1","usable":true}]`
		f.answers["GET /v1/exchanges/"+v+"/funding-rates"] = `[{"symbol":"SOL/USDT:USDT","rate":"0.0001","interval_hours":8}]`
	}
	snap, err := NewPublicData(c, nil).Snapshot(context.Background(), []string{"bybit", "okx"})
	if err != nil {
		t.Fatal(err)
	}
	v := snap.View("okx", "SOL/USDT:USDT")
	if v == nil || !v.Ticker.Usable || v.Funding == nil || v.Funding.IntervalHours != 8 {
		t.Fatalf("got %+v", v)
	}
	if ada := snap.View("okx", "ADA/USDT:USDT"); ada == nil || ada.Funding != nil || ada.Ticker.Usable {
		t.Errorf("a market without a ticker or a rate: %+v", ada)
	}
	if snap.View("okx", "NONE") != nil {
		t.Error("a view for a market the venue does not list")
	}
}

type oneBook struct{ calls int }

func (o *oneBook) FetchOrderBook(_ context.Context, symbol string, limit int) (base.OrderBook, error) {
	o.calls++
	return base.OrderBook{Symbol: symbol, Bids: []base.BookLevel{{Price: dec("1"), Amount: dec(string(rune('0' + limit%10)))}}}, nil
}

func TestBookUsesTheVenuesReader(t *testing.T) {
	c, _ := signedIn(t)
	reader := &oneBook{}
	d := NewPublicData(c, map[string]base.DepthReader{"bybit": reader})
	if _, err := d.Book(context.Background(), "bybit", "SOL/USDT:USDT"); err != nil || reader.calls != 1 {
		t.Errorf("got %v after %d calls", err, reader.calls)
	}
	if _, err := d.Book(context.Background(), "okx", "SOL/USDT:USDT"); err == nil {
		t.Error("a book was read from a venue with no reader")
	}
}
