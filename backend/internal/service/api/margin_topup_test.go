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

// Automatic margin top-up (issue #377): what the API stores and refuses.

func topUpHandler(t *testing.T) (*Handler, *mockPositionStore, *storetest.MarginTopUps, *storetest.MarginTransfers,
	*domain.Position) {
	t.Helper()
	h, ps, transfers, p := marginHandler(t)
	tops := &storetest.MarginTopUps{Transfers: transfers}
	h.marginTopUps = tops
	return h, ps, tops, transfers, p
}

func topUpCall(t *testing.T, h *Handler, method, body string, status int) (domain.MarginTopUpSettings, string, string) {
	t.Helper()
	req := newAuthRequest(method, "/v1/positions/p1/margin/auto", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("%s %s: status = %d, want %d: %s", method, body, rec.Code, status, rec.Body.String())
	}
	resp := decodeResponse(t, rec)
	if resp.Error != nil {
		return domain.MarginTopUpSettings{}, resp.Error.Code, resp.Error.Message
	}
	raw, err := json.Marshal(resp.Data)
	if err != nil {
		t.Fatal(err)
	}
	var out domain.MarginTopUpSettings
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out, "", ""
}

func TestTopUpIsSwitchedOnChangedAndOff(t *testing.T) {
	h, ps, _, _, _ := topUpHandler(t)

	got, _, _ := topUpCall(t, h, "GET", "", http.StatusOK)
	if got.Enabled || got.TriggerPct.Valid || len(got.Legs) != 2 || !got.Legs[0].Covered {
		t.Errorf("before = %+v", got)
	}
	// The defaults, with no levels named.
	got, _, _ = topUpCall(t, h, "PUT", "", http.StatusOK)
	if !got.Enabled || !got.TriggerPct.Decimal.Equal(dec("20")) || !got.TargetPct.Decimal.Equal(dec("35")) ||
		got.SetAt == nil {
		t.Errorf("on = %+v", got)
	}
	// A level not named is kept.
	got, _, _ = topUpCall(t, h, "PUT", `{"target_pct":"40"}`, http.StatusOK)
	if !got.TriggerPct.Decimal.Equal(dec("20")) || !got.TargetPct.Decimal.Equal(dec("40")) {
		t.Errorf("changed = %+v", got)
	}
	got, _, _ = topUpCall(t, h, "DELETE", "", http.StatusOK)
	if got.Enabled {
		t.Errorf("off = %+v", got)
	}
	// Off again records nothing more.
	topUpCall(t, h, "DELETE", "", http.StatusOK)
	var on, off int
	for _, e := range ps.events {
		if e.Kind != domain.EventMarginTopUpSet {
			t.Errorf("event %s", e.Kind)
		}
		if strings.Contains(string(e.Payload), `"enabled":true`) {
			on++
		} else {
			off++
		}
	}
	if on != 2 || off != 1 {
		t.Errorf("events: %d on, %d off", on, off)
	}
}

func TestTopUpRefusesWhatCouldNotWork(t *testing.T) {
	h, _, tops, _, p := topUpHandler(t)
	for _, body := range []string{`{"trigger_pct":"0"}`, `{"trigger_pct":"40","target_pct":"30"}`,
		`{"target_pct":"95"}`, `{"trigger_pct":"abc"}`} {
		if _, code, _ := topUpCall(t, h, "PUT", body, http.StatusBadRequest); code != "invalid_levels" {
			t.Errorf("%s: %s", body, code)
		}
	}
	p.LongMarginMode, p.ShortMarginMode = "cross", "cross"
	if _, code, _ := topUpCall(t, h, "PUT", "", http.StatusConflict); code != "cross_margin" {
		t.Errorf("cross: %s", code)
	}
	// One isolated leg is enough, and the other says why it is not covered.
	p.ShortMarginMode = ""
	got, _, _ := topUpCall(t, h, "PUT", "", http.StatusOK)
	if got.Legs[0].Covered || got.Legs[0].Reason != domain.TopUpCrossMargin || !got.Legs[1].Covered {
		t.Errorf("legs = %+v", got.Legs)
	}
	p.Status = domain.PositionStatusClosing
	if _, code, _ := topUpCall(t, h, "PUT", "", http.StatusConflict); code != "invalid_status" {
		t.Errorf("closing: %s", code)
	}
	// Switching off works whatever the position is doing.
	topUpCall(t, h, "DELETE", "", http.StatusOK)
	if m, _ := tops.GetMarginTopUp(t.Context(), "test-user-id", "p1"); m != nil {
		t.Errorf("stored %+v", m)
	}
}

// A leg under the trigger already would be topped up at once, so the user says
// so first.
func TestTopUpOfALegThatIsUnderItsTriggerIsAccepted(t *testing.T) {
	h, _, tops, _, p := topUpHandler(t)
	now := time.Now().UTC()
	p.LongMarkPrice, p.LongLiquidationPrice, p.LongMarginReadAt = dec("61000"), dec("55000"), &now
	p.LongCollateral, p.LongMaintenanceMargin, p.LongNotional = dec("3000"), dec("150"), dec("30500")

	_, code, msg := topUpCall(t, h, "PUT", "", http.StatusConflict)
	if code != "trigger_met" || !strings.Contains(msg, "long leg") || !strings.Contains(msg, "accept_met") ||
		!strings.Contains(msg, "about") {
		t.Fatalf("%s: %s", code, msg)
	}
	if m, _ := tops.GetMarginTopUp(t.Context(), "test-user-id", "p1"); m != nil {
		t.Errorf("stored %+v", m)
	}
	if got, _, _ := topUpCall(t, h, "PUT", `{"accept_met":true}`, http.StatusOK); !got.Enabled {
		t.Errorf("accepted = %+v", got)
	}
}

func TestTopUpAfterAnUnknownTransferNamesIt(t *testing.T) {
	h, _, _, transfers, _ := topUpHandler(t)
	transfers.Add(domain.MarginTransfer{
		ID: "lost", UserID: "test-user-id", PositionID: "p1", Leg: "long", Coin: "USDT", Amount: dec("5"),
		State: domain.MarginTransferUnknown,
	})
	if _, code, msg := topUpCall(t, h, "PUT", "", http.StatusConflict); code != "margin_transfer_unknown" ||
		!strings.Contains(msg, "lost") {
		t.Errorf("%s: %s", code, msg)
	}
	topUpCall(t, h, "PUT", `{"after_unknown":["lost"]}`, http.StatusOK)
}

func TestTopUpNeedsADatabase(t *testing.T) {
	h, _, _, _ := marginHandler(t)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if _, code, _ := topUpCall(t, h, method, "", http.StatusServiceUnavailable); code != "margin_top_up_unavailable" {
			t.Errorf("%s: %s", method, code)
		}
	}
}
