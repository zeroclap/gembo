package e2eprivate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
		c.UseCredential(venue, "cred-"+venue)
	}
	f.status["POST /v1/positions"] = 201
	f.answers["POST /v1/positions"] = `{"id":"p1","status":"pending"}`
	_, err := c.Create(ctx, OpenRequest{
		Symbol: "SOL/USDT:USDT", Long: "bybit", Short: "okx", Quantity: dec("3"), Leverage: 2,
		Target: dec("0.05"), StopLoss: dec("0.2"), MaxHold: 45 * time.Second, MaxImpact: dec("0.5"),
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
		"max_impact_pct": "0.5",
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
	for _, k := range []string{"target_spread_pct", "stop_loss_spread_pct", "max_hold_duration", "max_impact_pct"} {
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

func TestHaltCloseAndActiveRoutes(t *testing.T) {
	c, f := signedIn(t)
	ctx := context.Background()
	if err := c.Halt(ctx, "e2e"); err == nil {
		t.Error("a halt with no admin API was taken as done")
	}
	admin, adminSrv := newFakeAPI(t)
	admin.answers["POST /v1/auth/login"] = `{"token":"staff-tok"}`
	c.UseAdminAPI(adminSrv.URL)
	if err := c.SignIn(ctx, "op@localhost", "pw"); err != nil {
		t.Fatal(err)
	}
	if err := c.Halt(ctx, "e2e"); err != nil {
		t.Fatal(err)
	}
	if admin.bodies["POST /v1/order-guard/halt"]["note"] != "e2e" || admin.auth["POST /v1/order-guard/halt"] != "Bearer staff-tok" {
		t.Errorf("halt body %v as %q", admin.bodies["POST /v1/order-guard/halt"], admin.auth["POST /v1/order-guard/halt"])
	}
	if slices.Contains(f.requests, "POST /v1/order-guard/halt") {
		t.Error("the halt was sent to the private API")
	}
	if err := c.CancelDeal(ctx, "d1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.requests, "POST /v1/deals/d1/cancel") {
		t.Errorf("no cancel was asked: %v", f.requests)
	}
	if err := c.CancelRules(ctx, "w1"); err != nil {
		t.Fatal(err)
	}
	if q := f.query["DELETE /v1/work-orders/w1"]; q != "side=all" {
		t.Errorf("cancelling rules asked %q, want side=all", q)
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
}

func TestSnapshotJoinsMarketsTickersAndFunding(t *testing.T) {
	g := NewGemboCLI("gembo", "http://127.0.0.1:1", "/gembo-config", WithGemboExec(
		func(_ context.Context, _ string, _, args []string, _ string) (GemboResult, error) {
			command, venue := args[len(args)-2], args[len(args)-1]
			out := map[string]string{
				"markets":       `[{"exchange_id":"` + venue + `","symbol":"SOL/USDT:USDT"},{"exchange_id":"` + venue + `","symbol":"ADA/USDT:USDT"}]`,
				"tickers":       `[{"symbol":"SOL/USDT:USDT","bid":"8","ask":"8.1","usable":true}]`,
				"funding-rates": `[{"symbol":"SOL/USDT:USDT","rate":"0.0001","interval_hours":8}]`,
			}[command]
			return GemboResult{Stdout: []byte(out)}, nil
		}))
	snap, err := NewPublicData(g, nil).Snapshot(context.Background(), []string{"bybit", "okx"})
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
	reader := &oneBook{}
	d := NewPublicData(nil, map[string]base.DepthReader{"bybit": reader})
	if _, err := d.Book(context.Background(), "bybit", "SOL/USDT:USDT"); err != nil || reader.calls != 1 {
		t.Errorf("got %v after %d calls", err, reader.calls)
	}
	if _, err := d.Book(context.Background(), "okx", "SOL/USDT:USDT"); err == nil {
		t.Error("a book was read from a venue with no reader")
	}
}
