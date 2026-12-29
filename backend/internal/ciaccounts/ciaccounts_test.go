package ciaccounts

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestCredentialReadsEveryPartAndTrimsTheNewline(t *testing.T) {
	cred, ok := Credential("okx", env(map[string]string{
		"CI_OKX_API_KEY": "k\n", "CI_OKX_API_SECRET": "s\r\n", "CI_OKX_API_PASSPHRASE": "p",
	}))
	if !ok || cred.APIKey != "k" || cred.APISecret != "s" || cred.Passphrase != "p" || cred.ExchangeID != "okx" {
		t.Errorf("got %+v, %v", cred, ok)
	}
}

func TestCredentialIsIncompleteWithAPartMissing(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"no secret":     {"CI_BYBIT_API_KEY": "k"},
		"no key":        {"CI_BYBIT_API_SECRET": "s"},
		"empty":         {},
		"newline only":  {"CI_BYBIT_API_KEY": "\n", "CI_BYBIT_API_SECRET": "s"},
		"other venue's": {"CI_BINANCE_API_KEY": "k", "CI_BINANCE_API_SECRET": "s"},
	} {
		if _, ok := Credential("bybit", env(vars)); ok {
			t.Errorf("%s: reported complete", name)
		}
	}
	if _, ok := Credential("okx", env(map[string]string{"CI_OKX_API_KEY": "k", "CI_OKX_API_SECRET": "s"})); ok {
		t.Error("okx without a passphrase was reported complete")
	}
}

func TestKnown(t *testing.T) {
	for _, id := range Venues {
		if !Known(id) {
			t.Errorf("%s is listed but not known", id)
		}
	}
	if Known("gate") {
		t.Error("gate has no test account")
	}
}

func TestNarrowOnlyEverRemovesVenues(t *testing.T) {
	listed := []string{"bybit", "okx", "aster"}
	for only, want := range map[string][]string{
		"":                listed,
		"  ":              listed,
		"aster":           {"aster"},
		" aster , bybit ": {"bybit", "aster"},
		"okx,okx,":        {"okx"},
	} {
		got, err := Narrow(listed, only)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: got %v, %v; want %v", only, got, err, want)
		}
	}
	// A venue the run does not have, or none at all, must run nothing.
	for _, only := range []string{"binance", "aster,binance", "Aster", "all", ",", " , "} {
		if got, err := Narrow(listed, only); err == nil {
			t.Errorf("%q: was taken, as %v", only, got)
		}
	}
}

// The workflow and the commands must name the variable alike: a run whose
// venues were lost on the way would send its orders to every venue.
func TestTheWorkflowPassesTheVenuesInTheVariableThatIsRead(t *testing.T) {
	workflow, err := os.ReadFile("../../../.github/workflows/ci-private.yml")
	if err != nil {
		t.Fatal(err)
	}
	if want := OnlyEnv + "=${VENUES}"; !strings.Contains(string(workflow), want) {
		t.Errorf("ci-private.yml does not pass %q to the job", want)
	}
}
