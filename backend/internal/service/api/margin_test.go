package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// Margin transfers (issue #352): what the API stores and refuses.

// marginHandler is a handler with an open position p1 and a store of transfers.
func marginHandler(t *testing.T) (*Handler, *mockPositionStore, *storetest.MarginTransfers, *domain.Position) {
	t.Helper()
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	transfers := &storetest.MarginTransfers{}
	h.marginStore = transfers
	h.signals = &fakeSignaler{listeners: 1}
	return h, ps, transfers, openPositionFor(ps)
}

func expectError(t *testing.T, h *Handler, body string, status int, code string) string {
	t.Helper()
	rec := postMargin(h, body)
	if rec.Code != status {
		t.Fatalf("%s: status = %d, want %d: %s", body, rec.Code, status, rec.Body.String())
	}
	resp := decodeResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != code {
		t.Fatalf("%s: error = %+v, want %s", body, resp.Error, code)
	}
	return resp.Error.Message
}

func TestMarginIsOnlyAddedAndOnlyOnIsolatedMargin(t *testing.T) {
	h, _, transfers, p := marginHandler(t)
	for _, amount := range []string{"-5", "0", "", "abc"} {
		expectError(t, h, `{"leg":"long","amount":"`+amount+`"}`, http.StatusBadRequest, "invalid_amount")
	}
	p.LongMarginMode = "cross"
	expectError(t, h, `{"leg":"long","amount":"5"}`, http.StatusConflict, "cross_margin")
	if got := transfers.All(); len(got) != 0 {
		t.Errorf("stored %v", got)
	}
}

func TestAMarginTransferIsStoredThenAskedFor(t *testing.T) {
	h, ps, transfers, p := marginHandler(t)
	p.ShortMarginMode = "isolated"

	rec := postMargin(h, `{"leg":"short","amount":"12.5"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"margin_transfer":{"id":"transfer-1"`) ||
		!strings.Contains(body, `"state":"requested"`) {
		t.Errorf("reply %s", body)
	}
	got := transfers.All()
	if len(got) != 1 || got[0].ExchangeID != "okx" || got[0].CredentialID != "cred-short" || got[0].Coin != "USDT" ||
		!got[0].Amount.Equal(dec("12.5")) || got[0].State != domain.MarginTransferRequested {
		t.Errorf("stored %+v", got)
	}
	if len(ps.events) != 1 || ps.events[0].Kind != domain.EventMarginRequest ||
		!strings.Contains(string(ps.events[0].Payload), `"transfer_id":"transfer-1"`) {
		t.Errorf("events %+v", ps.events)
	}

	// One at a time on a leg.
	expectError(t, h, `{"leg":"short","amount":"1"}`, http.StatusConflict, "margin_transfer_in_flight")
	if rec := postMargin(h, `{"leg":"long","amount":"1"}`); rec.Code != http.StatusAccepted {
		t.Errorf("the other leg: %d: %s", rec.Code, rec.Body.String())
	}
}

