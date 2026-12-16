package api

// What each request of an operator records on the deal (issue #210).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

func callDeal(h *Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := newAuthRequest(method, path, nil)
	req.Header.Set("User-Agent", "gembo/test")
	h.ServeHTTP(rec, req)
	return rec
}

func wantKinds(t *testing.T, ps *mockPositionStore, want ...domain.DealEventKind) {
	t.Helper()
	if got := ps.kinds(); !slices.Equal(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
}

// createdPosition reads the position of a 201.
func createdPosition(t *testing.T, rec *httptest.ResponseRecorder) domain.Position {
	t.Helper()
	var out struct {
		Data domain.Position `json:"data"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	return out.Data
}

func payloadOf[T any](t *testing.T, ps *mockPositionStore, i int) T {
	t.Helper()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var out T
	if err := json.Unmarshal(ps.events[i].Payload, &out); err != nil {
		t.Fatalf("event %d: %v: %s", i, err, ps.events[i].Payload)
	}
	return out
}

func TestACreateMakesADealWithWhatWasAccepted(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)

	p := createdPosition(t, postCreate(t, h, qty("0.5")))
	rec, err := ps.ReadDeal(context.Background(), "test-user-id", p.ID)
	if err != nil || rec == nil || rec.Deal.ID != p.DealID {
		t.Fatalf("deal %+v, %v; position %s of deal %s", rec, err, p.ID, p.DealID)
	}
	d := &rec.Deal
	if d.OpportunityKey != "funding|"+sizedBTC+"|bybit|okx" || d.Origin != domain.DealOriginOperator ||
		d.OfferAtCreate.Absent != domain.OfferGone || d.CreatedBy.Kind != domain.ActorOperator ||
		d.CreatedBy.UserID != "test-user-id" || d.CreatedBy.TokenID == "" || d.Bounds != nil {
		t.Errorf("deal %+v, actor %+v", d, d.CreatedBy)
	}
	var req domain.DealRequest
	if err := json.Unmarshal(d.Request, &req); err != nil || req.LongCredentialID != "cred-long" ||
		!req.RequestedSize.Equal(dec("0.5")) {
		t.Errorf("request %s, %v", d.Request, err)
	}
	wantKinds(t, ps, domain.EventCreated)
	if created := payloadOf[domain.CreatedEvent](t, ps, 0); created.Absent != domain.OfferGone {
		t.Errorf("created %+v", created)
	}
}

// A request that position-manager did not get leaves a cancelled deal.
func TestAnOpenThatIsNotAskedForCancelsItsDeal(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	h.signals = &fakeSignaler{}

	wantUnavailable(t, postCreate(t, h, qty("0.5")))

	wantKinds(t, ps, domain.EventCreated, domain.EventCancelled)
	if got := payloadOf[domain.CancelledEvent](t, ps, 1); got.Reason != domain.CancelledNotDelivered {
		t.Errorf("cancelled %+v", got)
	}
}

func TestADeleteCancelsItsDeal(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	openPositionFor(ps).Status = domain.PositionStatusPending

	if rec := callDeal(h, "DELETE", "/v1/positions/p1"); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	wantKinds(t, ps, domain.EventCancelled)
	if got := ps.events[0].Actor; got.Kind != domain.ActorOperator || got.Client != "gembo/test" {
		t.Errorf("actor %+v", got)
	}
}

// The close is asked for first, and what the market showed is read after.
func TestAnOperatorsCloseRecordsItsExit(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	openPositionFor(ps)
	st := h.store.(*mockStore)
	spreadBooks(st, time.Second)
	signals := &fakeSignaler{listeners: 1}
	signals.during = func(context.Context) {
		if got := ps.kinds(); !slices.Equal(got, []domain.DealEventKind{domain.EventCloseRequested}) {
			t.Errorf("events as position-manager is asked: %v", got)
		}
	}
	h.signals = signals

	if rec := callDeal(h, "POST", "/v1/positions/p1/close"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	wantKinds(t, ps, domain.EventCloseRequested, domain.EventExitSnapshot)
	requested := payloadOf[domain.CloseRequestedEvent](t, ps, 0)
	if requested.Reason != domain.CloseReasonNormal || requested.Exit != nil {
		t.Errorf("requested %+v", requested)
	}
	exit := payloadOf[domain.ExitSnapshot](t, ps, 1)
	if exit.Source != domain.ExitRedisAfterSignal || !exit.ExitSpreadPct.Valid || len(exit.Quotes) != 2 ||
		exit.Offer == nil || exit.Offer.Absent != domain.OfferGone {
		t.Errorf("exit %+v", exit)
	}
}

// failingReads is a store whose market reads fail.
type failingReads struct{ *mockStore }

func (failingReads) GetTicker(context.Context, string, string) (*domain.Ticker, error) {
	return nil, errors.New("redis down")
}

func (failingReads) GetArbitrage(context.Context, domain.ArbitrageType, string, string, string) (*domain.Arbitrage, error) {
	return nil, errors.New("redis down")
}

// What cannot be read is said to be missing, and the close goes through.
func TestAnExitThatCannotBeReadHoldsNothingBack(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	openPositionFor(ps)
	h.store = failingReads{h.store.(*mockStore)}

	if rec := callDeal(h, "POST", "/v1/positions/p1/close"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}

	exit := payloadOf[domain.ExitSnapshot](t, ps, 1)
	if exit.Source != domain.ExitUnavailable || exit.Unavailable == "" || exit.ExitSpreadPct.Valid ||
		exit.Offer.Absent != domain.OfferLookupFailed {
		t.Errorf("exit %+v", exit)
	}
}

// A close that position-manager did not get is withdrawn, and said.
func TestACloseThatIsNotAskedForIsOnTheDeal(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	openPositionFor(ps)
	h.signals = &fakeSignaler{}

	wantUnavailable(t, callDeal(h, "POST", "/v1/positions/p1/close"))

	wantKinds(t, ps, domain.EventCloseRequested, domain.EventCloseNotSent)
}

func TestSizeAndMarginRequestsAreOnTheDeal(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	openPositionFor(ps)

	if rec := postAdjust(t, h, "reduce", "0.01"); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := postMargin(h, `{"leg":"short","amount":"200"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	wantKinds(t, ps, domain.EventSizeRequested, domain.EventMarginRequest)
	if size := payloadOf[domain.SizeEvent](t, ps, 0); size.Action != "reduce" || !size.BaseQty.Equal(dec("0.01")) {
		t.Errorf("size %+v", size)
	}

	// A request that is not passed on records nothing: nothing was asked.
	h.signals = &fakeSignaler{}
	wantUnavailable(t, postAdjust(t, h, "reduce", "0.01"))
	wantKinds(t, ps, domain.EventSizeRequested, domain.EventMarginRequest)
}

func TestTheDealRouteTakesAnIDAndShowsOnlyTheUsersOwn(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	p := createdPosition(t, postCreate(t, h, qty("0.5")))

	rec := callDeal(h, "GET", "/v1/deals/"+p.DealID)
	got := data[domain.DealTrace](t, rec)
	if got.Deal.ID != p.DealID || len(got.Events) != 1 {
		t.Errorf("deal %+v", got)
	}
	for _, id := range []string{"00000000-0000-4000-8000-000000009999", "not-an-id"} {
		if rec := callDeal(h, "GET", "/v1/deals/"+id); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404: %s", id, rec.Code, rec.Body.String())
		}
	}
	ps.deals[p.DealID].UserID = "someone-else"
	if rec := callDeal(h, "GET", "/v1/deals/"+p.DealID); rec.Code != http.StatusNotFound {
		t.Errorf("another user's deal: status = %d", rec.Code)
	}
}

func TestTheDealListAndReportAreOfTheUsersDealsInTheDaysAsked(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	p := createdPosition(t, postCreate(t, h, qty("0.5")))
	ps.deals[p.DealID].CreatedAt = time.Date(2026, 3, 10, 23, 59, 0, 0, time.UTC)

	listed := func(query string) []domain.DealSummary {
		t.Helper()
		rec := callDeal(h, "GET", "/v1/deals"+query)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", query, rec.Code, rec.Body.String())
		}
		return data[[]domain.DealSummary](t, rec)
	}
	for query, want := range map[string]int{
		"": 1, "?from=2026-03-10&to=2026-03-10": 1, "?from=2026-03-11": 0, "?to=2026-03-09": 0,
		"?state=entering": 1, "?state=closed,failed": 0, "?state=closed&state=entering": 1,
		"?strategy=funding": 1, "?strategy=spread": 0,
	} {
		if got := listed(query); len(got) != want {
			t.Errorf("%q: %d deals, want %d", query, len(got), want)
		}
	}
	if got := listed("")[0]; got.ID != p.DealID || got.Symbol != p.Symbol || got.NoEdge == nil || got.Net.Valid {
		t.Errorf("summary %+v", got)
	}

	rec := callDeal(h, "GET", "/v1/deals/report?from=2026-03-10&strategy=funding")
	report := data[domain.DealReport](t, rec)
	if report.By != domain.DealsByStrategy || report.From != "2026-03-10" || report.Total.Deals != 1 ||
		len(report.LeftOut) != 1 || report.LeftOut[0].Reason != domain.NoEdgeNotClosed {
		t.Errorf("report %+v", report)
	}
	// The report reads the events its figures are taken from.
	if last := ps.filters[len(ps.filters)-1]; !slices.Contains(last.EventKinds, domain.EventCloseRequested) {
		t.Errorf("filter %+v", last)
	}

	for path, code := range map[string]string{
		"/v1/deals?state=open":                    "invalid_state",
		"/v1/deals?strategy=carry":                "invalid_strategy",
		"/v1/deals?from=yesterday":                "invalid_day",
		"/v1/deals?from=2026-03-02&to=2026-03-01": "invalid_day",
		"/v1/deals/report?by=pair":                "invalid_by",
		"/v1/deals/report?strategy=carry":         "invalid_strategy",
		"/v1/deals/report?to=2026-3-1":            "invalid_day",
	} {
		rec := callDeal(h, "GET", path)
		if rec.Code != http.StatusBadRequest || decodeResponse(t, rec).Error.Code != code {
			t.Errorf("%s: status = %d: %s, want %s", path, rec.Code, rec.Body.String(), code)
		}
	}

	ps.deals[p.DealID].UserID = "someone-else"
	if got := listed(""); len(got) != 0 {
		t.Errorf("another user's deals: %+v", got)
	}
}
