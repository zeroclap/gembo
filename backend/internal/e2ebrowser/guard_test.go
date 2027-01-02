package e2ebrowser

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/store"
)

type noDenylist struct{}

func (noDenylist) Revoke(context.Context, string, time.Time) error { return nil }

func (noDenylist) RevokeUser(context.Context, string, time.Time, time.Duration) error { return nil }

func (noDenylist) Lookup(context.Context, string, string) (store.TokenStatus, error) {
	return store.TokenStatus{}, nil
}

// noPrices is a price source with nothing in it.
type noPrices struct{}

func (noPrices) GetTicker(context.Context, string, string) (*domain.Ticker, error) { return nil, nil }

// noMarket is market data with nothing in it.
type noMarket struct{}

func (noMarket) FlushAll(context.Context) (int64, error) { return 0, nil }

// send asks the control listener and gives the status back.
func send(t *testing.T, method, url, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode
}

// A test switches the browser order switch on, and a reset puts it off again;
// the admin API beside it asks for staff (issue #396).
func TestControlSwitchesBrowserTradingAndServesTheAdminAPI(t *testing.T) {
	answer := func(status int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	}
	trading := &switchable{off: answer(http.StatusForbidden), onTrade: answer(http.StatusOK)}
	served := make(chan error, 1)
	c, err := startControl("", NewUsers(), e2eprivate.NewGuardRecords("operator"), noPrices{},
		noMarket{}, noDenylist{},
		strings.Repeat("s", 40), trading, served)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.stop(context.Background()) })

	status := func() int {
		rec := httptest.NewRecorder()
		trading.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/trading/pause", nil))
		return rec.Code
	}
	if got := status(); got != http.StatusForbidden {
		t.Errorf("to begin with %d, want the handler with the switch off", got)
	}
	if got := send(t, "PUT", c.url+"/harness/browser-trading", `{"on":true}`); got != http.StatusNoContent {
		t.Fatalf("switching on: %d", got)
	}
	if got := status(); got != http.StatusOK {
		t.Errorf("switched on %d, want the handler with the switch on", got)
	}
	if got := send(t, "POST", c.url+"/harness/reset", ""); got != http.StatusNoContent {
		t.Fatalf("reset: %d", got)
	}
	if got := status(); got != http.StatusForbidden {
		t.Errorf("after a reset %d, want the switch off", got)
	}
	if got := send(t, "POST", c.url+"/v1/order-guard/halt", ""); got != http.StatusUnauthorized {
		t.Errorf("a halt with no staff token: %d, want 401", got)
	}
}
