package api

// A refused POST /v1/deals is kept as a failed deal with no position (issue
// #215); POST /v1/positions keeps nothing it refuses.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/marketapi/books"
)

// keptDeals are the deals of ps.
func keptDeals(ps *mockPositionStore) []domain.Deal {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	out := []domain.Deal{}
	for _, d := range ps.deals {
		out = append(out, *d)
	}
	return out
}

func TestEveryRefusalOfADealIsKept(t *testing.T) {
	failingReads := func(_ *Handler, _ *mockStore, os *offerStore) { os.failing[domain.ArbitrageTypeFunding] = true }
	for name, tc := range map[string]struct {
		openCase
		rule domain.NotSentRule
		// absent is why the deal holds no offer, "" when it holds one.
		absent domain.OfferAbsence
	}{
		"a size below the limits": {
			openCase: openCase{more: map[string]any{"requested_size": "0.00000001"}, status: 400, code: "order_size_rejected"},
			rule:     domain.RuleOrderLimits,
		},
		"a market nobody lists": {
			openCase: openCase{more: map[string]any{"symbol": "XYZ/USDT:USDT"}, status: 400, code: codeMarketDataUnavailable},
			rule:     domain.RuleOrderLimits, absent: domain.OfferGone,
		},
		"a book over the max impact": {
			openCase: openCase{more: map[string]any{"max_impact_pct": "0.001"}, status: 400, code: codeDepthLimit},
			rule:     domain.RuleDepth,
		},
		"a book that cannot be read": {
			openCase: openCase{more: map[string]any{"max_impact_pct": "1"}, status: 400, code: codeDepthUnavailable,
				arrange: func(h *Handler, _ *mockStore, _ *offerStore) {
					WithDepthReaders(map[string]base.DepthReader{})(h)
				}},
			rule: domain.RuleDepth,
		},
		"a target already met": {
			openCase: openCase{spread: true, more: map[string]any{"target_spread_pct": "5"}, status: 400, code: "spread_threshold_met"},
			rule:     domain.RuleSpreadThreshold,
		},
		"quotes a threshold cannot use": {
			openCase: openCase{spread: true, status: 400, code: "spread_quotes_unusable",
				arrange: func(_ *Handler, st *mockStore, _ *offerStore) { spreadBooks(st, time.Hour) }},
			rule: domain.RuleSpreadThreshold,
		},
		"an edge below the minimum": {
			openCase: openCase{more: map[string]any{"min_net_apr": "1000"}, status: 409, code: domain.CodeEdgeBelowMinimum},
			rule:     domain.RuleOffer,
		},
		"an offer that is gone": {
			openCase: openCase{more: map[string]any{"min_net_apr": "1"}, status: 409, code: domain.CodeOfferGone,
				arrange: func(_ *Handler, st *mockStore, _ *offerStore) { st.arbitrages = nil }},
			rule: domain.RuleOffer, absent: domain.OfferGone,
		},
		"quotes older than allowed": {
			openCase: openCase{more: map[string]any{"max_offer_age_ms": 1}, status: 409, code: domain.CodeOfferStale},
			rule:     domain.RuleOffer,
		},
		"an offer that cannot be read": {
			openCase: openCase{more: map[string]any{"min_net_apr": "1"}, status: 503, code: domain.CodeOfferUnavailable, arrange: failingReads},
			rule:     domain.RuleOffer, absent: domain.OfferLookupFailed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, positions := openOn(t, tc.openCase, "/v1/positions")
			if kept := keptDeals(positions); len(kept) != 0 || len(positions.kinds()) != 0 {
				t.Fatalf("POST /v1/positions kept %+v", kept)
			}

			rec, ps := openOn(t, tc.openCase, "/v1/deals")

			said := decodeResponse(t, rec).Error
			if rec.Code != tc.status || said == nil || said.Code != tc.code {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			kept := keptDeals(ps)
			if len(kept) != 1 || storedPositions(ps) != 0 {
				t.Fatalf("%d deals and %d positions: %+v", len(kept), storedPositions(ps), kept)
			}
			d := kept[0]
			strategy := domain.ArbitrageTypeFunding
			if tc.spread {
				strategy = domain.ArbitrageTypeSpread
			}
			if d.State != domain.DealStateFailed || d.EndReason != domain.DealEndRefused || d.EndedAt == nil ||
				d.PositionID != "" || d.Origin != domain.DealOriginOperator || d.Strategy != strategy ||
				d.CreatedBy.Kind != domain.ActorOperator || d.CreatedBy.TokenID == "" {
				t.Errorf("deal %+v", d)
			}
			var request domain.DealRequest
			if err := json.Unmarshal(d.Request, &request); err != nil || request.Symbol == "" ||
				request.LongCredentialID != "cred-long" || d.OpportunityKey !=
				domain.OpportunityKey(strategy, request.Symbol, "bybit", "okx") {
				t.Errorf("request %s of %s, %v", d.Request, d.OpportunityKey, err)
			}
			offer := d.OfferAtCreate
			if offer.Absent != tc.absent || (offer.Arbitrage == nil) != (tc.absent != "") ||
				(offer.Version == "") != (tc.absent != "") || offer.Key != d.OpportunityKey || offer.ReadAt.IsZero() {
				t.Errorf("offer %+v, want absent %q", offer, tc.absent)
			}
			wantKinds(t, ps, domain.EventNotSent)
			e := ps.events[0]
			if e.DealID != d.ID || e.PositionID != "" || e.UserID != d.UserID || e.Actor.Kind != domain.ActorOperator {
				t.Errorf("event %+v", e)
			}
			stopped := payloadOf[domain.NotSentEvent](t, ps, 0)
			if stopped.What != "open" || stopped.Rule != tc.rule || stopped.Code != tc.code || stopped.Detail != said.Message {
				t.Errorf("not_sent %+v, the reply said %q", stopped, said.Message)
			}

			trace := callDeal(dealReader(ps), "GET", "/v1/deals/"+d.ID)
			for _, want := range []string{`"reason":"refused"`, "the open was refused, so it never had a position"} {
				if trace.Code != http.StatusOK || !strings.Contains(trace.Body.String(), want) {
					t.Errorf("status %d, no %q in %s", trace.Code, want, trace.Body)
				}
			}
		})
	}
}

