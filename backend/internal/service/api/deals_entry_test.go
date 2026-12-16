package api

// POST /v1/deals and the cancel of a deal (issue #214). Entering at once is
// POST /v1/positions under the deal's name, so every answer of one is the
// answer of the other.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// openCase is one open, to be asked for on both routes.
type openCase struct {
	spread bool           // sends target_spread_pct
	more   map[string]any // added to the body, or replacing what is in it
	// arrange changes the handler and what it reads before the request.
	arrange func(*Handler, *mockStore, *offerStore)
	status  int
	code    string // "" for a create
}

// openOn asks for the open of c on path, of a handler of its own.
func openOn(t *testing.T, c openCase, path string) (*httptest.ResponseRecorder, *mockPositionStore) {
	t.Helper()
	ps := newMockPositionStore()
	st := newSizedStore(sizedBTC, "60000", bybitLimits.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
	spreadBooks(st, 0)
	st.arbitrages = []domain.Arbitrage{
		contractFundingOpp(sizedBTC, "bybit", "okx", "10.95", "10.74", "0.0311", time.Second),
		contractSpreadOpp(sizedBTC, "bybit", "okx", "0.31", "0.1", time.Second),
	}
	os := &offerStore{marketDataStore: &marketDataStore{mockStore: st}, failing: map[domain.ArbitrageType]bool{}}
	h := newTestHandler(ps, st)
	h.store = os
	bybit, okx := walkedBooks()
	WithDepthReaders(map[string]base.DepthReader{"bybit": bybit, "okx": okx})(h)
	if c.arrange != nil {
		c.arrange(h, st, os)
	}

	body := map[string]any{
		"symbol":           sizedBTC,
		"long_exchange_id": "bybit", "long_credential_id": "cred-long",
		"short_exchange_id": "okx", "short_credential_id": "cred-short",
		"size_type": "quantity", "requested_size": "0.01",
	}
	if c.spread {
		body["target_spread_pct"] = "0.10"
	}
	for k, v := range c.more {
		body[k] = v
	}
	if path == "/v1/deals" {
		body["enter"] = domain.EnterNow
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest("POST", path, strings.NewReader(string(raw))))
	return rec, ps
}

// ages are the parts of a refusal that differ between two requests made apart.
var ages = regexp.MustCompile(`\d+(\.\d+)?(ns|µs|ms|s|m|h)\b`)

// refusal is what a refused open said.
func refusal(t *testing.T, rec *httptest.ResponseRecorder) errorPayload {
	t.Helper()
	resp := decodeResponse(t, rec)
	if resp.Error == nil {
		t.Fatalf("status %d with no error", rec.Code)
	}
	e := *resp.Error
	e.Message = ages.ReplaceAllString(e.Message, "T")
	for i := range e.Details {
		e.Details[i].Message = ages.ReplaceAllString(e.Details[i].Message, "T")
		if e.Details[i].Field == "max_offer_age_ms" {
			e.Details[i].Have = ""
		}
	}
	return e
}

func TestEnterNowAnswersAsAPositionCreateDoes(t *testing.T) {
	failingReads := func(_ *Handler, _ *mockStore, os *offerStore) { os.failing[domain.ArbitrageTypeFunding] = true }
	for name, c := range map[string]openCase{
		"a funding open": {status: http.StatusCreated},
		"a spread open":  {spread: true, status: http.StatusCreated},

		"no symbol":             {more: map[string]any{"symbol": ""}, status: 400, code: "missing_field"},
		"an unknown size type":  {more: map[string]any{"size_type": "lots"}, status: 400, code: "invalid_size_type"},
		"no size":               {more: map[string]any{"requested_size": "0"}, status: 400, code: "invalid_size"},
		"one exchange":          {more: map[string]any{"short_exchange_id": "bybit"}, status: 400, code: "same_exchange"},
		"one credential":        {more: map[string]any{"short_credential_id": "cred-long"}, status: 400, code: "same_credential"},
		"an unknown credential": {more: map[string]any{"long_credential_id": "nope"}, status: 400, code: "invalid_credential"},
		"another venue's credential": {
			more: map[string]any{"long_credential_id": "cred-short", "short_credential_id": "cred-long"}, status: 400, code: "invalid_credential_exchange",
		},
		"a negative leverage":  {more: map[string]any{"leverage": -1}, status: 400, code: "invalid_leverage"},
		"a portion too large":  {more: map[string]any{"portion_size": "1"}, status: 400, code: "invalid_portion_size"},
		"a minimum price":      {more: map[string]any{"price_min": "x"}, status: 400, code: "invalid_price_min"},
		"a maximum price":      {more: map[string]any{"price_max": "0"}, status: 400, code: "invalid_price_max"},
		"a price range":        {more: map[string]any{"price_min": "2", "price_max": "1"}, status: 400, code: "invalid_price_range"},
		"a max impact of zero": {more: map[string]any{"max_impact_pct": "0"}, status: 400, code: "invalid_max_impact"},
		"a margin capital":     {more: map[string]any{"margin_capital": "-1"}, status: 400, code: "invalid_margin_capital"},
		"a bound of the other strategy": {
			more: map[string]any{"min_net_spread": "1"}, status: 400, code: "invalid_min_edge",
		},
		"an age of nothing": {more: map[string]any{"max_offer_age_ms": 0}, status: 400, code: "invalid_max_offer_age"},
		"an echo of another pair": {
			more:   echo(contractFundingOpp(sizedBTC, "okx", "bybit", "10.95", "10.74", "0.0311", time.Second)),
			status: 400, code: "invalid_offer",
		},
		"a market nobody lists": {
			more: map[string]any{"symbol": "XYZ/USDT:USDT"}, status: 400, code: "market_data_unavailable",
		},
		"a size below the limits": {
			more: map[string]any{"requested_size": "0.00000001"}, status: 400, code: "order_size_rejected",
		},
		"a book over the max impact": {
			more: map[string]any{"max_impact_pct": "0.001"}, status: 400, code: codeDepthLimit,
		},
		"a book that cannot be read": {
			more: map[string]any{"max_impact_pct": "1"},
			arrange: func(h *Handler, _ *mockStore, _ *offerStore) {
				WithDepthReaders(map[string]base.DepthReader{})(h)
			},
			status: 400, code: codeDepthUnavailable,
		},
		"over the book read budget": {
			more: map[string]any{"max_impact_pct": "1"},
			arrange: func(h *Handler, _ *mockStore, _ *offerStore) {
				for range depthBudgets["okx"].burst {
					h.bookLimit.take("okx")
				}
			},
			status: http.StatusTooManyRequests, code: "depth_rate_limited",
		},
		"a target that is not a number": {
			more: map[string]any{"target_spread_pct": "x"}, status: 400, code: "invalid_target_spread_pct",
		},
		"a stop-loss that is not a number": {
			more: map[string]any{"stop_loss_spread_pct": "x"}, status: 400, code: "invalid_stop_loss_spread_pct",
		},
		"a target already met": {
			spread: true, more: map[string]any{"target_spread_pct": "5"}, status: 400, code: "spread_threshold_met",
		},
		"quotes a threshold cannot use": {
			spread: true, arrange: func(_ *Handler, st *mockStore, _ *offerStore) { spreadBooks(st, time.Hour) },
			status: 400, code: "spread_quotes_unusable",
		},
		"an edge below the minimum": {
			more: map[string]any{"min_net_apr": "1000"}, status: 409, code: domain.CodeEdgeBelowMinimum,
		},
		"an offer that is gone": {
			more: map[string]any{"min_net_apr": "1"}, arrange: func(_ *Handler, st *mockStore, _ *offerStore) { st.arbitrages = nil },
			status: 409, code: domain.CodeOfferGone,
		},
		"quotes older than allowed": {
			more: map[string]any{"max_offer_age_ms": 1}, status: 409, code: domain.CodeOfferStale,
		},
		"an offer that cannot be read": {
			more: map[string]any{"min_net_apr": "1"}, arrange: failingReads, status: 503, code: domain.CodeOfferUnavailable,
		},
		"position-manager not listening": {
			arrange: func(h *Handler, _ *mockStore, _ *offerStore) { h.signals = &fakeSignaler{} },
			status:  503, code: "position_manager_unavailable",
		},
	} {
		t.Run(name, func(t *testing.T) {
			asPosition, positions := openOn(t, c, "/v1/positions")
			asDeal, deals := openOn(t, c, "/v1/deals")
			if asPosition.Code != c.status || asDeal.Code != c.status {
				t.Fatalf("status %d for a position and %d for a deal, want %d: %s / %s",
					asPosition.Code, asDeal.Code, c.status, asPosition.Body, asDeal.Body)
			}
			if c.code == "" {
				for route, ps := range map[string]*mockPositionStore{"positions": positions, "deals": deals} {
					p := storedPosition(t, ps)
					wantKinds(t, ps, domain.EventCreated)
					if d := ps.deals[p.DealID]; d == nil || d.State != domain.DealStateEntering || d.Origin != domain.DealOriginOperator {
						t.Errorf("%s: deal %+v", route, d)
					}
				}
				got, want := createdPosition(t, asDeal), createdPosition(t, asPosition)
				got.CreatedAt, want.CreatedAt = time.Time{}, time.Time{}
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(want)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("a deal was answered with %s, a position with %s", gotJSON, wantJSON)
				}
				return
			}
			got, want := refusal(t, asDeal), refusal(t, asPosition)
			if got.Code != c.code || want.Code != c.code {
				t.Fatalf("code %s for a deal and %s for a position, want %s", got.Code, want.Code, c.code)
			}
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("a deal was refused with %s, a position with %s", gotJSON, wantJSON)
			}
			if storedPositions(positions) != 0 || storedPositions(deals) != 0 {
				t.Error("a refused open stored a position")
			}
		})
	}
}

