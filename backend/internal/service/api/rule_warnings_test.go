package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

type fakeDistances struct {
	byUser map[string]domain.RuleWarningDistances
	err    error
}

func (f *fakeDistances) GetRuleWarningDistances(_ context.Context, userID string) (domain.RuleWarningDistances, error) {
	return f.byUser[userID], f.err
}

func (f *fakeDistances) SetRuleWarningDistances(_ context.Context, userID string, d domain.RuleWarningDistances) error {
	if f.err != nil {
		return f.err
	}
	f.byUser[userID] = d
	return nil
}

func newRuleWarningsHandler(f *fakeDistances) *Handler {
	h := newTestHandler(nil, nil)
	if f != nil {
		h.ruleWarnings = f
	}
	return h
}

func TestRuleWarningDistancesAreThoseOfTheSignedInUser(t *testing.T) {
	theirs := domain.RuleWarningDistances{SpreadPct: decimal.NewNullDecimal(dec("9"))}
	f := &fakeDistances{byUser: map[string]domain.RuleWarningDistances{"other": theirs}}
	h := newRuleWarningsHandler(f)

	got := data[domain.RuleWarningDistances](t, callInbox(h, "GET", "/v1/rule-warnings", ""))
	if got.Any() {
		t.Errorf("a user with none reads %+v", got)
	}
	rec := callInbox(h, "PUT", "/v1/rule-warnings", `{"funding_apr_pct":"5","spread_pct":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	got = data[domain.RuleWarningDistances](t, callInbox(h, "GET", "/v1/rule-warnings", ""))
	if !got.FundingAPRPct.Valid || !got.FundingAPRPct.Decimal.Equal(dec("5")) || got.SpreadPct.Valid {
		t.Errorf("read back %+v", got)
	}
	// A distance that is left out is none.
	callInbox(h, "PUT", "/v1/rule-warnings", `{"spread_pct":"0.05"}`)
	got = data[domain.RuleWarningDistances](t, callInbox(h, "GET", "/v1/rule-warnings", ""))
	if got.FundingAPRPct.Valid || !got.SpreadPct.Decimal.Equal(dec("0.05")) {
		t.Errorf("after leaving one out: %+v", got)
	}
	if d := f.byUser["other"]; !d.SpreadPct.Decimal.Equal(dec("9")) || d.FundingAPRPct.Valid {
		t.Errorf("another user's changed: %+v", d)
	}
}

func TestRuleWarningDistancesAreChecked(t *testing.T) {
	f := &fakeDistances{byUser: map[string]domain.RuleWarningDistances{}}
	h := newRuleWarningsHandler(f)
	for name, body := range map[string]string{
		"zero":           `{"funding_apr_pct":"0"}`,
		"negative":       `{"spread_pct":"-0.1"}`,
		"too far":        `{"funding_apr_pct":"1001"}`,
		"too wide":       `{"spread_pct":"101"}`,
		"not a number":   `{"spread_pct":"a lot"}`,
		"an other field": `{"spread":"1"}`,
		"not JSON":       `{`,
	} {
		if rec := callInbox(h, "PUT", "/v1/rule-warnings", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d: %s", name, rec.Code, rec.Body)
		}
	}
	if len(f.byUser) != 0 {
		t.Errorf("stored %+v", f.byUser)
	}
}

func TestRuleWarningsFail(t *testing.T) {
	for _, req := range [][2]string{{"GET", ""}, {"PUT", `{"spread_pct":"1"}`}} {
		if rec := callInbox(newRuleWarningsHandler(nil), req[0], "/v1/rule-warnings", req[1]); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with no store: status %d", req[0], rec.Code)
		}
		f := &fakeDistances{byUser: map[string]domain.RuleWarningDistances{}, err: errors.New("down")}
		if rec := callInbox(newRuleWarningsHandler(f), req[0], "/v1/rule-warnings", req[1]); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s with a failing store: status %d", req[0], rec.Code)
		}
	}
}
