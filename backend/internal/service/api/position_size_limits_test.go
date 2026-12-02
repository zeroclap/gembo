package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
)

// These tests are for issue #48: the server refuses a size that either venue
// would not take, before anything is stored or sent, and says which limit failed.
// The preflight reports the same answer. newTestHandler has credentials for
// bybit (long) and okx (short), so those are the venues here.

const sizedBTC = "BTC/USDT:USDT"

// newSizedStore holds one symbol's markets, each quoted at price.
func newSizedStore(symbol, price string, markets ...domain.Market) *mockStore {
	st := &mockStore{markets: map[string]domain.Market{}, tickers: map[string]domain.Ticker{}}
	for _, m := range markets {
		key := marketKey(m.ExchangeID, symbol)
		st.markets[key] = m
		st.tickers[key] = domain.Ticker{ExchangeID: m.ExchangeID, Symbol: symbol, Price: dec(price)}
	}
	return st
}

// An ordinary pair: Bybit steps by 0.001 BTC and wants 5 USDT an order, OKX counts
// contracts of 0.01 BTC and steps by a hundredth of one (0.0001 BTC).
var (
	bybitLimits = orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "5"}
	okxLimits   = orderRules{contractSize: "0.01", minAmount: "0.01", amountStep: "0.01"}
)

func newSizedHandler(price string, long, short orderRules) (*Handler, *mockPositionStore) {
	ps := newMockPositionStore()
	st := newSizedStore(sizedBTC, price, long.market("bybit", sizedBTC), short.market("okx", sizedBTC))
	return newTestHandler(ps, st), ps
}

type createReq struct {
	sizeType, size, portion string
}

func postCreate(t *testing.T, h *Handler, r createReq) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]string{
		"symbol":              sizedBTC,
		"long_exchange_id":    "bybit",
		"long_credential_id":  "cred-long",
		"short_exchange_id":   "okx",
		"short_credential_id": "cred-short",
		"size_type":           r.sizeType,
		"requested_size":      r.size,
	}
	if r.portion != "" {
		body["portion_size"] = r.portion
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := newAuthRequest("POST", "/v1/positions", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func qty(size string) createReq   { return createReq{sizeType: "quantity", size: size} }
func money(size string) createReq { return createReq{sizeType: "price", size: size} }
func portions(size, portion string) createReq {
	return createReq{sizeType: "quantity", size: size, portion: portion}
}

func storedPositions(ps *mockPositionStore) int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return len(ps.positions)
}

// wantRejected checks that a response refuses the size with the given limits,
// listed as "exchange:code", and returns the response it decoded.
func wantRejected(t *testing.T, rec *httptest.ResponseRecorder, wantDetails ...string) response {
	t.Helper()
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	resp := decodeResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "order_size_rejected" {
		t.Fatalf("error = %+v, want code order_size_rejected", resp.Error)
	}
	if !strings.Contains(resp.Error.Message, "no order was sent") {
		t.Errorf("message %q does not say that no order was sent", resp.Error.Message)
	}
	var got []string
	for _, d := range resp.Error.Details {
		got = append(got, d.Exchange+":"+d.Code)
		if d.Message == "" || !strings.HasPrefix(d.Message, d.Exchange+": ") {
			t.Errorf("detail %+v does not say which venue it is about", d)
		}
	}
	if !slices.Equal(got, wantDetails) {
		t.Errorf("details = %v, want %v", got, wantDetails)
	}
	return resp
}

// The evidence of issue #48: 0.0105 BTC is 0.01 on a venue that steps by 0.001
// and 1.05 contracts on one that steps by a hundredth of a contract, so the two
// legs would differ by 0.0005 BTC. It is refused, and says on which venue.
func TestCreatePosition_RejectsASizeOffTheStep(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)

	rec := postCreate(t, h, qty("0.0105"))

	wantRejected(t, rec, "bybit:amount_step")
	if n := storedPositions(ps); n != 0 {
		t.Errorf("%d positions stored after a refused size, want none", n)
	}
}

