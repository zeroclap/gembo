package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testKey        = "AKIAFAKEKEY1234567890"
	testSecret     = "s3cr3t-value-DO-NOT-PRINT"
	testPassphrase = "pass-phrase-XYZ-DO-NOT-PRINT"
)

var testSecrets = []string{testKey, testSecret, testPassphrase}

// credentialsAPI is a fake API that stores what it is sent, and says what it
// stored the way the real one does: with the key masked and no secret.
func credentialsAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.on("POST /v1/account/credentials", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		key, _ := req["api_key"].(string)
		exchange, _ := req["exchange_id"].(string)
		title, _ := req["title"].(string)
		isDefault, _ := req["is_default"].(bool)
		reply(w, http.StatusCreated, Credential{ID: "cred-new", ExchangeID: exchange, Title: title, APIKey: "********" + key[len(key)-4:], IsDefault: isDefault, CreatedAt: apiNow})
	})
	return f
}

// assertNoSecret fails when any of the secrets is in text.
func assertNoSecret(t *testing.T, what, text string) {
	t.Helper()
	mustNotContain(t, what, text, testSecrets...)
}

// dirHoldsNoSecret fails when any file under dir holds one of the secrets.
func dirHoldsNoSecret(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, s := range testSecrets {
			if bytes.Contains(raw, []byte(s)) {
				t.Errorf("%s holds a secret", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// terminal is a run on a terminal: it answers each hidden read with the next
// secret, and keeps what had been written to stderr at the time of each read, so
// that a test can say what the operator had been told before being asked.
type terminal struct {
	secrets []string
	reads   int
	seen    []string
	fail    error
}

func (f *fakeAPI) runOnTerminal(dir string, term *terminal, args ...string) result {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), f.against(args...), Process{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(k string) string { return map[string]string{envConfigDir: dir}[k] },
		ReadPassword: func() (string, error) {
			term.seen = append(term.seen, stderr.String())
			term.reads++
			if term.fail != nil {
				return "", term.fail
			}
			if term.reads > len(term.secrets) {
				return "", errors.New("more secrets asked for than the test gave")
			}
			return term.secrets[term.reads-1], nil
		},
	})
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func TestCredentialsListShowsWhatIsStored(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/account/credentials", http.StatusOK, []Credential{
		{ID: "cred-1", ExchangeID: "bybit", Title: "Bybit main", APIKey: "********7890", IsDefault: true, CreatedAt: apiNow},
		{ID: "cred-2", ExchangeID: "okx", Title: "OKX main", APIKey: "********abcd", CreatedAt: apiNow},
	})
	r := f.run("", "credentials", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "ID", "EXCHANGE", "TITLE", "KEY", "DEFAULT",
		"cred-1", "bybit", "Bybit main", "********7890", "yes",
		"cred-2", "okx", "OKX main", "********abcd", "no")
	if got := f.askedFor("GET", "/v1/account/credentials"); len(got) != 1 {
		t.Fatalf("requests = %+v, want one list", f.asked())
	}
}

func TestCredentialsListOfNoneSaysHowToAdd(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/account/credentials", http.StatusOK, []Credential{})
	r := f.run("", "credentials", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "no credentials stored", "credentials add -exchange EXCHANGE -title TITLE", f.srv.URL)
}

func TestCredentialsListJSONIsTheAPIsData(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/account/credentials", http.StatusOK, []Credential{{ID: "cred-1", ExchangeID: "bybit", Title: "Bybit main", APIKey: "********7890"}})
	r := f.run("", "-json", "credentials", "list")
	wantCode(t, r, 0)
	var got []Credential
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || len(got) != 1 || got[0].ID != "cred-1" {
		t.Fatalf("stdout is not the list: %v\n%s", err, r.stdout)
	}
}

func TestCredentialsAddFromStdinSendsTheKeyAndPrintsNoSecret(t *testing.T) {
	f := credentialsAPI(t)
	dir := signedInDir(t, f.srv.URL)
	r := runCLI(t, testKey+"\n"+testSecret+"\n", map[string]string{envConfigDir: dir}, f.against("credentials", "add", "-exchange", " Bybit ", "-title", "Bybit main", "-default", "-secrets-stdin")...)
	wantCode(t, r, 0)

	calls := f.askedFor("POST", "/v1/account/credentials")
	if len(calls) != 1 {
		t.Fatalf("requests = %+v, want one create", f.asked())
	}
	body := decodeBody(t, calls[0])
	want := map[string]any{"exchange_id": "bybit", "title": "Bybit main", "api_key": testKey, "api_secret": testSecret, "is_default": true}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("body[%s] = %v, want %v", k, body[k], v)
		}
	}
	if _, ok := body["passphrase"]; ok {
		t.Errorf("a Bybit credential was sent with a passphrase: %v", body)
	}
	if calls[0].Auth != "Bearer "+testToken {
		t.Errorf("Authorization = %q, want the stored session's token", calls[0].Auth)
	}

	mustContain(t, "stdout", r.stdout, "Stored credential cred-new", "bybit", "Bybit main", "********7890", "the default of its exchange",
		"account-data-collector picks it up", "gembo -api "+f.srv.URL+" balances")
	mustContain(t, "stderr", r.stderr, "Storing a bybit key on "+f.srv.URL)
	assertNoSecret(t, "stdout", r.stdout)
	assertNoSecret(t, "stderr", r.stderr)
	dirHoldsNoSecret(t, dir)
}

