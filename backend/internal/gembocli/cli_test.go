package gembocli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSignsInOnceAndSendsTheTokenAfterwards(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions", http.StatusOK, []any{})

	r := f.run("", "positions", "list")
	wantCode(t, r, 0)

	logins := 0
	for _, c := range f.calls {
		if c.Path == "/v1/auth/login" {
			logins++
			if c.Auth != "" {
				t.Errorf("the login carried an Authorization header: %q", c.Auth)
			}
			body := decodeBody(t, c)
			if body["email"] != testEmail || body["password"] != testPassword {
				t.Errorf("login body = %v", body)
			}
		}
	}
	if logins != 1 {
		t.Fatalf("logins = %d, want 1", logins)
	}
	got := f.asked()
	if len(got) != 1 || got[0].Auth != "Bearer "+testToken {
		t.Fatalf("requests after login = %+v, want one with the bearer token", got)
	}
}

func TestATokenFromTheEnvironmentSkipsTheLogin(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions", http.StatusOK, []any{})

	r := f.runEnv("", map[string]string{envToken: "given-token"}, "positions", "list")
	wantCode(t, r, 0)
	for _, c := range f.calls {
		if c.Path == "/v1/auth/login" {
			t.Fatal("logged in although a token was given")
		}
	}
	if got := f.asked(); len(got) != 1 || got[0].Auth != "Bearer given-token" {
		t.Fatalf("requests = %+v", got)
	}
}

func TestWithoutCredentialsNothingIsSent(t *testing.T) {
	f := newFakeAPI(t)
	r := f.runEnv("", nil, "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, envToken, envEmail, envPassword)
	if len(f.calls) != 0 {
		t.Fatalf("requests = %+v, want none", f.calls)
	}
}

func TestAFailedLoginNeverPrintsThePassword(t *testing.T) {
	f := newFakeAPI(t)
	r := f.runEnv("", map[string]string{envEmail: testEmail, envPassword: "wrong password"}, "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "log in", "invalid_credentials")
	mustNotContain(t, "output", r.stdout+r.stderr, "wrong password")
}

func TestPlainHTTPIsAcceptedOnlyForThisMachine(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		wantErr bool
	}{
		{"http://localhost:8080", false},
		{"http://LOCALHOST:8080", false},
		{"http://127.0.0.1:8080", false},
		{"http://[::1]:8080", false},
		{"https://gembo.example.com", false},
		{"https://gembo.example.com/prefix/", false},
		{"http://gembo.example.com", true},
		{"http://10.0.0.5:8080", true},
		{"http://localhost.evil.example:8080", true},
		{"ftp://localhost", true},
		{"localhost:8080", true},
		{"", true},
	} {
		u, err := parseAPIURL(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseAPIURL(%q) error = %v, want error %v", tc.raw, err, tc.wantErr)
		}
		if err == nil && strings.HasSuffix(u.Path, "/") {
			t.Errorf("parseAPIURL(%q) kept a trailing slash: %q", tc.raw, u.Path)
		}
	}
}

func TestAnInsecureAddressIsRefusedBeforeAnythingIsSent(t *testing.T) {
	r := runCLI(t, "", map[string]string{envToken: "t", envAPIURL: "http://gembo.example.com"}, "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "plain http")
}

func TestARedirectIsNotFollowed(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	f := newFakeAPI(t)
	f.on("GET /v1/positions", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	})

	r := f.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "HTTP 302")
	if elsewhere.Load() != 0 {
		t.Fatal("the redirect was followed, and the token went with it")
	}
}

func TestAReplyThatIsNotTheEnvelopeIsNamedAsSuch(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>\x1b[31mbad gateway</html>"))
	})
	r := f.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "http_502", "bad gateway")
	mustNotContain(t, "stderr", r.stderr, "\x1b")

	f2 := newFakeAPI(t)
	f2.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) })
	r = f2.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not the API's")
}

func TestAnErrorListsWhatFailed(t *testing.T) {
	f := newFakeAPI(t)
	f.on("POST /v1/positions/preflight-open", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusBadRequest, "order_size_rejected", "order size rejected, no order was sent",
			ErrorDetail{Code: "min_contracts", Message: "below the minimum", Exchange: "okx"})
	})
	r := f.run("", "positions", "preflight", "-symbol", "BTC/USDT:USDT", "-long", "bybit", "-short", "okx", "-size", "0.0001")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "order_size_rejected", "[min_contracts] below the minimum (okx)")
}