// dealReader reads the deals of ps.
func dealReader(ps *mockPositionStore) *Handler { return newTestHandler(ps, &mockStore{}) }

func TestARefusedDealKeepsWhatWasShownAndRequired(t *testing.T) {
	shown := contractFundingOpp(sizedBTC, "bybit", "okx", "60", "59", "0.0311", 4*time.Second)
	rec, ps := openOn(t, openCase{more: merge(echo(shown), map[string]any{"min_net_apr": "20"})}, "/v1/deals")

	kept := keptDeals(ps)
	if rec.Code != http.StatusConflict || len(kept) != 1 {
		t.Fatalf("status %d, %d kept: %s", rec.Code, len(kept), rec.Body)
	}
	d := kept[0]
	if d.OfferShown == nil || d.OfferShown.Version != shown.Version || d.OfferDrift == nil ||
		!d.OfferDrift.NetAPRDelta.Valid || !d.OfferDrift.NetAPRDelta.Decimal.Equal(dec("-48.26")) {
		t.Errorf("shown %+v, drift %+v", d.OfferShown, d.OfferDrift)
	}
	if !strings.Contains(string(d.Bounds), `"min_net_apr":"20"`) {
		t.Errorf("bounds %s", d.Bounds)
	}
}

// A request that is wrong in itself, or that was not a refusal of the trade,
// keeps nothing.
func TestOnlyARefusalOfTheTradeIsKept(t *testing.T) {
	for name, c := range map[string]openCase{
		"no size":                       {more: map[string]any{"requested_size": "0"}},
		"an unknown credential":         {more: map[string]any{"long_credential_id": "nope"}},
		"a bound of the other strategy": {more: map[string]any{"min_net_spread": "1"}},
		"an echo of another pair":       {more: echo(contractFundingOpp(sizedBTC, "okx", "bybit", "1", "1", "0.01", time.Second))},
		"a target that is not a number": {more: map[string]any{"target_spread_pct": "x"}},
		"a request too large to keep":   {more: map[string]any{"symbol": strings.Repeat("X", maxRefusedRequestBytes)}},
		"over the book read budget": {more: map[string]any{"max_impact_pct": "1"},
			arrange: func(h *Handler, _ *mockStore, _ *offerStore) {
				for range books.Burst("okx") {
					h.bookLimit.Take("okx")
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			rec, ps := openOn(t, c, "/v1/deals")
			if rec.Code < 400 || len(keptDeals(ps)) != 0 {
				t.Errorf("status %d, kept %+v: %s", rec.Code, keptDeals(ps), rec.Body)
			}
		})
	}
	// position-manager not listening takes the created position back, which ends
	// its deal as cancelled: no refused one is added.
	rec, ps := openOn(t, openCase{arrange: func(h *Handler, _ *mockStore, _ *offerStore) { h.signals = &fakeSignaler{} }}, "/v1/deals")
	if kept := keptDeals(ps); rec.Code != http.StatusServiceUnavailable || len(kept) != 1 || kept[0].EndReason == domain.DealEndRefused {
		t.Errorf("status %d, kept %+v", rec.Code, kept)
	}
}

// refusing is a handler that refuses any open below a minimum of 1000 % net APR
// or a size of 0.00000001, and asks it for one.
func refusing(t *testing.T) (ask func(more string) *httptest.ResponseRecorder, ps *mockPositionStore, st *mockStore) {
	t.Helper()
	ps = newMockPositionStore()
	st = newSizedStore(sizedBTC, "60000", bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
	st.arbitrages = []domain.Arbitrage{contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second)}
	handler := newTestHandler(ps, st)
	handler.store = &offerStore{marketDataStore: &marketDataStore{mockStore: st}, failing: map[domain.ArbitrageType]bool{}}
	ask = func(more string) *httptest.ResponseRecorder {
		t.Helper()
		return post(t, handler, "/v1/deals", `{"enter":"now","symbol":"BTC/USDT:USDT","long_exchange_id":"bybit",`+
			`"long_credential_id":"cred-long","short_exchange_id":"okx","short_credential_id":"cred-short",`+
			`"size_type":"quantity",`+more+`}`)
	}
	return ask, ps, st
}

func TestTheSameRefusalIsKeptOnce(t *testing.T) {
	ask, ps, st := refusing(t)
	const edge = `"requested_size":"0.01","min_net_apr":"1000"`
	want := func(deals int, after string) {
		t.Helper()
		if kept := keptDeals(ps); len(kept) != deals {
			t.Fatalf("%d deals after %s, want %d", len(kept), after, deals)
		}
	}

	ask(edge)
	ask(edge)
	want(1, "the same request twice")
	// The offer moving, and the size written another way, change nothing.
	st.arbitrages = []domain.Arbitrage{contractFundingOpp(sizedBTC, "bybit", "okx", "20.95", "20.74", "0.0311", time.Second)}
	ask(`"requested_size":"0.0100","min_net_apr":"1000.0"`)
	want(1, "a new offer")
	ask(`"requested_size":"0.02","min_net_apr":"1000"`)
	want(2, "another size")
	ask(`"requested_size":"0.01","min_net_apr":"999"`)
	want(3, "another minimum")
	ask(`"requested_size":"0.00000001","min_net_apr":"1000"`)
	want(4, "another check")
	st.arbitrages = nil
	ask(edge)
	want(5, "another code for the same request")
}

func TestARefusalOverTheDaysCapIsOnlyAnswered(t *testing.T) {
	ask, ps, _ := refusing(t)
	for i := range maxRefusedDealsPerDay + 5 {
		rec := ask(fmt.Sprintf(`"requested_size":"%d","min_net_apr":"1000"`, i+1))
		if rec.Code != http.StatusConflict || refusal(t, rec).Code != domain.CodeEdgeBelowMinimum {
			t.Fatalf("request %d: status %d: %s", i, rec.Code, rec.Body)
		}
	}
	if kept := keptDeals(ps); len(kept) != maxRefusedDealsPerDay {
		t.Errorf("%d deals, want %d", len(kept), maxRefusedDealsPerDay)
	}
}

func TestARefusalThatCannotBeKeptIsStillAnswered(t *testing.T) {
	ask, ps, _ := refusing(t)
	ps.refusedErr = errors.New("database is down")

	rec := ask(`"requested_size":"0.01","min_net_apr":"1000"`)

	if rec.Code != http.StatusConflict || refusal(t, rec).Code != domain.CodeEdgeBelowMinimum || len(keptDeals(ps)) != 0 {
		t.Errorf("status %d: %s", rec.Code, rec.Body)
	}
}

// The list and the report name a refused deal of either kind, and put neither in
// a P&L figure.
func TestRefusedDealsAreListedAndAreInNoPnLFigure(t *testing.T) {
	ask, ps, _ := refusing(t)
	ask(`"requested_size":"0.01","min_net_apr":"1000"`)
	// One position-manager did not send, as the store leaves it.
	p := createdPosition(t, ask(`"requested_size":"0.01"`))
	ps.mu.Lock()
	ps.positions[p.ID].Status, ps.positions[p.ID].ErrorMessage = domain.PositionStatusFailed, "open not sent: kill switch"
	d := ps.deals[p.DealID]
	d.State, d.EndReason = domain.DealStateFailed, domain.DealEndRefused
	payload := json.RawMessage(`{"what":"open","rule":"order_guard","detail":"kill switch"}`)
	ps.record([]domain.DealEvent{{UserID: d.UserID, PositionID: p.ID, Kind: domain.EventNotSent,
		Actor: domain.Actor{Kind: domain.ActorPositionManager}, Payload: payload}})
	ps.pnls[p.ID] = domain.PositionPnL{PositionID: p.ID, Status: domain.PositionStatusFailed, Currency: "USDT", Complete: true}
	ps.mu.Unlock()

	var list struct {
		Data []domain.DealSummary `json:"data"`
	}
	rec := callDeal(dealReader(ps), "GET", "/v1/deals?state=failed")
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Data) != 2 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	details := []string{}
	for _, s := range list.Data {
		if s.EndReason != domain.DealEndRefused || s.Net.Valid || s.Complete || s.NoEdge == nil || s.NoEdge.Reason != domain.NoEdgeRefused {
			t.Fatalf("row %+v", s)
		}
		details = append(details, s.NoEdge.Detail)
	}
	if !slices.Contains(details, "kill switch") || !strings.Contains(strings.Join(details, " "), "below min_net_apr 1000") {
		t.Errorf("details %v", details)
	}

	var report struct {
		Data domain.DealReport `json:"data"`
	}
	rec = callDeal(dealReader(ps), "GET", "/v1/deals/report?by=actor")
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	total := report.Data.Total
	if total.Deals != 2 || total.Complete != 0 || len(total.Money) != 0 || len(report.Data.LeftOut) != 2 {
		t.Errorf("total %+v, left out %+v", total, report.Data.LeftOut)
	}
	actors := []string{}
	for _, g := range report.Data.Groups {
		actors = append(actors, g.Key)
	}
	if !slices.Equal(actors, []string{"operator", "position_manager"}) {
		t.Errorf("actors %v", actors)
	}
}