func TestCredentialsAddOKXTakesAPassphrase(t *testing.T) {
	f := credentialsAPI(t)
	r := f.run(testKey+"\n"+testSecret+"\n"+testPassphrase+"\n", "credentials", "add", "-exchange", "okx", "-title", "OKX main", "-secrets-stdin")
	wantCode(t, r, 0)
	body := decodeBody(t, f.askedFor("POST", "/v1/account/credentials")[0])
	if body["passphrase"] != testPassphrase || body["api_secret"] != testSecret || body["api_key"] != testKey {
		t.Errorf("body = %v", body)
	}
	if body["is_default"] != false {
		t.Errorf("is_default = %v, want false when -default is not given", body["is_default"])
	}
	assertNoSecret(t, "stdout", r.stdout)
	assertNoSecret(t, "stderr", r.stderr)
}

// A script that always sends three lines is not refused by an exchange that has
// no passphrase: the line is ignored, and is not sent.
func TestCredentialsAddIgnoresAPassphraseLineForAnExchangeWithNone(t *testing.T) {
	f := credentialsAPI(t)
	r := f.run(testKey+"\n"+testSecret+"\n"+testPassphrase+"\n", "credentials", "add", "-exchange", "bybit", "-title", "t", "-secrets-stdin")
	wantCode(t, r, 0)
	body := decodeBody(t, f.askedFor("POST", "/v1/account/credentials")[0])
	if _, ok := body["passphrase"]; ok {
		t.Errorf("a passphrase was sent for Bybit: %v", body)
	}
	assertNoSecret(t, "stdout", r.stdout)
	assertNoSecret(t, "stderr", r.stderr)
}

func TestCredentialsAddWithAMissingSecretSendsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		exchange, stdin, want string
	}{
		"no input at all":      {"bybit", "", "read the API key from standard input"},
		"no secret":            {"bybit", testKey + "\n", "read the API secret from standard input"},
		"an empty key":         {"bybit", "\n" + testSecret + "\n", "no API key given"},
		"an empty secret":      {"bybit", testKey + "\n\n", "no API secret given"},
		"OKX without its pass": {"okx", testKey + "\n" + testSecret + "\n", "read the passphrase from standard input"},
		"OKX, empty pass":      {"okx", testKey + "\n" + testSecret + "\n\n", "no passphrase given"},
	} {
		t.Run(name, func(t *testing.T) {
			f := credentialsAPI(t)
			r := f.run(tc.stdin, "credentials", "add", "-exchange", tc.exchange, "-title", "t", "-secrets-stdin")
			wantCode(t, r, 1)
			mustContain(t, "stderr", r.stderr, tc.want)
			assertNoSecret(t, "stderr", r.stderr)
			if got := f.askedFor("POST", "/v1/account/credentials"); len(got) != 0 {
				t.Fatalf("a credential was sent: %+v", got)
			}
		})
	}
}

