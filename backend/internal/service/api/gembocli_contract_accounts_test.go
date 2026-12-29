package api

// The gembo commands that read and write an account (issues #130 and #131),
// run as the built CLI against the real handlers. See gembocli_contract_test.go
// for why: a route, a field or a rule of the API that the CLI relies on changes
// here and not in front of an operator.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLICredentialsAgainstTheRealRoutes(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), &mockStore{})
	us := h.userStore.(*mockUserStore)
	srv := gemboServer(t, h)
	cli := func(stdin string, args ...string) cliRun { return runGembo(t, srv.URL, stdin, args...) }

	// A secret that reaches any output, or the API's reply, is a leak.
	const secret, passphrase = "contract-secret-DO-NOT-PRINT", "contract-pass-DO-NOT-PRINT"
	noSecrets := func(r cliRun) {
		t.Helper()
		for _, s := range []string{secret, passphrase} {
			if strings.Contains(r.stdout, s) || strings.Contains(r.stderr, s) {
				t.Errorf("a secret is in the output:\nstdout:\n%s\nstderr:\n%s", r.stdout, r.stderr)
			}
		}
	}

	t.Run("list shows the two stored accounts and nothing secret", func(t *testing.T) {
		r := cli("", "credentials", "list")
		r.want(t, 0, "cred-long", "bybit", "cred-short", "okx", "Bybit", "OKX", "********")
		noSecrets(r)
		for _, c := range oneJSON[[]map[string]any](t, cli("", "-json", "credentials", "list")) {
			for _, k := range []string{"id", "exchange_id", "title", "api_key", "is_default", "created_at"} {
				if _, ok := c[k]; !ok {
					t.Errorf("credential %v has no %q", c, k)
				}
			}
			for _, k := range []string{"api_secret", "passphrase"} {
				if _, ok := c[k]; ok {
					t.Errorf("the API served %q", k)
				}
			}
		}
	})

	// The CLI keeps its own list of the exchanges that take a key and which of
	// them want a passphrase. Every exchange the API takes must be one it can add.
	t.Run("add stores a credential for every exchange the API takes", func(t *testing.T) {
		names := make([]string, 0, len(exchangePassphraseRequired))
		for name := range exchangePassphraseRequired {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			key, secret := "KEY-"+name+"-0123456789", secret
			// These venues' pair is the main wallet's address and the API
			// wallet's private key, which the API checks.
			if walletCredentialChecks[name] != nil {
				key, secret = "0x0000000000000000000000000000000123456789", strings.Repeat("7", 64)
			}
			stdin := key + "\n" + secret + "\n"
			if exchangePassphraseRequired[name] {
				stdin += passphrase + "\n"
			}
			r := cli(stdin, "credentials", "add", "-exchange", name, "-title", "contract "+name, "-secrets-stdin")
			r.want(t, 0, "Stored credential", name, "contract "+name, "6789")
			noSecrets(r)
			if strings.Contains(r.stdout+r.stderr, secret) {
				t.Errorf("the secret is in the output of the add for %s", name)
			}
			if strings.Contains(r.stdout+r.stderr, key) {
				t.Errorf("the whole key is in the output of the add for %s", name)
			}

			us.mu.Lock()
			var got *domain.ExchangeCredential
			for _, c := range us.credsByUser["test-user-id"] {
				if c.ExchangeID == name && c.Title == "contract "+name {
					got = &c
				}
			}
			us.mu.Unlock()
			switch {
			case got == nil:
				t.Fatalf("no credential was stored for %s", name)
			case got.APIKey != key || got.APISecret != secret:
				t.Errorf("%s stored key %q and secret %q", name, got.APIKey, got.APISecret)
			case exchangePassphraseRequired[name] && got.Passphrase != passphrase:
				t.Errorf("%s stored passphrase %q, want the one given", name, got.Passphrase)
			case !exchangePassphraseRequired[name] && got.Passphrase != "":
				t.Errorf("%s stored a passphrase %q it does not take", name, got.Passphrase)
			}
		}
	})

	t.Run("a default flips the default of its exchange, and the list says so", func(t *testing.T) {
		cli(domainKey("bybit")+"\n"+secret+"\n", "credentials", "add", "-exchange", "bybit", "-title", "second bybit", "-default", "-secrets-stdin").want(t, 0, "the default of its exchange")
		defaults := map[string]bool{}
		for _, c := range oneJSON[[]map[string]any](t, cli("", "-json", "credentials", "list")) {
			if c["exchange_id"] == "bybit" {
				defaults[c["title"].(string)] = c["is_default"] == true
			}
		}
		if defaults["second bybit"] != true || defaults["Bybit"] != false {
			t.Errorf("bybit defaults = %v, want only the second one", defaults)
		}
	})

	t.Run("the API's refusal is shown, and says nothing of the secret", func(t *testing.T) {
		us.mu.Lock()
		before := len(us.credsByUser["test-user-id"])
		us.mu.Unlock()
		r := cli("MASKED****KEY\n"+secret+"\n", "credentials", "add", "-exchange", "bybit", "-title", "masked", "-secrets-stdin")
		r.want(t, 1, "invalid_credential", "masked")
		noSecrets(r)
		us.mu.Lock()
		defer us.mu.Unlock()
		if got := len(us.credsByUser["test-user-id"]); got != before {
			t.Errorf("credentials = %d, want %d: a refused one was stored", got, before)
		}
	})

	t.Run("a blank title is refused before anything is sent", func(t *testing.T) {
		cli(domainKey("bybit")+"\n"+secret+"\n", "credentials", "add", "-exchange", "bybit", "-title", " ", "-secrets-stdin").want(t, 2)
	})
}