func TestCreatePosition_AcceptsAWholeNumberOfSteps(t *testing.T) {
	for _, size := range []string{"0.011", "0.25", "0.001"} {
		t.Run(size, func(t *testing.T) {
			h, ps := newSizedHandler("61000", bybitLimits, okxLimits)

			if rec := postCreate(t, h, qty(size)); rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201: %s", rec.Code, rec.Body.String())
			}
			if n := storedPositions(ps); n != 1 {
				t.Errorf("%d positions stored, want 1", n)
			}
		})
	}
}

func TestCreatePosition_RejectsASizeBelowTheMinimums(t *testing.T) {
	tests := []struct {
		name        string
		price, size string
		want        []string
	}{
		{"below the minimum amount", "61000", "0.0005", []string{"bybit:amount_step", "bybit:min_contracts"}},
		{"far below the minimum amount", "61000", "0.0001", []string{"bybit:amount_step", "bybit:min_contracts"}},
		{"below the minimum cost", "1000", "0.001", []string{"bybit:min_cost"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, ps := newSizedHandler(tt.price, bybitLimits, okxLimits)

			wantRejected(t, postCreate(t, h, qty(tt.size)), tt.want...)
			if n := storedPositions(ps); n != 0 {
				t.Errorf("%d positions stored after a refused size, want none", n)
			}
		})
	}
}

// A venue with a minimum cost and a minimum notional is refused on both, and
// the exact limit is named.
func TestCreatePosition_NamesTheMinimumCostAndNotional(t *testing.T) {
	binanceLike := orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.001", minCost: "100", minNotional: "100"}
	h, _ := newSizedHandler("61000", binanceLike, okxLimits)

	resp := wantRejected(t, postCreate(t, h, qty("0.001")), "bybit:min_cost", "bybit:min_notional")
	if msg := resp.Error.Details[0].Message; !strings.Contains(msg, "minimum cost of 100") {
		t.Errorf("message %q does not name the limit", msg)
	}
}

