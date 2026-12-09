package ciaccounts

import "testing"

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