func TestUsageErrorsExit2AndSendNothing(t *testing.T) {
	f := newFakeAPI(t)
	for _, args := range [][]string{
		{},
		{"nonsense"},
		{"positions"},
		{"positions", "nonsense"},
		{"positions", "show"},
		{"positions", "show", "a", "b"},
		{"positions", "close"},
		{"positions", "list", "extra"},
		{"positions", "list", "-status", "opne"},
		{"positions", "preflight"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "bybit", "-size", "1"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "lots"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-size-type", "money"},
		{"positions", "preflight", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-leverage", "-2"},
		{"positions", "preflight", "-no-such-flag"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-hold", "-1h"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-hold", "500ms", "-target-spread", "0.1"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-hold", "1500ms", "-target-spread", "0.1"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-max-hold", "4h"},
		{"positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1", "-target-spread", "wide"},
		{"pnl"},
		{"pnl", "nonsense"},
		{"pnl", "show"},
		{"pnl", "show", "a", "b"},
		{"pnl", "show", "-no-such-flag", "a"},
		{"pnl", "summary", "extra"},
		{"pnl", "summary", "-from", "12/01/2026"},
		{"pnl", "summary", "-to", "yesterday"},
		{"pnl", "summary", "-from", "2026-12-09", "-to", "2026-12-01"},
		{"pnl", "recompute", "extra"},
		{"pnl", "reconcile"},
		{"pnl", "reconcile", "a", "b"},
		{"pnl", "reconcile", "-no-such-flag", "a"},
		{"pnl", "equity", "extra"},
		{"pnl", "equity", "-from", "12/01/2026"},
		{"pnl", "equity", "-to", "yesterday"},
		{"pnl", "equity", "-from", "2026-12-09", "-to", "2026-12-01"},
		{"guard", "extra"},
		{"halt", "extra"},
		{"resume", "extra"},
		{"flatten", "extra"},
		{"-json", "positions", "open", "-symbol", "X", "-long", "bybit", "-short", "okx", "-size", "1"},
		{"-json", "flatten"},
	} {
		r := f.run("", args...)
		if r.code != 2 {
			t.Errorf("gembo %v: exit status = %d, want 2\nstderr:\n%s", args, r.code, r.stderr)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a usage error reached the API: %+v", f.calls)
	}
}

func TestHelpExitsZero(t *testing.T) {
	f := newFakeAPI(t)
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"-h"}, []string{"Usage:", "gembo [-api URL]", "-api", "-json", "-timeout"}},
		{[]string{"positions", "open", "-h"}, []string{"Usage: gembo positions open [flags]", "-long-credential", "-yes"}},
		{[]string{"positions", "show", "-h"}, []string{"Usage: gembo positions show ID"}},
		{[]string{"pnl", "show", "-h"}, []string{"Usage: gembo pnl show ID [-fills]", "-fills", "exits 1"}},
		{[]string{"pnl", "summary", "-h"}, []string{"Usage: gembo pnl summary", "-from", "-to"}},
		{[]string{"pnl", "recompute", "-h"}, []string{"Usage: gembo pnl recompute", "asks no\nvenue"}},
		{[]string{"pnl", "reconcile", "-h"}, []string{"Usage: gembo pnl reconcile ID [-entries]", "-entries", "tolerance"}},
		{[]string{"pnl", "equity", "-h"}, []string{"Usage: gembo pnl equity", "-from", "-to", "-entries", "unexplained"}},
		{[]string{"flatten", "-h"}, []string{"Usage: gembo flatten [-yes]", "does not halt"}},
		{[]string{"guard", "-h"}, []string{"Usage: gembo guard"}},
		{[]string{"halt", "-h"}, []string{"Usage: gembo halt", "-reason"}},
	} {
		r := f.run("", tc.args...)
		if r.code != 0 {
			t.Errorf("gembo %v: exit status = %d, want 0", tc.args, r.code)
		}
		mustContain(t, strings.Join(tc.args, " ")+" help", r.stderr, tc.want...)
	}
	r := f.run("", "help")
	wantCode(t, r, 0)
	mustContain(t, "help", r.stdout, "positions open")
	if len(f.calls) != 0 {
		t.Fatalf("help reached the API: %+v", f.calls)
	}
}

func TestPositionIDsCannotEscapeTheirPath(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /v1/positions/{id}", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "position "+r.PathValue("id")+" not found")
	})
	for id, wantURI := range map[string]string{
		"../account/credentials": "/v1/positions/..%2Faccount%2Fcredentials",
		"pos-BTC/USDT:USDT":      "/v1/positions/pos-BTC%2FUSDT:USDT",
		"a b?c#d%e":              "/v1/positions/a%20b%3Fc%23d%25e",
	} {
		before := len(f.asked())
		r := f.run("", "positions", "show", id)
		wantCode(t, r, 1)
		got := f.asked()[before:]
		if len(got) == 0 || got[0].Path != wantURI {
			t.Errorf("show %q requested %+v, want %s", id, got, wantURI)
		}
		// The handler sees the ID whole, not a different route.
		mustContain(t, "stderr", r.stderr, "position "+id+" not found")
	}
}

// An API behind a path prefix, as a reverse proxy serves it, keeps its prefix.
func TestAPIAddressWithAPathPrefixKeepsIt(t *testing.T) {
	f := newFakeAPI(t)
	f.on("GET /gembo/v1/positions", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, []any{}) })
	f.on("POST /gembo/v1/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]string{"token": testToken})
	})
	r := f.runEnv("", map[string]string{envAPIURL: f.srv.URL + "/gembo/", envEmail: testEmail, envPassword: testPassword}, "positions", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "no positions")
}

func TestCleanReplacesControlAndFormattingCharacters(t *testing.T) {
	got := clean("a\x1b[31mred\x1b[0m\nnext\u202eevil\ttab ok é")
	if strings.ContainsAny(got, "\x1b\n\t\u202e") {
		t.Fatalf("clean left a control character: %q", got)
	}
	mustContain(t, "clean", got, "red", "next", "ok é")
}

// brokenPipe is a stdout that was closed by whatever it was piped to.
type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAResultThatCannotBeWrittenIsNotASuccess(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/positions", http.StatusOK, []any{})

	var stderr bytes.Buffer
	env := map[string]string{envAPIURL: f.srv.URL, envEmail: testEmail, envPassword: testPassword}
	code := Run(context.Background(), []string{"positions", "list"}, Process{
		Stdin:  strings.NewReader(""),
		Stdout: brokenPipe{},
		Stderr: &stderr,
		Getenv: func(k string) string { return env[k] },
	})
	if code != 1 {
		t.Fatalf("exit status = %d, want 1", code)
	}
	mustContain(t, "stderr", stderr.String(), "write output", "broken pipe")
}
