package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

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