// domainKey is a key long enough for the API to show its last four characters.
func domainKey(exchange string) string { return "KEY-" + exchange + "-ABCDEFGHIJ" }

func TestGemboCLIBalancesAgainstTheRealRoutes(t *testing.T) {
	now := time.Now().UTC()
	st := &mockStore{balances: []domain.Balance{
		{UserID: "test-user-id", CredentialID: "cred-long", ExchangeID: "bybit", Currency: "USDT", Free: dec("100"), Used: dec("5"), Total: dec("105"), UpdatedAt: now.Add(-5 * time.Second)},
		{UserID: "test-user-id", CredentialID: "cred-long", ExchangeID: "bybit", Currency: "BTC", UpdatedAt: now.Add(-5 * time.Second)},
		{UserID: "test-user-id", CredentialID: "cred-short", ExchangeID: "okx", Currency: "USDT", Free: dec("50"), Total: dec("50"), UpdatedAt: now.Add(-time.Hour)},
		{UserID: "someone-else", CredentialID: "cred-x", ExchangeID: "bybit", Currency: "USDT", Total: dec("9999"), UpdatedAt: now},
	}}
	h := newTestHandler(newMockPositionStore(), st)
	h.registry.Register(&staticExchange{id: "bybit"})
	h.registry.Register(&staticExchange{id: "okx"})
	srv := gemboServer(t, h)
	cli := func(args ...string) cliRun { return runGembo(t, srv.URL, "", args...) }

	t.Run("every exchange, with the stale reading marked and exit 1", func(t *testing.T) {
		r := cli("balances")
		r.want(t, 1, "bybit", "cred-long", "USDT", "100", "105", "s ago", "okx", "cred-short", "1h 0m ago STALE", "1 of 3 balance reading(s) are older than 2m0s", "1 balance(s) of zero hidden")
		if strings.Contains(r.stdout, "9999") {
			t.Errorf("another user's balance is shown:\n%s", r.stdout)
		}
	})

	t.Run("one exchange, fresh, exits 0", func(t *testing.T) {
		r := cli("balances", "-exchange", "bybit")
		r.want(t, 0, "bybit", "105")
		if strings.Contains(r.stdout, "okx") {
			t.Errorf("another exchange is shown:\n%s", r.stdout)
		}
		cli("balances", "-exchange", "bybit", "-all").want(t, 0, "BTC")
	})

	t.Run("a limit that fits the old reading exits 0", func(t *testing.T) {
		cli("balances", "-stale-after", "2h").want(t, 0, "okx")
	})

	t.Run("an exchange the API does not have is its error", func(t *testing.T) {
		cli("balances", "-exchange", "nope").want(t, 1, "not_found")
	})

	t.Run("json is the API's balances, every row", func(t *testing.T) {
		r := cli("-json", "balances")
		r.want(t, 1)
		rows := oneJSON[[]map[string]any](t, r)
		if len(rows) != 3 {
			t.Fatalf("rows = %d, want the 3 of this user, the zero one too", len(rows))
		}
		for _, row := range rows {
			for _, k := range []string{"credential_id", "exchange_id", "currency", "free", "used", "total", "updated_at"} {
				if _, ok := row[k]; !ok {
					t.Errorf("balance %v has no %q", row, k)
				}
			}
		}
	})
}