func TestCredentialsAddOnATerminalAsksWithoutEchoAfterNamingTheAPI(t *testing.T) {
	f := credentialsAPI(t)
	dir := signedInDir(t, f.srv.URL)
	term := &terminal{secrets: []string{testKey, testSecret, testPassphrase}}
	r := f.runOnTerminal(dir, term, "credentials", "add", "-exchange", "okx", "-title", "OKX main")
	wantCode(t, r, 0)

	if term.reads != 3 {
		t.Fatalf("hidden reads = %d, want 3: the key, the secret and the passphrase", term.reads)
	}
	// The operator was told where the key goes before the first thing was asked.
	mustContain(t, "stderr before the first prompt", term.seen[0], "Storing a okx key on "+f.srv.URL)
	mustContain(t, "stderr", r.stderr, "API key: ", "API secret: ", "Passphrase: ")
	body := decodeBody(t, f.askedFor("POST", "/v1/account/credentials")[0])
	if body["api_key"] != testKey || body["api_secret"] != testSecret || body["passphrase"] != testPassphrase {
		t.Errorf("body = %v", body)
	}
	assertNoSecret(t, "stdout", r.stdout)
	assertNoSecret(t, "stderr", r.stderr)
	dirHoldsNoSecret(t, dir)
}

func TestCredentialsAddOnATerminalAsksNothingMoreThanBybitNeeds(t *testing.T) {
	f := credentialsAPI(t)
	term := &terminal{secrets: []string{testKey, testSecret}}
	r := f.runOnTerminal(signedInDir(t, f.srv.URL), term, "credentials", "add", "-exchange", "bybit", "-title", "t")
	wantCode(t, r, 0)
	if term.reads != 2 {
		t.Fatalf("hidden reads = %d, want 2", term.reads)
	}
	mustNotContain(t, "stderr", r.stderr, "Passphrase")
}

// Aster's and Hyperliquid's two are wallets, so it asks for them by what they are
// (issues #243, #246).
func TestCredentialsAddAsksForTheTwoWallets(t *testing.T) {
	for _, venue := range []string{"aster", "hyperliquid"} {
		t.Run(venue, func(t *testing.T) {
			f := credentialsAPI(t)
			term := &terminal{secrets: []string{testKey, testSecret}}
			r := f.runOnTerminal(signedInDir(t, f.srv.URL), term, "credentials", "add", "-exchange", venue, "-title", "Main")
			wantCode(t, r, 0)
			if term.reads != 2 {
				t.Fatalf("hidden reads = %d, want 2", term.reads)
			}
			mustContain(t, "stderr", r.stderr, "Main wallet address: ", "API wallet private key: ")
			mustNotContain(t, "stderr", r.stderr, "API secret: ")
			body := decodeBody(t, f.askedFor("POST", "/v1/account/credentials")[0])
			if body["exchange_id"] != venue || body["api_key"] != testKey || body["api_secret"] != testSecret {
				t.Errorf("body = %v", body)
			}
			assertNoSecret(t, "stdout", r.stdout)
			assertNoSecret(t, "stderr", r.stderr)
		})
	}
}

func TestCredentialsAddWhenTheTerminalFailsSendsNothing(t *testing.T) {
	f := credentialsAPI(t)
	term := &terminal{fail: context.Canceled}
	r := f.runOnTerminal(signedInDir(t, f.srv.URL), term, "credentials", "add", "-exchange", "bybit", "-title", "t")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "read the API key")
	if got := f.askedFor("POST", "/v1/account/credentials"); len(got) != 0 {
		t.Fatalf("a credential was sent: %+v", got)
	}
}

func TestCredentialsAddNeedsAsessionBeforeItAsksForAnything(t *testing.T) {
	f := credentialsAPI(t)
	term := &terminal{secrets: testSecrets}
	r := f.runOnTerminal(t.TempDir(), term, "credentials", "add", "-exchange", "bybit", "-title", "t")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in", "auth login")
	if term.reads != 0 {
		t.Fatalf("a secret was asked for %d time(s) with no session to send it with", term.reads)
	}
	if len(f.calls) != 0 {
		t.Fatalf("requests = %+v, want none", f.calls)
	}

	// The same from a script: the secrets are not even read.
	r = f.runSignedOut(testKey+"\n"+testSecret+"\n", "credentials", "add", "-exchange", "bybit", "-title", "t", "-secrets-stdin")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in")
	if len(f.calls) != 0 {
		t.Fatalf("requests = %+v, want none", f.calls)
	}
}

func TestCredentialsAddWithoutATerminalNeedsSecretsStdin(t *testing.T) {
	f := credentialsAPI(t)
	r := f.run(testKey+"\n"+testSecret+"\n", "credentials", "add", "-exchange", "bybit", "-title", "t")
	wantCode(t, r, 2)
	mustContain(t, "stderr", r.stderr, "not a terminal", "-secrets-stdin")
	assertNoSecret(t, "stderr", r.stderr)
	if len(f.calls) != 0 {
		t.Fatalf("requests = %+v, want none", f.calls)
	}
}