func TestADealIsOnlyEnteredNow(t *testing.T) {
	const fields = `"symbol":"BTC/USDT:USDT","long_exchange_id":"bybit","long_credential_id":"cred-long",` +
		`"short_exchange_id":"okx","short_credential_id":"cred-short","size_type":"quantity","requested_size":"0.01"`
	for name, body := range map[string]string{
		"no enter":         `{` + fields + `}`,
		"on conditions":    `{"enter":"when",` + fields + `}`,
		"another spelling": `{"enter":"NOW",` + fields + `}`,
		// Asked before the open is looked at.
		"nothing else": `{"enter":"later"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, ps := newSizedHandler("60000", bybitLimits, okxLimits)
			rec := post(t, h, "/v1/deals", body)
			if rec.Code != http.StatusBadRequest || refusal(t, rec).Code != codeInvalidEnter || storedPositions(ps) != 0 {
				t.Errorf("status %d, %d stored: %s", rec.Code, storedPositions(ps), rec.Body)
			}
		})
	}
	h, _ := newSizedHandler("60000", bybitLimits, okxLimits)
	if rec := post(t, h, "/v1/deals", `{`); rec.Code != http.StatusBadRequest || refusal(t, rec).Code != "invalid_body" {
		t.Errorf("status %d: %s", rec.Code, rec.Body)
	}
}

const waitingID = "00000000-0000-4000-8000-0000000000aa"

// waitingDeal stores a deal of the test user that has no position.
func waitingDeal(ps *mockPositionStore, state domain.DealState) {
	ps.deals[waitingID] = &domain.Deal{
		ID: waitingID, UserID: "test-user-id", Origin: domain.DealOriginOperator, State: state,
		Strategy: domain.ArbitrageTypeFunding, OpportunityKey: "funding|BTC/USDT:USDT|okx|bybit",
	}
}

func cancelDeal(h *Handler, id string) *httptest.ResponseRecorder {
	return callDeal(h, "POST", "/v1/deals/"+id+"/cancel")
}

func TestAWaitingDealIsCancelled(t *testing.T) {
	for _, state := range []domain.DealState{domain.DealStateProposed, domain.DealStateArmed} {
		t.Run(string(state), func(t *testing.T) {
			ps := newMockPositionStore()
			h := newTestHandler(ps, &mockStore{})
			signals := &fakeSignaler{listeners: 1}
			h.signals = signals
			waitingDeal(ps, state)

			rec := cancelDeal(h, waitingID)

			var out struct {
				Data domain.Deal `json:"data"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			d := out.Data
			if d.ID != waitingID || d.State != domain.DealStateCancelled || d.EndReason != "cancelled" || d.EndedAt == nil {
				t.Errorf("deal = %+v", d)
			}
			wantKinds(t, ps, domain.EventCancelled)
			e := ps.events[0]
			if e.DealID != waitingID || e.UserID != "test-user-id" || e.PositionID != "" ||
				e.Actor.Kind != domain.ActorOperator || e.Actor.Client != "gembo/test" || e.Actor.TokenID == "" {
				t.Errorf("event = %+v", e)
			}
			if c := payloadOf[domain.CancelledEvent](t, ps, 0); c.Reason != domain.CancelledBeforeEntry {
				t.Errorf("payload = %+v", c)
			}
			if len(signals.published) != 0 {
				t.Errorf("published %v: a cancel sends nothing", signals.published)
			}
			// The trace of it says that it never had a position.
			trace := callDeal(h, "GET", "/v1/deals/"+waitingID)
			if !strings.Contains(trace.Body.String(), "the deal was cancelled before it entered") ||
				strings.Contains(trace.Body.String(), "the position was deleted") {
				t.Errorf("trace = %s", trace.Body)
			}
		})
	}
}