// Each portion of a stepped open is an order. The last is what is left and can
// be below a minimum when the others are not.
func TestCreatePosition_ChecksTheLastPortion(t *testing.T) {
	fineStep := orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.0001", minCost: "5"}
	h, ps := newSizedHandler("61000", fineStep, fineStep)

	// Three portions of 0.01 and a last of 0.0005, which is on the step and below
	// the minimum amount.
	wantRejected(t, postCreate(t, h, portions("0.0305", "0.01")), "bybit:min_contracts", "okx:min_contracts")
	if n := storedPositions(ps); n != 0 {
		t.Errorf("%d positions stored after a refused portion, want none", n)
	}

	// The same total in one order, and a split that leaves a last portion above the
	// minimum (0.0102, 0.0102, 0.0101), are fine.
	if rec := postCreate(t, h, qty("0.0305")); rec.Code != http.StatusCreated {
		t.Errorf("one order of 0.0305: status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := postCreate(t, h, portions("0.0305", "0.0102")); rec.Code != http.StatusCreated {
		t.Errorf("portions of 0.0102: status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreatePosition_RejectsAPortionOffTheStep(t *testing.T) {
	h, _ := newSizedHandler("61000", bybitLimits, okxLimits)

	// 0.03 is a whole number of steps; the portions of 0.0105 are not.
	wantRejected(t, postCreate(t, h, portions("0.03", "0.0105")), "bybit:amount_step")
}

// A market whose metadata has no amount step cannot be checked, so it is refused:
// the venue's library would truncate the amount to its own step on each leg.
func TestCreatePosition_RejectsAMarketWithNoAmountStep(t *testing.T) {
	noStep := orderRules{contractSize: "1", minAmount: "0.001", minCost: "5"}
	h, ps := newSizedHandler("61000", bybitLimits, noStep)

	wantRejected(t, postCreate(t, h, qty("0.01")), "okx:unknown_amount_step")
	if n := storedPositions(ps); n != 0 {
		t.Errorf("%d positions stored, want none", n)
	}
}

// A size in money has no quantity until it is converted. It is floored to a whole
// number of steps on both venues, so it never trades more than was asked for, and
// the result is then checked like any other size.
func TestCreatePosition_PriceSizedIsFlooredToTheStep(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)

	// 1000 USDT is 0.016393 BTC: 0.016 on Bybit's step, a whole number of OKX's.
	if rec := postCreate(t, h, money("1000")); rec.Code != http.StatusCreated {
		t.Fatalf("1000 USDT: status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	if n := storedPositions(ps); n != 1 {
		t.Errorf("%d positions stored, want 1", n)
	}

	// 30 USDT is 0.00049 BTC, which floors to nothing: below the minimum.
	wantRejected(t, postCreate(t, h, money("30")), "bybit:min_contracts", "okx:min_contracts")

	// 100 USDT floors to 0.001 BTC, worth 61 USDT: above the minimum cost.
	if rec := postCreate(t, h, money("100")); rec.Code != http.StatusCreated {
		t.Errorf("100 USDT: status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
}

// Without market data the size cannot be checked, and an order is not sent on a
// size nobody checked.
func TestCreatePosition_RefusesWhenTheMarketsAreUnknown(t *testing.T) {
	ps := newMockPositionStore()
	h := newTestHandler(ps, &mockStore{})

	rec := postCreate(t, h, qty("0.011"))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "market_data_unavailable" {
		t.Errorf("error = %+v, want market_data_unavailable", resp.Error)
	}
	if n := storedPositions(ps); n != 0 {
		t.Errorf("%d positions stored, want none", n)
	}
}

// The step count is what position-manager loops over, and what the sizing here
// checks the orders for. It has to be the ceiling of size over portion, and the
// one the preflight reports.
func TestCreatePosition_StepsTotalIsExact(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)

	for size, wantSteps := range map[string]int{"0.9": 3, "0.95": 4, "0.3": 1} {
		rec := postCreate(t, h, portions(size, "0.3"))
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s: status = %d: %s", size, rec.Code, rec.Body.String())
		}
		var created struct {
			Data domain.Position `json:"data"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
			t.Fatalf("decode: %v", err)
		}
		ps.mu.Lock()
		stored := ps.positions[created.Data.ID]
		ps.mu.Unlock()
		if stored == nil {
			t.Fatalf("%s: position %q not stored", size, created.Data.ID)
		}
		if stored.StepsTotal != wantSteps {
			t.Errorf("size %s in portions of 0.3: steps_total = %d, want %d", size, stored.StepsTotal, wantSteps)
		}
	}
}

// The preflight and position creation share one decision, so a size the
// preflight says can open is created, and one it refuses is refused.
func TestCreateAndPreflightAgree(t *testing.T) {
	type request struct {
		createReq
		name string
	}
	requests := []request{
		{qty("0.011"), "a whole number of steps"},
		{qty("0.0105"), "off the step"},
		{qty("0.0005"), "below the minimum"},
		{portions("0.0305", "0.0102"), "portions"},
		{portions("0.03", "0.0105"), "portions off the step"},
		{money("1000"), "money"},
		{money("10"), "money below the minimum"},
	}
	for _, rules := range []struct {
		name        string
		long, short orderRules
	}{
		{"bybit and okx", bybitLimits, okxLimits},
		{"no step on okx", bybitLimits, orderRules{contractSize: "0.01", minAmount: "0.01"}},
		{"fine steps", orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.0001"}, okxLimits},
	} {
		for _, r := range requests {
			t.Run(rules.name+"/"+r.name, func(t *testing.T) {
				h, _ := newSizedHandler("61000", rules.long, rules.short)

				preflight := preflightFor(t, h, r.createReq)
				created := postCreate(t, h, r.createReq).Code == http.StatusCreated

				if preflight.CanOpen != created {
					t.Errorf("preflight can_open = %t but position creation accepted = %t; errors %v",
						preflight.CanOpen, created, preflight.Errors)
				}
			})
		}
	}
}

func preflightFor(t *testing.T, h *Handler, r createReq) openPreflightResponse {
	t.Helper()
	body, err := json.Marshal(preflightOpenRequest{
		Symbol: sizedBTC, LongExchangeID: "bybit", ShortExchangeID: "okx",
		SizeType: r.sizeType, RequestedSize: r.size, PortionSize: r.portion,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := newAuthRequest("POST", "/v1/positions/preflight-open", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("preflight: status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data openPreflightResponse `json:"data"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out.Data
}

func TestPreflightOpenPosition_CanOpenRequiresAWholeNumberOfSteps(t *testing.T) {
	h, _ := newSizedHandler("61000", bybitLimits, okxLimits)

	off := preflightFor(t, h, qty("0.0105"))
	if off.CanOpen {
		t.Errorf("can_open = true for 0.0105, which is not a whole number of Bybit's steps")
	}
	if got := errorItems(off, "amount_step"); !slices.Equal(got, []string{"bybit"}) {
		t.Errorf("amount_step errors for %v, want [bybit]; errors %v", got, off.Errors)
	}
	if len(off.OrderBaseQtys) != 1 || !off.OrderBaseQtys[0].Equal(dec("0.0105")) {
		t.Errorf("order_base_qtys = %v, want [0.0105]", off.OrderBaseQtys)
	}
	if off.RulesVersion != "market-metadata-v4" {
		t.Errorf("rules_version = %q, want market-metadata-v4: can_open means something else now", off.RulesVersion)
	}

	if on := preflightFor(t, h, qty("0.011")); !on.CanOpen {
		t.Errorf("can_open = false for 0.011; errors %v", on.Errors)
	}
}

func TestPreflightOpenPosition_ReportsEveryOrderItChecked(t *testing.T) {
	fineStep := orderRules{contractSize: "1", minAmount: "0.001", amountStep: "0.0001"}
	h, _ := newSizedHandler("61000", fineStep, fineStep)

	res := preflightFor(t, h, portions("0.0305", "0.01"))

	want := []string{"0.01", "0.01", "0.01", "0.0005"}
	if len(res.OrderBaseQtys) != len(want) {
		t.Fatalf("order_base_qtys = %v, want %v", res.OrderBaseQtys, want)
	}
	for i, w := range want {
		wantDecimal(t, fmt.Sprintf("order %d", i+1), res.OrderBaseQtys[i], w)
	}
	if res.CanOpen {
		t.Errorf("can_open = true; the last portion of 0.0005 is below the minimum amount")
	}
	if res.Steps != 4 {
		t.Errorf("steps = %d, want 4", res.Steps)
	}
}

func TestPreflightOpenPosition_PriceSizedOrdersAreFloored(t *testing.T) {
	h, _ := newSizedHandler("61000", bybitLimits, okxLimits)

	res := preflightFor(t, h, money("1000"))

	if len(res.OrderBaseQtys) != 1 {
		t.Fatalf("order_base_qtys = %v, want one", res.OrderBaseQtys)
	}
	wantDecimal(t, "order", res.OrderBaseQtys[0], "0.016")
	if !res.CanOpen {
		t.Errorf("can_open = false; errors %v", res.Errors)
	}
}

// Whatever limits a venue reports, a size is accepted exactly when it is a whole
// number of steps on both venues and reaches every minimum. This is checked from
// the recorded limits with arithmetic of its own, not through the package.
func TestCreatePosition_RecordedVenueLimits(t *testing.T) {
	prices := map[string]string{preflightBTC: "61000", preflightETH: "1700"}
	sizes := []string{"0.000001", "0.001", "0.0105", "0.011", "0.0105005", "0.25", "3"}
	var accepted, refused int
	defer func() {
		if accepted == 0 || refused == 0 {
			t.Errorf("sizes were accepted %d times and refused %d times; the oracle needs both", accepted, refused)
		}
	}()

	for symbol, price := range prices {
		longMarket := recordedMarket(t, "bybit", symbol)
		shortMarket := recordedMarket(t, "okx", symbol)
		for _, size := range sizes {
			t.Run(symbol+" "+size, func(t *testing.T) {
				ps := newMockPositionStore()
				st := newSizedStore(symbol, price, longMarket, shortMarket)
				h := newTestHandler(ps, st)

				body, _ := json.Marshal(map[string]string{
					"symbol": symbol, "long_exchange_id": "bybit", "long_credential_id": "cred-long",
					"short_exchange_id": "okx", "short_credential_id": "cred-short",
					"size_type": "quantity", "requested_size": size,
				})
				req := newAuthRequest("POST", "/v1/positions", bytes.NewReader(body))
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)

				q := dec(size)
				want := true
				for _, m := range []domain.Market{longMarket, shortMarket} {
					cs := m.ContractSize
					if !cs.IsPositive() {
						cs = decimal.NewFromInt(1)
					}
					contracts := q.Div(cs)
					value := q.Mul(dec(price))
					switch {
					case !contracts.Mod(m.AmountStep).IsZero(),
						contracts.LessThan(m.MinAmount),
						value.LessThan(m.MinCost),
						value.LessThan(m.MinNotional):
						want = false
					}
				}
				if rec.Code == http.StatusCreated {
					accepted++
				} else {
					refused++
				}
				if got := rec.Code == http.StatusCreated; got != want {
					t.Errorf("%s of %s: accepted = %t, want %t (bybit %+v, okx %+v): %s",
						size, symbol, got, want, longMarket, shortMarket, rec.Body.String())
				}
			})
		}
	}
}

// ---------------------------------------------------------------------------
// The size route
// ---------------------------------------------------------------------------

func postAdjust(t *testing.T, h *Handler, action, delta string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"action":%q,"delta_base_qty":%q}`, action, delta)
	req := newAuthRequest("POST", "/v1/positions/p1/size", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func openPositionFor(ps *mockPositionStore) *domain.Position {
	p := &domain.Position{
		ID:                 "p1",
		UserID:             "test-user-id",
		Symbol:             sizedBTC,
		Status:             domain.PositionStatusOpen,
		LongExchangeID:     "bybit",
		LongCredentialID:   "cred-long",
		ShortExchangeID:    "okx",
		ShortCredentialID:  "cred-short",
		LongContractSize:   decimal.NewFromInt(1),
		ShortContractSize:  dec("0.01"),
		LongFilledBaseQty:  dec("0.5"),
		ShortFilledBaseQty: dec("0.5"),
		RequestedBaseQty:   dec("0.5"),
	}
	ps.positions[p.ID] = p
	return p
}

// A size change is an order. One that a venue would not take is refused before
// the first leg, so there is nothing to unwind afterwards.
func TestAdjustPositionSize_RejectsASizeTheVenuesWouldNotTake(t *testing.T) {
	for _, action := range []string{"increase", "reduce"} {
		for _, tt := range []struct {
			name, delta string
			want        []string
		}{
			{"off the step", "0.0105", []string{"bybit:amount_step"}},
			{"below the minimum amount", "0.0005", []string{"bybit:amount_step", "bybit:min_contracts"}},
		} {
			t.Run(action+" "+tt.name, func(t *testing.T) {
				h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
				p := openPositionFor(ps)

				wantRejected(t, postAdjust(t, h, action, tt.delta), tt.want...)

				ps.mu.Lock()
				defer ps.mu.Unlock()
				if !p.RequestedBaseQty.Equal(dec("0.5")) {
					t.Errorf("requested base qty = %s after a refused change, want 0.5", p.RequestedBaseQty)
				}
			})
		}
	}
}

func TestAdjustPositionSize_RefusesWhenTheMarketsAreUnknown(t *testing.T) {
	ps := newMockPositionStore()
	h := newTestHandler(ps, &mockStore{})
	openPositionFor(ps)

	rec := postAdjust(t, h, "increase", "0.011")

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "market_data_unavailable" {
		t.Errorf("error = %+v, want market_data_unavailable", resp.Error)
	}
}

// The order is converted to contracts with the position's contract sizes, so it
// is checked with them, whatever the market says now.
func TestAdjustSizeViolations_UsesThePositionsContractSize(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	p := openPositionFor(ps)
	ctx := t.Context()

	if vs, err := h.adjustSizeViolations(ctx, p, dec("0.011")); err != nil || len(vs) != 0 {
		t.Errorf("0.011: violations %v, error %v; want none", vs, err)
	}

	// The position was opened on a contract of 0.5: a step of 0.01 contracts is
	// 0.005 BTC there. The market's contract of 0.01 would take 0.011, so the size
	// is refused only because the position's contract size is used.
	p.ShortContractSize = dec("0.5")
	vs, err := h.adjustSizeViolations(ctx, p, dec("0.011"))
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	if got, want := codes(vs), []string{"okx:amount_step"}; !slices.Equal(got, want) {
		t.Errorf("0.011 with a contract of 0.5: violations %v, want %v", got, want)
	}
	if vs, err := h.adjustSizeViolations(ctx, p, dec("0.01")); err != nil || len(vs) != 0 {
		t.Errorf("0.01 with a contract of 0.5: violations %v, error %v; want none", vs, err)
	}
}

// codes lists violations as "exchange:code".
func codes(vs []ordersize.Violation) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.Exchange + ":" + v.Code
	}
	return out
}
