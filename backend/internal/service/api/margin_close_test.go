package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

// Closing a position before a leg is liquidated (issue #379): what the API
// stores and refuses.

func marginCloseHandler(t *testing.T) (*Handler, *mockPositionStore, *storetest.MarginCloses, *domain.Position) {
	t.Helper()
	h, ps, _, p := marginHandler(t)
	closes := &storetest.MarginCloses{}
	h.marginCloses = closes
	return h, ps, closes, p
}

func marginCloseCall(t *testing.T, h *Handler, method, body string, status int) (domain.MarginCloseSettings, string, string) {
	t.Helper()
	req := newAuthRequest(method, "/v1/positions/p1/margin/close", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("%s %s: status = %d, want %d: %s", method, body, rec.Code, status, rec.Body.String())
	}
	resp := decodeResponse(t, rec)
	if resp.Error != nil {
		return domain.MarginCloseSettings{}, resp.Error.Code, resp.Error.Message
	}
	raw, err := json.Marshal(resp.Data)
	if err != nil {
		t.Fatal(err)
	}
	var out domain.MarginCloseSettings
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out, "", ""
}

func TestClosingInTimeIsSwitchedOnChangedAndOff(t *testing.T) {
	h, ps, _, _ := marginCloseHandler(t)

	got, _, _ := marginCloseCall(t, h, "GET", "", http.StatusOK)
	if got.Enabled || got.ClosePct.Valid || got.PositionID != "p1" {
		t.Errorf("before = %+v", got)
	}
	// The default, with no level named.
	got, _, _ = marginCloseCall(t, h, "PUT", "", http.StatusOK)
	if !got.Enabled || !got.ClosePct.Decimal.Equal(dec("8")) || got.SetAt == nil {
		t.Errorf("on = %+v", got)
	}
	got, _, _ = marginCloseCall(t, h, "PUT", `{"close_pct":"6.5"}`, http.StatusOK)
	if !got.ClosePct.Decimal.Equal(dec("6.5")) {
		t.Errorf("changed = %+v", got)
	}
	// A level not named is kept.
	got, _, _ = marginCloseCall(t, h, "PUT", "", http.StatusOK)
	if !got.ClosePct.Decimal.Equal(dec("6.5")) {
		t.Errorf("kept = %+v", got)
	}
	got, _, _ = marginCloseCall(t, h, "DELETE", "", http.StatusOK)
	if got.Enabled {
		t.Errorf("off = %+v", got)
	}
	// Off again records nothing more.
	marginCloseCall(t, h, "DELETE", "", http.StatusOK)
	var on, off int
	for _, e := range ps.events {
		if e.Kind != domain.EventMarginCloseSet {
			t.Errorf("event %s", e.Kind)
		}
		if strings.Contains(string(e.Payload), `"enabled":true`) {
			on++
		} else {
			off++
		}
	}
	if on != 3 || off != 1 {
		t.Errorf("events: %d on, %d off", on, off)
	}
}

func TestClosingInTimeRefusesWhatCouldNotWork(t *testing.T) {
	h, _, closes, p := marginCloseHandler(t)
	for _, body := range []string{`{"close_pct":"0"}`, `{"close_pct":"-1"}`, `{"close_pct":"91"}`, `{"close_pct":"abc"}`} {
		if _, code, _ := marginCloseCall(t, h, "PUT", body, http.StatusBadRequest); code != "invalid_levels" {
			t.Errorf("%s: %s", body, code)
		}
	}
	// One leg is never closed by itself, so it is not offered.
	p.ShortFilledBaseQty = dec("0")
	if _, code, _ := marginCloseCall(t, h, "PUT", "", http.StatusConflict); code != "one_leg" {
		t.Errorf("one leg: %s", code)
	}
	p.ShortFilledBaseQty = dec("0.5")
	// A leg on cross margin is closed as any: the level is all it takes.
	p.LongMarginMode, p.ShortMarginMode = "cross", "cross"
	marginCloseCall(t, h, "PUT", "", http.StatusOK)
	p.Status = domain.PositionStatusClosing
	if _, code, _ := marginCloseCall(t, h, "PUT", "", http.StatusConflict); code != "invalid_status" {
		t.Errorf("closing: %s", code)
	}
	// Switching off works whatever the position is doing.
	marginCloseCall(t, h, "DELETE", "", http.StatusOK)
	if m, _ := closes.GetMarginClose(t.Context(), "test-user-id", "p1"); m != nil {
		t.Errorf("stored %+v", m)
	}
}

// A leg at the level already would close the position at once, so the user says
// so first.
func TestClosingInTimeOfALegThatIsAtItsLevelIsAccepted(t *testing.T) {
	h, _, closes, p := marginCloseHandler(t)
	now := time.Now().UTC()
	p.LongMarkPrice, p.LongLiquidationPrice, p.LongMarginReadAt = dec("61000"), dec("57000"), &now
	p.LongCollateral, p.LongMaintenanceMargin, p.LongNotional = dec("3000"), dec("150"), dec("30500")

	_, code, msg := marginCloseCall(t, h, "PUT", "", http.StatusConflict)
	if code != "close_met" || !strings.Contains(msg, "long leg") || !strings.Contains(msg, "accept_met") {
		t.Fatalf("%s: %s", code, msg)
	}
	if m, _ := closes.GetMarginClose(t.Context(), "test-user-id", "p1"); m != nil {
		t.Errorf("stored %+v", m)
	}
	if got, _, _ := marginCloseCall(t, h, "PUT", `{"accept_met":true}`, http.StatusOK); !got.Enabled {
		t.Errorf("accepted = %+v", got)
	}
}

// A leg is topped up before its position is closed, whichever is switched on
// first.
func TestTheCloseLevelIsUnderTheTopUpTrigger(t *testing.T) {
	h, _, _, _ := marginCloseHandler(t)
	h.marginTopUps = &storetest.MarginTopUps{}

	topUpCall(t, h, "PUT", `{"trigger_pct":"20","target_pct":"35"}`, http.StatusOK)
	for _, body := range []string{`{"close_pct":"20"}`, `{"close_pct":"25"}`} {
		if _, code, _ := marginCloseCall(t, h, "PUT", body, http.StatusBadRequest); code != "invalid_levels" {
			t.Errorf("%s: %s", body, code)
		}
	}
	marginCloseCall(t, h, "PUT", `{"close_pct":"10"}`, http.StatusOK)
	for _, body := range []string{`{"trigger_pct":"10"}`, `{"trigger_pct":"9"}`} {
		if _, code, _ := topUpCall(t, h, "PUT", body, http.StatusBadRequest); code != "invalid_levels" {
			t.Errorf("%s: %s", body, code)
		}
	}
	topUpCall(t, h, "PUT", `{"trigger_pct":"11"}`, http.StatusOK)
}

func TestClosingInTimeNeedsADatabase(t *testing.T) {
	h, _, _, _ := marginHandler(t)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if _, code, _ := marginCloseCall(t, h, method, "", http.StatusServiceUnavailable); code != "margin_close_unavailable" {
			t.Errorf("%s: %s", method, code)
		}
	}
}
