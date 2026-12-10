package gembocli

import (
	"encoding/json"
	"net/http"
	"testing"
)

// storedAccounts is a fake API with two stored accounts that takes an update and
// a removal.
func storedAccounts(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/account/credentials", http.StatusOK, []Credential{
		{ID: "cred-1", ExchangeID: "bybit", Title: "Bybit main", APIKey: "********7890", IsDefault: true},
		{ID: "cred-2", ExchangeID: "okx", Title: "OKX main", APIKey: "********abcd"},
	})
	f.on("PUT /v1/account/credentials/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ExchangeID string `json:"exchange_id"`
			Title      string `json:"title"`
			IsDefault  bool   `json:"is_default"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply(w, http.StatusOK, Credential{ID: r.PathValue("id"), ExchangeID: req.ExchangeID, Title: req.Title, APIKey: "********7890", IsDefault: req.IsDefault})
	})
	f.on("DELETE /v1/account/credentials/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return f
}

// changes are the requests that are not reads.
func changes(f *fakeAPI) []recorded {
	var out []recorded
	for _, c := range f.asked() {
		if c.Method != http.MethodGet {
			out = append(out, c)
		}
	}
	return out
}

func oneChange(t *testing.T, f *fakeAPI, method, path string) recorded {
	t.Helper()
	got := changes(f)
	if len(got) != 1 || got[0].Method != method || got[0].Path != path {
		t.Fatalf("changes sent = %+v, want one %s %s", got, method, path)
	}
	return got[0]
}

func nothingChanged(t *testing.T, f *fakeAPI) {
	t.Helper()
	if got := changes(f); len(got) != 0 {
		t.Errorf("changes sent = %+v, want none", got)
	}
}

func wantExactBody(t *testing.T, c recorded, want map[string]any) {
	t.Helper()
	got := decodeBody(t, c)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("body[%q] = %#v, want %#v (body %s)", k, got[k], v, c.Body)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("body has %q, which was not wanted: %s", k, c.Body)
		}
	}
}

func TestCredentialsUpdateOfATitleKeepsTheKeyAndTheDefault(t *testing.T) {
	f := storedAccounts(t)
	r := f.run("", "credentials", "update", "cred-1", "-title", "Renamed")
	wantCode(t, r, 0)
	// An empty key and secret are what keep the stored ones.
	wantExactBody(t, oneChange(t, f, "PUT", "/v1/account/credentials/cred-1"), map[string]any{
		"exchange_id": "bybit", "title": "Renamed", "is_default": true, "api_key": "", "api_secret": "",
	})
	mustContain(t, "stdout", r.stdout, "Updated credential cred-1", f.srv.URL, "Renamed", "the default of its exchange")
	mustNotContain(t, "stdout", r.stdout, "restart")
}

func TestCredentialsUpdateOfTheDefaultKeepsTheTitle(t *testing.T) {
	for name, tt := range map[string]struct {
		args  []string
		title string
		want  bool
	}{
		"taken away": {[]string{"-default=false", "cred-1"}, "Bybit main", false},
		"given":      {[]string{"-default", "cred-2"}, "OKX main", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := storedAccounts(t)
			wantCode(t, f.run("", append([]string{"credentials", "update"}, tt.args...)...), 0)
			got := decodeBody(t, changes(f)[0])
			if got["title"] != tt.title || got["is_default"] != tt.want {
				t.Errorf("sent %v, want title %q and is_default %v", got, tt.title, tt.want)
			}
		})
	}
}

func TestCredentialsUpdateOfAKeyPrintsAndKeepsNoSecret(t *testing.T) {
	f := storedAccounts(t)
	dir := signedInDir(t, f.srv.URL)
	r := runCLI(t, testKey+"\n"+testSecret+"\n"+testPassphrase+"\n", map[string]string{envConfigDir: dir},
		f.against("credentials", "update", "-new-key", "-secrets-stdin", "cred-2")...)
	wantCode(t, r, 0)
	wantExactBody(t, oneChange(t, f, "PUT", "/v1/account/credentials/cred-2"), map[string]any{
		"exchange_id": "okx", "title": "OKX main", "is_default": false,
		"api_key": testKey, "api_secret": testSecret, "passphrase": testPassphrase,
	})
	assertNoSecret(t, "stdout", r.stdout)
	assertNoSecret(t, "stderr", r.stderr)
	dirHoldsNoSecret(t, dir)
	mustContain(t, "stdout", r.stdout, "position-manager and account-data-collector", "restart")
}

func TestCredentialsUpdateAsksForTheNewKeyOnATerminal(t *testing.T) {
	f := storedAccounts(t)
	term := &terminal{secrets: []string{testKey, testSecret}}
	r := f.runOnTerminal(signedInDir(t, f.srv.URL), term, "-json", "credentials", "update", "-new-key", "cred-1")
	wantCode(t, r, 0)
	if term.reads != 2 {
		t.Fatalf("asked %d times, want the key and the secret only", term.reads)
	}
	mustContain(t, "stderr before the first secret", term.seen[0], "Replacing the key of", "cred-1", f.srv.URL)
	assertNoSecret(t, "stdout", r.stdout)
	assertNoSecret(t, "stderr", r.stderr)
	// -json keeps stdout to the API's data, so the restart is said on stderr.
	mustContain(t, "stderr", r.stderr, "restart")
	var c Credential
	if err := json.Unmarshal([]byte(r.stdout), &c); err != nil || c.ID != "cred-1" {
		t.Errorf("stdout is not the credential: %v\n%s", err, r.stdout)
	}
}

func TestCredentialsUpdateAndRemoveRefuseAWrongCommandLineBeforeAnythingIsSent(t *testing.T) {
	f := storedAccounts(t)
	for _, args := range [][]string{
		{"update"},
		{"update", "cred-1"},
		{"update", "-title", "x"},
		{"update", "-title", "x", "cred-1", "cred-2"},
		{"update", "-title", " ", "cred-1"},
		{"update", "-secrets-stdin", "cred-1"},
		{"update", "-new-key", "cred-1"}, // no terminal and no -secrets-stdin
		{"update", "-api-secret", "x", "cred-1"},
		{"remove"},
		{"remove", "cred-1", "cred-2"},
	} {
		r := f.run("", append([]string{"credentials"}, args...)...)
		if r.code != 2 {
			t.Errorf("credentials %v: exit %d, want 2\n%s", args, r.code, r.stderr)
		}
	}
	wantCode(t, f.run("", "-json", "credentials", "remove", "cred-1"), 2)
	if got := f.asked(); len(got) != 0 {
		t.Errorf("sent %+v, want nothing", got)
	}
}

func TestCredentialsUpdateAndRemoveOfAnUnknownIDChangeNothing(t *testing.T) {
	f := storedAccounts(t)
	for _, args := range [][]string{{"update", "-title", "x", "cred-9"}, {"remove", "-yes", "cred-9"}} {
		r := f.run("", append([]string{"credentials"}, args...)...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "cred-9 is not one of your stored credentials")
	}
	nothingChanged(t, f)
}

func TestCredentialsRemoveAsksFirstAndSaysWhatGoesWithIt(t *testing.T) {
	for _, answer := range []string{"n\n", "\n", ""} {
		f := storedAccounts(t)
		r := f.run(answer, "credentials", "remove", "cred-1")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "Remove the bybit credential Bybit main", f.srv.URL,
			"ledger rows and equity snapshots are deleted with it", "not confirmed")
		nothingChanged(t, f)
	}
}

func TestCredentialsRemove(t *testing.T) {
	f := storedAccounts(t)
	r := f.run("y\n", "credentials", "remove", "cred-1")
	wantCode(t, r, 0)
	oneChange(t, f, "DELETE", "/v1/account/credentials/cred-1")
	mustContain(t, "stdout", r.stdout, "Removed credential", "cred-1", f.srv.URL,
		"position-manager and account-data-collector", "restart")

	f = storedAccounts(t)
	r = f.run("", "-json", "credentials", "remove", "-yes", "cred-2")
	wantCode(t, r, 0)
	var got map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got["credential_id"] != "cred-2" || got["removed"] != true {
		t.Errorf("stdout = %s (%v)", r.stdout, err)
	}
	mustContain(t, "stderr", r.stderr, "restart")
}

func TestCredentialsRemoveThatTheAPIRefuses(t *testing.T) {
	f := storedAccounts(t)
	f.on("DELETE /v1/account/credentials/{id}", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal_error", "failed to delete credential")
	})
	r := f.run("", "credentials", "remove", "-yes", "cred-1")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "failed to delete credential")
	mustNotContain(t, "stdout", r.stdout, "Removed")
}