func TestADealThatHasEnteredOrEndedIsNotCancelled(t *testing.T) {
	// A position that is pending, open or closing.
	for name, status := range map[string]domain.PositionStatus{
		"pending": domain.PositionStatusPending, "open": domain.PositionStatusOpen, "closing": domain.PositionStatusClosing,
	} {
		t.Run(name, func(t *testing.T) {
			h, ps := newSizedHandler("60000", bybitLimits, okxLimits)
			p := createdPosition(t, post(t, h, "/v1/deals", `{"enter":"now","symbol":"BTC/USDT:USDT",`+
				`"long_exchange_id":"bybit","long_credential_id":"cred-long","short_exchange_id":"okx",`+
				`"short_credential_id":"cred-short","size_type":"quantity","requested_size":"0.01"}`))
			ps.mu.Lock()
			ps.positions[p.ID].Status = status
			ps.deals[p.DealID].State = domain.DealStateOf(status)
			ps.mu.Unlock()

			rec := cancelDeal(h, p.DealID)

			e := refusal(t, rec)
			if rec.Code != http.StatusConflict || e.Code != codeDealHasPosition || !strings.Contains(e.Message, p.ID) {
				t.Errorf("status %d %+v", rec.Code, e)
			}
			wantKinds(t, ps, domain.EventCreated)
		})
	}
	for _, state := range []domain.DealState{
		domain.DealStateClosed, domain.DealStateFailed, domain.DealStateCancelled, domain.DealStateExpired,
	} {
		t.Run(string(state), func(t *testing.T) {
			ps := newMockPositionStore()
			h := newTestHandler(ps, &mockStore{})
			waitingDeal(ps, state)
			rec := cancelDeal(h, waitingID)
			if rec.Code != http.StatusConflict || refusal(t, rec).Code != "invalid_status" {
				t.Errorf("status %d: %s", rec.Code, rec.Body)
			}
			wantKinds(t, ps)
		})
	}
}

