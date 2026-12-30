package gembocli

import (
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

const (
	getLevelsRoute = "GET /v1/liquidation-warnings"
	setLevelsRoute = "PUT /v1/liquidation-warnings"
)

func levels(warn, urgent string, isDefault bool) LiquidationLevelSettings {
	return LiquidationLevelSettings{Default: isDefault, LiquidationLevels: LiquidationLevels{
		WarnPct: decimal.RequireFromString(warn), UrgentPct: decimal.RequireFromString(urgent)}}
}

func TestLiquidationWarningsShowsTheLevels(t *testing.T) {
	f := newFakeAPI(t)
	f.onData(getLevelsRoute, http.StatusOK, levels("30", "15", true))
	r := f.run("", "notifications", "liquidation-warnings")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "warn at 30% and under", "urgent at 15% and under",
		"the levels everyone starts with", "more than 2x")

	f = newFakeAPI(t)
	f.onData(getLevelsRoute, http.StatusOK, levels("22.5", "9", false))
	r = f.run("", "notifications", "liquidation-warnings")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "warn at 22.5% and under", "urgent at 9%")
	mustNotContain(t, "stdout", r.stdout, "starts with")
}

func TestLiquidationWarningsSetsBothLevels(t *testing.T) {
	for _, tt := range []struct {
		name  string
		args  []string
		body  string
		reads int
	}{
		{"both", []string{"-warn", "25", "-urgent", "10%"}, `{"warn_pct":"25","urgent_pct":"10"}`, 0},
		{"the warning alone", []string{"-warn", "40"}, `{"warn_pct":"40","urgent_pct":"9"}`, 1},
		{"the urgent one alone", []string{"-urgent", "7.5"}, `{"warn_pct":"22","urgent_pct":"7.5"}`, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeAPI(t)
			f.onData(getLevelsRoute, http.StatusOK, levels("22", "9", false))
			f.onData(setLevelsRoute, http.StatusOK, levels("40", "9", false))
			r := f.run("", append([]string{"notifications", "liquidation-warnings"}, tt.args...)...)
			wantCode(t, r, 0)
			mustContain(t, "stdout", r.stdout, "Set liquidation warnings on")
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

func TestLiquidationWarningsRefusesWhatIsNotANumber(t *testing.T) {
	for _, args := range [][]string{
		{"-warn", "a lot"},
		{"-urgent", ""},
		{"30"},
	} {
		f := newFakeAPI(t)
		r := f.run("", append([]string{"notifications", "liquidation-warnings"}, args...)...)
		wantCode(t, r, 2)
		if n := len(f.asked()); n != 0 {
			t.Errorf("%v: asked the API %d times", args, n)
		}
	}
}