func TestCredentialsAddRefusesAWrongCommandLineBeforeAnythingIsSent(t *testing.T) {
	for name, args := range map[string][]string{
		"no exchange":      {"-title", "t", "-secrets-stdin"},
		"an unknown one":   {"-exchange", "htx", "-title", "t", "-secrets-stdin"},
		"no title":         {"-exchange", "bybit", "-secrets-stdin"},
		"a blank title":    {"-exchange", "bybit", "-title", "  ", "-secrets-stdin"},
		"an argument":      {"-exchange", "bybit", "-title", "t", "-secrets-stdin", "extra"},
		"a key as a flag":  {"-exchange", "bybit", "-title", "t", "-api-key", testKey, "-secrets-stdin"},
		"a secret as flag": {"-exchange", "bybit", "-title", "t", "-api-secret", testSecret, "-secrets-stdin"},
		"a pass as a flag": {"-exchange", "okx", "-title", "t", "-passphrase", testPassphrase, "-secrets-stdin"},
	} {
		t.Run(name, func(t *testing.T) {
			f := credentialsAPI(t)
			r := f.run(testKey+"\n"+testSecret+"\n"+testPassphrase+"\n", append([]string{"credentials", "add"}, args...)...)
			wantCode(t, r, 2)
			assertNoSecret(t, "stderr", r.stderr)
			if len(f.calls) != 0 {
				t.Fatalf("requests = %+v, want none", f.calls)
			}
		})
	}
}

func TestCredentialsAddReadsNothingFromTheEnvironment(t *testing.T) {
	f := credentialsAPI(t)
	env := map[string]string{
		envConfigDir:         signedInDir(t, f.srv.URL),
		"GEMBO_API_KEY":      "env-key-12345678",
		"GEMBO_API_SECRET":   "env-secret",
		"GEMBO_PASSPHRASE":   "env-pass",
		"GEMBO_EXCHANGE_KEY": "env-key-12345678",
	}
	r := runCLI(t, testKey+"\n"+testSecret+"\n", env, f.against("credentials", "add", "-exchange", "bybit", "-title", "t", "-secrets-stdin")...)
	wantCode(t, r, 0)
	body := decodeBody(t, f.askedFor("POST", "/v1/account/credentials")[0])
	if body["api_key"] != testKey || body["api_secret"] != testSecret {
		t.Errorf("body = %v, want what stdin gave and nothing of the environment", body)
	}
}

func TestCredentialsAddShowsWhyTheAPIRefusedIt(t *testing.T) {
	f := credentialsAPI(t)
	f.on("POST /v1/account/credentials", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusBadRequest, "invalid_credential", "passphrase is required for okx")
	})
	r := f.run(testKey+"\n"+testSecret+"\n", "credentials", "add", "-exchange", "bybit", "-title", "t", "-secrets-stdin")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "store credential", "invalid_credential", "passphrase is required for okx")
	assertNoSecret(t, "stderr", r.stderr)
	assertNoSecret(t, "stdout", r.stdout)
}

func TestCredentialsAddJSONPrintsOnlyTheAPIsAnswer(t *testing.T) {
	f := credentialsAPI(t)
	r := f.run(testKey+"\n"+testSecret+"\n", "-json", "credentials", "add", "-exchange", "bybit", "-title", "Bybit main", "-secrets-stdin")
	wantCode(t, r, 0)
	var got Credential
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("stdout is not the stored credential: %v\n%s", err, r.stdout)
	}
	if got.ID != "cred-new" || got.APIKey != "********7890" {
		t.Errorf("credential = %+v", got)
	}
	assertNoSecret(t, "stdout", r.stdout)
	// The question of where the key goes is stderr's, and stdout is data only.
	mustContain(t, "stderr", r.stderr, "Storing a bybit key on")
}

// An address the operator cannot read is sent no key either: plain http to
// another machine is refused before a session or a secret is looked at.
func TestCredentialsAddIsRefusedOverPlainHTTPToAnotherMachine(t *testing.T) {
	r := runCLI(t, testKey+"\n"+testSecret+"\n", nil, "-api", "http://gembo.example.com", "credentials", "add", "-exchange", "bybit", "-title", "t", "-secrets-stdin")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "plain http")
	assertNoSecret(t, "stderr", r.stderr)
}
