package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
)

// fakeLevels is a store.LiquidationLevelStore.
type fakeLevels struct {
	byUser map[string]domain.LiquidationLevels
	err    error
}

func (f *fakeLevels) GetLiquidationLevels(_ context.Context, userID string) (*domain.LiquidationLevels, error) {
	if l, ok := f.byUser[userID]; ok {
		return &l, f.err
	}
	return nil, f.err
}

func (f *fakeLevels) SetLiquidationLevels(_ context.Context, userID string, l domain.LiquidationLevels) error {
	if f.err != nil {
		return f.err
	}
	f.byUser[userID] = l
	return nil
}

func newLevelsHandler(f *fakeLevels) *Handler {
	h := newTestHandler(nil, nil)
	if f != nil {
		h.liquidationLevels = f
	}
	return h
}

func TestLiquidationWarningLevelsAreThoseOfTheSignedInUser(t *testing.T) {
	theirs := domain.LiquidationLevels{WarnPct: dec("50"), UrgentPct: dec("40")}
	f := &fakeLevels{byUser: map[string]domain.LiquidationLevels{"other": theirs}}
	h := newLevelsHandler(f)

	got := data[domain.LiquidationLevelSettings](t, callInbox(h, "GET", "/v1/liquidation-warnings", ""))
	if !got.Default || !got.WarnPct.Equal(dec("30")) || !got.UrgentPct.Equal(dec("15")) {
		t.Errorf("a user with none reads %+v, want the defaults", got)
	}

	rec := callInbox(h, "PUT", "/v1/liquidation-warnings", `{"warn_pct":"22.5","urgent_pct":"9"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if set := data[domain.LiquidationLevelSettings](t, rec); set.Default || !set.WarnPct.Equal(dec("22.5")) {
		t.Errorf("answered %+v", set)
	}
	got = data[domain.LiquidationLevelSettings](t, callInbox(h, "GET", "/v1/liquidation-warnings", ""))
	if got.Default || !got.WarnPct.Equal(dec("22.5")) || !got.UrgentPct.Equal(dec("9")) {
		t.Errorf("read back %+v", got)
	}
	if l := f.byUser["other"]; !l.WarnPct.Equal(theirs.WarnPct) {
		t.Errorf("another user's levels changed: %+v", l)
	}
}

func TestLiquidationWarningLevelsThatCannotWorkAreRefused(t *testing.T) {
	f := &fakeLevels{byUser: map[string]domain.LiquidationLevels{}}
	h := newLevelsHandler(f)
	for body, want := range map[string]string{
		`{"warn_pct":"10","urgent_pct":"20"}`: "urgent_pct must not be over warn_pct",
		`{"warn_pct":"95","urgent_pct":"20"}`: "warn_pct must not be over 90",
		`{"warn_pct":"10","urgent_pct":"0"}`:  "urgent_pct must be over 0",
		`{"warn_pct":"10"}`:                   "decimal numbers",
		`{"warn_pct":10,"urgent_pct":5}`:      "invalid JSON",
		`not JSON`:                            "invalid JSON",
	} {
		rec := callInbox(h, "PUT", "/v1/liquidation-warnings", body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s, want 400 %q", body, rec.Code, rec.Body, want)
		}
	}
	if len(f.byUser) != 0 {
		t.Errorf("stored %v", f.byUser)
	}
}

func TestLiquidationWarningRoutesNeedASignInAndADatabase(t *testing.T) {
	for _, method := range []string{"GET", "PUT"} {
		rec := httptest.NewRecorder()
		newLevelsHandler(&fakeLevels{}).ServeHTTP(rec, httptest.NewRequest(method, "/v1/liquidation-warnings", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a sign-in: %d", method, rec.Code)
		}
		if rec := callInbox(newLevelsHandler(nil), method, "/v1/liquidation-warnings", `{}`); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s without a database: %d %s", method, rec.Code, rec.Body)
		}
	}
	broken := newLevelsHandler(&fakeLevels{err: errors.New("down")})
	if rec := callInbox(broken, "GET", "/v1/liquidation-warnings", ""); rec.Code != http.StatusInternalServerError {
		t.Errorf("a store that cannot be read: %d", rec.Code)
	}
}