// entersMeanwhile is a store whose deal enters between the read and the cancel.
type entersMeanwhile struct{ *mockPositionStore }

func (s entersMeanwhile) CancelDeal(ctx context.Context, userID, id string, e domain.DealEvent) (bool, error) {
	s.mu.Lock()
	s.deals[id].State = domain.DealStateEntering
	s.mu.Unlock()
	return s.mockPositionStore.CancelDeal(ctx, userID, id, e)
}

func TestACancelOfADealThatEntersMeanwhileIsRefused(t *testing.T) {
	ps := newMockPositionStore()
	h := newTestHandler(ps, &mockStore{})
	WithDealStore(entersMeanwhile{ps})(h)
	waitingDeal(ps, domain.DealStateArmed)

	rec := cancelDeal(h, waitingID)

	if e := refusal(t, rec); rec.Code != http.StatusConflict || e.Code != "invalid_status" || !strings.Contains(e.Message, "entering") {
		t.Errorf("status %d: %+v", rec.Code, e)
	}
	wantKinds(t, ps)
}

func TestACancelIsOfTheUsersOwnDeal(t *testing.T) {
	ps := newMockPositionStore()
	h := newTestHandler(ps, &mockStore{})
	waitingDeal(ps, domain.DealStateArmed)
	ps.deals[waitingID].UserID = "somebody-else"

	for name, id := range map[string]string{
		"another user's": waitingID, "unknown": "00000000-0000-4000-8000-0000000000bb", "not an id": "nope",
	} {
		if rec := cancelDeal(h, id); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d: %s", name, rec.Code, rec.Body)
		}
	}
	if ps.deals[waitingID].State != domain.DealStateArmed {
		t.Error("the deal of another user was changed")
	}
}

func TestTheDealListTakesTheStatesOfADealThatHasNotEntered(t *testing.T) {
	ps := newMockPositionStore()
	h := newTestHandler(ps, &mockStore{})
	waitingDeal(ps, domain.DealStateArmed)

	rec := callDeal(h, "GET", "/v1/deals?state=proposed,armed,expired")

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), waitingID) {
		t.Errorf("status %d: %s", rec.Code, rec.Body)
	}
}
