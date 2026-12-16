package api

// These tests are for issue #216: POST /v1/deals with enter "when" arms a deal.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// armHandler is a handler with two venues that list the pair, the opportunities
// of both strategies, and a signaler that records what position-manager is told.
func armHandler(t *testing.T) (*Handler, *mockPositionStore, *mockStore, *fakeSignaler) {
	t.Helper()
	ps := newMockPositionStore()
	st := newSizedStore(sizedBTC, "60000", bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
	spreadBooks(st, 0)
	st.arbitrages = []domain.Arbitrage{
		contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second),
		contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second),
	}
	h := newTestHandler(ps, st)
	h.store = &offerStore{marketDataStore: &marketDataStore{mockStore: st}, failing: map[domain.ArbitrageType]bool{}}
	signals := &fakeSignaler{listeners: 1}
	h.signals = signals
	return h, ps, st, signals
}

// armBody is a request that arms a funding deal, with what edit changes of it;
// a nil value removes a field.
func armBody(t *testing.T, edit map[string]any) string {
	t.Helper()
	body := map[string]any{
		"enter":            domain.EnterWhen,
		"symbol":           sizedBTC,
		"long_exchange_id": "bybit", "long_credential_id": "cred-long",
		"short_exchange_id": "okx", "short_credential_id": "cred-short",
		"size_type": "quantity", "requested_size": "0.01",
		"min_net_apr": "20", "max_impact_pct": "0.5",
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	for k, v := range edit {
		if v == nil {
			delete(body, k)
		} else {
			body[k] = v
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func arm(h *Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest("POST", "/v1/deals", strings.NewReader(body)))
	return rec
}

func armed(t *testing.T, rec *httptest.ResponseRecorder) domain.Deal {
	t.Helper()
	var out struct {
		Data domain.Deal `json:"data"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	return out.Data
}

// An armed deal holds what it waits for, has no position, and nothing is asked
// of position-manager: it reads the deal itself.
func TestArmingStoresADealThatWaits(t *testing.T) {
	h, ps, _, signals := armHandler(t)
	expires := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)

	d := armed(t, arm(h, armBody(t, map[string]any{
		"expires_at": expires.Format(time.RFC3339), "min_top_usd": "5000", "max_offer_age_ms": 4000,
	})))

	if d.State != domain.DealStateArmed || d.ExpiresAt == nil || !d.ExpiresAt.Equal(expires) || d.PositionID != "" ||
		d.Origin != domain.DealOriginOperator || d.CreatedBy.Kind != domain.ActorOperator {
		t.Errorf("deal %+v", d)
	}
	var (
		bounds  domain.DealBounds
		request domain.DealRequest
	)
	if err := json.Unmarshal(d.Bounds, &bounds); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(d.Request, &request); err != nil {
		t.Fatal(err)
	}
	if bounds.MinNetAPR == nil || bounds.MinNetAPR.String() != "20" || bounds.MinNetSpread != nil ||
		bounds.MinTopUSD == nil || bounds.MinTopUSD.String() != "5000" || bounds.MaxOfferAgeMs != 4000 {
		t.Errorf("bounds %s", d.Bounds)
	}
	if request.LongCredentialID != "cred-long" || request.ShortExchangeID != "okx" || !request.MaxImpactPct.Equal(decimal.RequireFromString("0.5")) {
		t.Errorf("request %s", d.Request)
	}
	// The offer as it is now is below what is waited for, and is recorded.
	if d.OfferAtCreate.Arbitrage == nil || d.OfferShown != nil {
		t.Errorf("offer %+v", d.OfferAtCreate)
	}
	if len(ps.positions) != 0 || len(signals.published) != 0 {
		t.Errorf("%d positions, signals %v", len(ps.positions), signals.published)
	}
	wantKinds(t, ps, domain.EventArmed)
	var event domain.ArmedEvent
	if err := json.Unmarshal(ps.events[0].Payload, &event); err != nil {
		t.Fatal(err)
	}
	if !event.ExpiresAt.Equal(expires) || event.MaxImpactPct.String() != "0.5" || event.OfferVersion != d.OfferAtCreate.Version {
		t.Errorf("armed event %+v", event)
	}
}

// A pair nobody lists now can be waited for, and a spread deal whose target is
// met now is not refused: position-manager judges both when it enters.
func TestArmingJudgesNoMarketButTheSize(t *testing.T) {
	h, _, st, _ := armHandler(t)
	st.arbitrages = nil
	if d := armed(t, arm(h, armBody(t, nil))); d.OfferAtCreate.Absent != domain.OfferGone {
		t.Errorf("offer %+v", d.OfferAtCreate)
	}

	h, _, _, _ = armHandler(t)
	d := armed(t, arm(h, armBody(t, map[string]any{
		"min_net_apr": nil, "min_net_spread": "1", "target_spread_pct": "1000",
	})))
	if d.Strategy != domain.ArbitrageTypeSpread || !strings.Contains(string(d.Bounds), `"min_net_spread":"1"`) {
		t.Errorf("deal %+v, bounds %s", d, d.Bounds)
	}
}

func TestArmingRefuses(t *testing.T) {
	later := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }
	for name, tt := range map[string]struct {
		edit   map[string]any
		status int
		code   string
	}{
		"no expiry":           {map[string]any{"expires_at": nil}, 400, "invalid_expires_at"},
		"an expiry no time":   {map[string]any{"expires_at": "tomorrow"}, 400, "invalid_expires_at"},
		"a past expiry":       {map[string]any{"expires_at": later(-time.Minute)}, 400, "invalid_expires_at"},
		"past the cap":        {map[string]any{"expires_at": later(maxArmedFor + time.Minute)}, 400, "invalid_expires_at"},
		"no minimum edge":     {map[string]any{"min_net_apr": nil}, 400, "invalid_min_edge"},
		"no spread edge":      {map[string]any{"min_net_apr": nil, "target_spread_pct": "0.1"}, 400, "invalid_min_edge"},
		"the other edge":      {map[string]any{"min_net_spread": "1"}, 400, "invalid_min_edge"},
		"no max impact":       {map[string]any{"max_impact_pct": nil}, 400, "invalid_max_impact"},
		"an offer":            {map[string]any{"offer": map[string]any{"key": "k", "version": "v"}}, 400, "invalid_offer"},
		"a top of nothing":    {map[string]any{"min_top_usd": "0"}, 400, "invalid_min_top_usd"},
		"an unknown cred":     {map[string]any{"long_credential_id": "nope"}, 400, "invalid_credential"},
		"a size too small":    {map[string]any{"requested_size": "0.00000001"}, 400, "order_size_rejected"},
		"an unlisted market":  {map[string]any{"symbol": "XYZ/USDT:USDT"}, 400, "market_data_unavailable"},
		"an unknown entering": {map[string]any{"enter": "later"}, 400, "invalid_enter"},
		"an expiry of now":    {map[string]any{"enter": "now"}, 400, "invalid_expires_at"},
		"a top of now":        {map[string]any{"enter": "now", "expires_at": nil, "min_top_usd": "1"}, 400, "invalid_min_top_usd"},
	} {
		t.Run(name, func(t *testing.T) {
			h, ps, _, signals := armHandler(t)
			rec := arm(h, armBody(t, tt.edit))
			if e := refusal(t, rec); rec.Code != tt.status || e.Code != tt.code {
				t.Errorf("status %d %+v, want %d %s", rec.Code, e, tt.status, tt.code)
			}
			// Nothing is kept of a refusal to arm.
			if len(ps.deals) != 0 || len(ps.events) != 0 || len(ps.positions) != 0 || len(signals.published) != 0 {
				t.Errorf("%d deals, %d events, %d positions", len(ps.deals), len(ps.events), len(ps.positions))
			}
		})
	}
}

func TestOnlySoManyDealsAreArmed(t *testing.T) {
	h, ps, _, _ := armHandler(t)
	for range maxArmedDealsPerUser {
		armed(t, arm(h, armBody(t, nil)))
	}
	rec := arm(h, armBody(t, nil))
	if rec.Code != http.StatusConflict || refusal(t, rec).Code != codeTooManyArmed {
		t.Errorf("status %d: %s", rec.Code, rec.Body)
	}
	if len(ps.deals) != maxArmedDealsPerUser {
		t.Errorf("%d deals", len(ps.deals))
	}
}

// An armed deal is read as one that has not entered, and is cancelled.
func TestAnArmedDealIsShownAndCancelled(t *testing.T) {
	h, _, _, _ := armHandler(t)
	d := armed(t, arm(h, armBody(t, map[string]any{"min_top_usd": "5000"})))

	rec := callDeal(h, "GET", "/v1/deals/"+d.ID)
	var shown struct {
		Data domain.DealTrace `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &shown) != nil {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	trace := shown.Data
	if trace.Deal.State != domain.DealStateArmed || trace.Deal.ExpiresAt == nil || trace.Offer.Bounds == nil ||
		trace.Offer.Bounds.MinTopUSD == nil || trace.Result.NoEdge == nil || trace.Result.NoEdge.Reason != domain.NoEdgeNotClosed {
		t.Errorf("trace %+v", trace)
	}

	rec = callDeal(h, "GET", "/v1/deals?state=armed")
	var listed struct {
		Data []domain.DealSummary `json:"data"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &listed) != nil {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}

	if rec := cancelDeal(h, d.ID); rec.Code != http.StatusOK {
		t.Fatalf("cancel: status %d: %s", rec.Code, rec.Body)
	}
}
