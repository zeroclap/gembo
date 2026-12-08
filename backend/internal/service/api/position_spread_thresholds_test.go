package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// The books of issue #61, scaled to a BTC price: the spread is 0.30% at the
// prices for opening (long ask, short bid) and 0.50% at those for closing.
func spreadBooks(st *mockStore, longAge time.Duration) {
	for venue, q := range map[string]struct {
		bid, ask string
		age      time.Duration
	}{
		"bybit": {"59940", "60000", longAge},
		"okx":   {"60180", "60240", 0},
	} {
		key := marketKey(venue, sizedBTC)
		tk := st.tickers[key]
		tk.Bid, tk.Ask, tk.SourceTime = dec(q.bid), dec(q.ask), time.Now().Add(-q.age)
		st.tickers[key] = tk
	}
}

func postSpreadPosition(t *testing.T, target, stopLoss string, arrange func(*mockStore)) (*httptest.ResponseRecorder, *mockPositionStore) {
	t.Helper()
	ps := newMockPositionStore()
	st := newSizedStore(sizedBTC, "60000",
		bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
	arrange(st)
	body := `{"symbol":"` + sizedBTC + `",
		"long_exchange_id":"bybit","long_credential_id":"cred-long",
		"short_exchange_id":"okx","short_credential_id":"cred-short",
		"size_type":"quantity","requested_size":"0.01",
		"target_spread_pct":"` + target + `","stop_loss_spread_pct":"` + stopLoss + `"}`
	rec := httptest.NewRecorder()
	newTestHandler(ps, st).ServeHTTP(rec, newAuthRequest("POST", "/v1/positions", strings.NewReader(body)))
	return rec, ps
}

func TestCreatePosition_SpreadThresholds(t *testing.T) {
	fresh := func(st *mockStore) { spreadBooks(st, 0) }
	tests := []struct {
		name             string
		target, stopLoss string
		arrange          func(*mockStore)
		code             string // "" = created
		says             string
	}{
		{name: "neither met", target: "0.10", stopLoss: "1.00", arrange: fresh},
		// Above the 0.30% an opportunity shows, but under what closing gets.
		{name: "stop-loss met at exit prices", target: "0.10", stopLoss: "0.45", arrange: fresh,
			code: "spread_threshold_met", says: "stop_loss_spread_pct 0.45"},
		{name: "target already met", target: "0.60", stopLoss: "1.00", arrange: fresh,
			code: "spread_threshold_met", says: "target_spread_pct 0.6"},
		{name: "stale leg", target: "0.10", stopLoss: "1.00",
			arrange: func(st *mockStore) { spreadBooks(st, domain.DefaultMaxTickerAge+time.Second) },
			code:    "spread_quotes_unusable", says: "long leg: quote is stale"},
		{name: "no book", target: "0.10", stopLoss: "1.00", arrange: func(*mockStore) {},
			code: "spread_quotes_unusable", says: "long leg"},
		{name: "no thresholds need no book", target: "0", stopLoss: "0", arrange: func(*mockStore) {}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec, ps := postSpreadPosition(t, tc.target, tc.stopLoss, tc.arrange)

			if tc.code == "" {
				if rec.Code != http.StatusCreated || len(ps.positions) != 1 {
					t.Fatalf("status %d, %d positions: %s", rec.Code, len(ps.positions), rec.Body.String())
				}
				return
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
			}
			resp := decodeResponse(t, rec)
			if resp.Error == nil || resp.Error.Code != tc.code || !strings.Contains(resp.Error.Message, tc.says) {
				t.Errorf("error %+v, want %s saying %q", resp.Error, tc.code, tc.says)
			}
			if len(ps.positions) != 0 {
				t.Errorf("%d positions stored after a refusal", len(ps.positions))
			}
		})
	}
}
