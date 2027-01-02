package api

// The public API (internal/service/publicapi, issue #393) serves the market
// routes of this one: the same handlers, mounted twice. This checks that what is
// mounted there is mounted here, and answers alike, so that a client written for
// one reads the other.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/service/publicapi"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
	"github.com/zeroclap/gembo/internal/store/redismarket"
)

func TestThePublicAPIServesTheMarketRoutesAsThisOneDoes(t *testing.T) {
	rc := skipWithoutRedis(t)
	t.Cleanup(func() { _ = rc.Close() })
	ctx := context.Background()
	st := redistore.New(rc)

	const symbol = "BTC/USDT:USDT"
	now := time.Now().UTC()
	quote := domain.QuoteTimes{SourceTime: now, ReceivedAt: now}
	d := decimal.RequireFromString
	leg := func(id string) domain.ArbitrageLeg {
		return domain.ArbitrageLeg{ExchangeID: id, Rate8h: d("0.0001"), IntervalHours: 8, Bid: d("100"), Ask: d("101"), Quote: quote}
	}
	row := domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding, Symbol: symbol, ExchangeA: "bybit", ExchangeB: "okx", UpdatedAt: now,
		Funding: &domain.FundingArbitrage{Long: leg("bybit"), Short: leg("okx"), NetRate8h: d("0.0002"), APR: d("21.9")},
	}
	if err := row.Identify(); err != nil {
		t.Fatal(err)
	}
	if err := st.SetArbitrage(ctx, row); err != nil {
		t.Fatal(err)
	}
	reg := base.NewRegistry()
	for _, id := range []string{"bybit", "okx"} {
		reg.Register(&mockExchange{id: id})
		for _, err := range []error{
			st.SetMarket(ctx, domain.Market{ExchangeID: id, Symbol: symbol}),
			st.SetTicker(ctx, domain.Ticker{ExchangeID: id, Symbol: symbol, Price: d("100.5"), Bid: d("100"), Ask: d("101")}),
			st.SetFundingRate(ctx, domain.FundingRate{ExchangeID: id, Symbol: symbol, Rate: d("0.0001"), IntervalHours: 8}),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	private := NewHandler(reg, st, WithJWTSecret(testJWTSecret), WithTokenDenylist(newFakeDenylist()), WithFundingHistory(st))
	public, err := publicapi.New(redismarket.New(rc), publicapi.WithVenues("bybit", "okx"), publicapi.WithUpdates(rc))
	if err != nil {
		t.Fatal(err)
	}

	mine := map[string]bool{}
	for _, r := range private.routes() {
		mine[r.pattern] = true
	}
	for _, pattern := range public.Routes() {
		// The feed's route here takes any method.
		if !mine[pattern] && !mine[strings.TrimPrefix(pattern, "GET ")] {
			t.Errorf("public-api serves %s, which this API does not", pattern)
		}
	}

	read := func(h http.Handler, r *http.Request) (int, string, string) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var reply struct {
			Data json.RawMessage `json:"data"`
			Next string          `json:"next"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatalf("%s: %v: %s", r.URL, err, w.Body)
		}
		return w.Code, sameOrder(t, reply.Data), reply.Next
	}
	encoded := "BTC%2FUSDT:USDT"
	for _, target := range []string{
		"/v1/exchanges", "/v1/tickers",
		"/v1/exchanges/bybit/markets", "/v1/exchanges/bybit/markets/" + encoded,
		"/v1/exchanges/okx/tickers", "/v1/exchanges/okx/tickers/" + encoded,
		"/v1/exchanges/okx/funding-rates", "/v1/exchanges/okx/funding-rates/" + encoded,
		"/v1/exchanges/gate/markets",
		"/v1/arbitrage/funding", "/v1/arbitrage/funding?limit=10", "/v1/arbitrage/funding?symbol=" + encoded,
		"/v1/arbitrage/spread", "/v1/arbitrage/funding?limit=0",
	} {
		code, data, next := read(private, newAuthRequest(http.MethodGet, target, nil))
		publicCode, publicData, publicNext := read(public, httptest.NewRequest(http.MethodGet, target, nil))
		if code != publicCode || data != publicData || next != publicNext {
			t.Errorf("%s differs:\nprivate %d %q %s\npublic  %d %q %s", target, code, next, data, publicCode, publicNext, publicData)
		}
	}
}

// sameOrder is data with every list in a fixed order, since this API names the
// venues in the order its registry happens to give, and without what depends on
// the moment it was served.
func sameOrder(t *testing.T, data json.RawMessage) string {
	t.Helper()
	if len(data) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	marshal := func(v any) string {
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	var fix func(any)
	fix = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			delete(v, "timing")
			for _, inner := range v {
				fix(inner)
			}
		case []any:
			for _, inner := range v {
				fix(inner)
			}
			slices.SortFunc(v, func(a, b any) int { return strings.Compare(marshal(a), marshal(b)) })
		}
	}
	fix(v)
	return marshal(v)
}
