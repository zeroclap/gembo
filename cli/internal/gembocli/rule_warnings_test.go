package gembocli

import (
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

const (
	getDistancesRoute = "GET /v1/rule-warnings"
	setDistancesRoute = "PUT /v1/rule-warnings"
)

// distances is a reply: an empty text is null.
func distances(funding, spread string) RuleWarningDistances {
	of := func(s string) decimal.NullDecimal {
		if s == "" {
			return decimal.NullDecimal{}
		}
		return decimal.NewNullDecimal(decimal.RequireFromString(s))
	}
	return RuleWarningDistances{FundingAPRPct: of(funding), SpreadPct: of(spread)}
}

func TestRuleWarningsShowsTheDistances(t *testing.T) {
	f := newFakeAPI(t)
	f.onData(getDistancesRoute, http.StatusOK, distances("", ""))
	r := f.run("", "notifications", "rule-warnings")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "none, so you are not told", "-funding and -spread")

	f = newFakeAPI(t)
	f.onData(getDistancesRoute, http.StatusOK, distances("5", "0.05"))
	r = f.run("", "notifications", "rule-warnings")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "funding within 5 points of APR", "spread within 0.05 points")

	f = newFakeAPI(t)
	f.onData(getDistancesRoute, http.StatusOK, distances("", "0.05"))
	r = f.run("", "notifications", "rule-warnings")
	mustContain(t, "stdout", r.stdout, "spread within 0.05 points")
	mustNotContain(t, "stdout", r.stdout, "funding within")
}

func TestRuleWarningsSetsBothDistances(t *testing.T) {
	for _, tt := range []struct {
		name  string
		args  []string
		body  string
		reads int
	}{
		{"both", []string{"-funding", "8", "-spread", "0.1%"}, `{"funding_apr_pct":"8","spread_pct":"0.1"}`, 0},
		{"the funding alone", []string{"-funding", "12"}, `{"funding_apr_pct":"12","spread_pct":"0.05"}`, 1},
		{"the spread alone", []string{"-spread", "0.2"}, `{"funding_apr_pct":"5","spread_pct":"0.2"}`, 1},
		{"one off", []string{"-funding", "off"}, `{"funding_apr_pct":null,"spread_pct":"0.05"}`, 1},
		{"both off", []string{"-funding", "OFF", "-spread", "off"}, `{"funding_apr_pct":null,"spread_pct":null}`, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeAPI(t)
			f.onData(getDistancesRoute, http.StatusOK, distances("5", "0.05"))
			f.onData(setDistancesRoute, http.StatusOK, distances("8", "0.1"))
			r := f.run("", append([]string{"notifications", "rule-warnings"}, tt.args...)...)
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, "Set rule warnings on")
			asked := f.asked()
			if len(asked) != tt.reads+1 {
				t.Fatalf("asked %d times, want %d", len(asked), tt.reads+1)
			}
			if got := strings.TrimSpace(string(asked[len(asked)-1].Body)); got != tt.body {
				t.Errorf("sent %s, want %s", got, tt.body)
			}
		})
	}
}

func TestRuleWarningsRefusesWhatIsNotANumber(t *testing.T) {
	for _, args := range [][]string{
		{"-funding", "a little"},
		{"-spread", ""},
		{"5"},
	} {
		f := newFakeAPI(t)
		r := f.run("", append([]string{"notifications", "rule-warnings"}, args...)...)
		wantCode(t, r, 2)
		if n := len(f.asked()); n != 0 {
			t.Errorf("%v: asked the API %d times", args, n)
		}
	}
}