// A transfer that may or may not have been made is named before another is
// asked for on its leg.
func TestAfterAnUnknownTransferTheOperatorNamesIt(t *testing.T) {
	h, _, transfers, _ := marginHandler(t)
	lost := transfers.Add(domain.MarginTransfer{
		ID: "lost", UserID: "test-user-id", PositionID: "p1", Leg: "long", Coin: "USDT", Amount: dec("5"),
		State: domain.MarginTransferUnknown,
	})
	// One that failed since changes nothing about it.
	transfers.Add(domain.MarginTransfer{
		UserID: "test-user-id", PositionID: "p1", Leg: "long", State: domain.MarginTransferFailed,
	})

	for _, body := range []string{`{"leg":"long","amount":"5"}`, `{"leg":"long","amount":"5","after_unknown":"other"}`} {
		if msg := expectError(t, h, body, http.StatusConflict, "margin_transfer_unknown"); !strings.Contains(msg, lost.ID) {
			t.Errorf("message %q does not name the transfer", msg)
		}
	}
	rec := postMargin(h, `{"leg":"long","amount":"5","after_unknown":"lost"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestATransferThatCannotBeAskedForIsEndedNotSent(t *testing.T) {
	for why, signals := range unheard() {
		t.Run(why, func(t *testing.T) {
			h, _, transfers, _ := marginHandler(t)
			h.signals = signals

			expectError(t, h, `{"leg":"long","amount":"5"}`, http.StatusServiceUnavailable, "position_manager_unavailable")

			got := transfers.All()
			if len(got) != 1 || got[0].State != domain.MarginTransferFailed ||
				!strings.HasPrefix(got[0].Error, domain.MarginNotSentPrefix) {
				t.Errorf("stored %+v", got)
			}
		})
	}
}

func TestMarginTransfersAreListedToTheirOwner(t *testing.T) {
	h, _, transfers, _ := marginHandler(t)
	transfers.Add(domain.MarginTransfer{ID: "first", UserID: "test-user-id", PositionID: "p1", Leg: "long"})
	transfers.Add(domain.MarginTransfer{ID: "second", UserID: "test-user-id", PositionID: "p1", Leg: "long"})
	transfers.Add(domain.MarginTransfer{ID: "theirs", UserID: "somebody", PositionID: "p1", Leg: "long"})

	list := data[[]domain.MarginTransfer](t, callGuard(h, "GET", "/v1/positions/p1/margin-transfers", ""))
	if len(list) != 2 || list[0].ID != "second" {
		t.Errorf("list %+v", list)
	}
	if rec := callGuard(h, "GET", "/v1/positions/other/margin-transfers", ""); rec.Code != http.StatusNotFound {
		t.Errorf("status = %d", rec.Code)
	}
	if _, err := transfers.ListMarginTransfers(context.Background(), "somebody", "p1"); err != nil {
		t.Fatal(err)
	}
}

// The list and show routes say how far each leg is from liquidation, by the
// worse of the venue's mark and the quote, and why when they cannot.
func TestPositionsSayHowFarEachLegIsFromLiquidation(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	st := h.store.(*mockStore)
	now := time.Now().UTC()
	st.tickers[marketKey("bybit", sizedBTC)] = domain.Ticker{
		ExchangeID: "bybit", Symbol: sizedBTC, Price: dec("60000"), Bid: dec("60000"), Ask: dec("60001"),
		SourceTime: now, ReceivedAt: now,
	}
	p := openPositionFor(ps)
	p.LongLiquidationPrice, p.LongMarkPrice, p.LongMarginReadAt = dec("54000"), dec("61000"), &now
	p.ShortLiquidationPrice, p.ShortMarkPrice = dec("70000"), dec("61000")

	for path, get := range map[string]func() positionView{
		"show": func() positionView { return data[positionView](t, callGuard(h, "GET", "/v1/positions/p1", "")) },
		"list": func() positionView { return data[[]positionView](t, callGuard(h, "GET", "/v1/positions", ""))[0] },
	} {
		got := get()
		// The bid is under the mark, so the long leg is judged by it.
		if r := got.LongRisk; r == nil || !r.DistancePct.Valid || !r.DistancePct.Decimal.Equal(dec("10")) ||
			!r.Price.Decimal.Equal(dec("60000")) {
			t.Errorf("%s: long %+v", path, r)
		}
		// Never read, whatever it holds.
		if r := got.ShortRisk; r == nil || r.DistancePct.Valid || r.Unknown != domain.LegRiskNeverRead {
			t.Errorf("%s: short %+v", path, r)
		}
	}

	p.Status = domain.PositionStatusClosed
	if got := data[positionView](t, callGuard(h, "GET", "/v1/positions/p1", "")); got.LongRisk != nil || got.ShortRisk != nil {
		t.Errorf("a closed position has %+v and %+v", got.LongRisk, got.ShortRisk)
	}
}

// The preview says what an amount is expected to do, or what a distance takes,
// and changes nothing.
func TestMarginPreview(t *testing.T) {
	h, _, transfers, p := marginHandler(t)
	st := h.store.(*mockStore)
	now := time.Now().UTC()
	// Two base units with a maintenance rate of 1%, at 61000 by the mark and no
	// quote: liquidated at 54900, which is 10% away.
	p.LongFilledBaseQty, p.LongMarkPrice, p.LongLiquidationPrice = dec("2"), dec("61000"), dec("54900")
	p.LongMaintenanceMargin, p.LongNotional, p.LongMarginReadAt = dec("1220"), dec("122000"), &now
	st.balances = []domain.Balance{
		{UserID: "test-user-id", CredentialID: "cred-long", ExchangeID: "bybit", Currency: "USDT", Free: dec("5000"), UpdatedAt: now},
		{UserID: "test-user-id", CredentialID: "other", ExchangeID: "bybit", Currency: "USDT", Free: dec("1"), UpdatedAt: now},
	}
	preview := func(query string) *httptest.ResponseRecorder {
		return callGuard(h, "GET", "/v1/positions/p1/margin/preview?"+query, "")
	}

	got := data[domain.MarginPreview](t, preview("leg=long&to_distance_pct=30"))
	// To 42700: 12200 of price, times 2 units, times 0.99.
	if !got.Amount.Equal(dec("24156")) || got.Coin != "USDT" || !got.DistancePct.Decimal.Equal(dec("10")) ||
		!got.ExpectedLiquidationPrice.Decimal.Equal(dec("42700")) || !got.ExpectedDistancePct.Decimal.Equal(dec("30")) ||
		!got.FreeBalance.Decimal.Equal(dec("5000")) || !got.OverFreeBalance {
		t.Errorf("to a distance: %+v", got)
	}
	got = data[domain.MarginPreview](t, preview("leg=long&amount=1980"))
	if !got.ExpectedLiquidationPrice.Decimal.Equal(dec("53900")) || got.OverFreeBalance || got.Unknown != "" {
		t.Errorf("of an amount: %+v", got)
	}

	// What cannot be judged: an amount is still previewed, without a result; a
	// distance is refused.
	old := now.Add(-time.Hour)
	p.LongMarginReadAt = &old
	got = data[domain.MarginPreview](t, preview("leg=long&amount=10"))
	if got.ExpectedDistancePct.Valid || got.Unknown == "" {
		t.Errorf("of stale figures: %+v", got)
	}
	p.ShortMarginMode = "cross"
	for query, want := range map[string]struct {
		status int
		code   string
	}{
		"leg=long&to_distance_pct=30":          {http.StatusConflict, "margin_estimate_unavailable"},
		"leg=short&amount=10":                  {http.StatusConflict, "cross_margin"},
		"leg=long":                             {http.StatusBadRequest, "invalid_amount"},
		"leg=long&amount=1&to_distance_pct=30": {http.StatusBadRequest, "invalid_amount"},
		"leg=long&amount=-1":                   {http.StatusBadRequest, "invalid_amount"},
		"leg=long&to_distance_pct=100":         {http.StatusBadRequest, "invalid_distance"},
		"leg=both&amount=1":                    {http.StatusBadRequest, "invalid_leg"},
	} {
		rec := preview(query)
		if resp := decodeResponse(t, rec); rec.Code != want.status || resp.Error == nil || resp.Error.Code != want.code {
			t.Errorf("%s: %d %+v, want %d %s", query, rec.Code, resp.Error, want.status, want.code)
		}
	}
	p.LongMarginReadAt = &now
	rec := preview("leg=long&to_distance_pct=5")
	if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "already_there" {
		t.Errorf("nearer than it is: %+v", resp.Error)
	}
	if got := transfers.All(); len(got) != 0 {
		t.Errorf("a preview stored %v", got)
	}
}
