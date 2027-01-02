package gembocli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testEmail    = "operator@example.test"
	testPassword = "correct horse battery staple"
)

// testToken is shaped like what the API issues, a JWT that states when it ends,
// so that the CLI can read the end from it. It ends far ahead, so that a test of
// a command is never about an ended session. Its signature is not a real one:
// the CLI has no key to check it with.
var testToken = fakeJWT(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))

// fakeJWT is a token for testEmail that ends at exp.
func fakeJWT(exp time.Time) string {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := enc.EncodeToString(fmt.Appendf(nil, `{"sub":"user-1","email":%q,"iat":%d,"exp":%d}`, testEmail, exp.Add(-24*time.Hour).Unix(), exp.Unix()))
	return header + "." + payload + "." + enc.EncodeToString([]byte("not-a-signature"))
}

// recorded is one request the fake API received.
type recorded struct {
	Method string
	Path   string // with the query
	Auth   string
	Body   string
}

// fakeAPI is a stand-in for the Gembo API: the routes the CLI uses, the
// envelope they answer in, and a record of what was asked.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server
	mux *http.ServeMux

	mu       sync.Mutex
	calls    []recorded
	handlers map[string]http.HandlerFunc
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{t: t, mux: http.NewServeMux(), handlers: map[string]http.HandlerFunc{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, recorded{Method: r.Method, Path: r.URL.RequestURI(), Auth: r.Header.Get("Authorization"), Body: string(body)})
		f.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		f.mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	f.on("POST /v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Email, Password string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Email != testEmail || req.Password != testPassword {
			fail(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
			return
		}
		reply(w, http.StatusOK, map[string]string{"token": testToken})
	})
	// No deal is waiting unless a test says one is.
	f.on("GET /v1/deals", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, []DealSummary{})
	})
	// No position has a margin transfer unless a test says it has.
	f.on("GET /v1/positions/{id}/margin-transfers", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, []MarginTransfer{})
	})
	return f
}

// on sets the handler of a route, replacing an earlier one: a test starts from
// a working API and changes the route it is about.
func (f *fakeAPI) on(pattern string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.handlers[pattern]; !ok {
		f.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			current := f.handlers[pattern]
			f.mu.Unlock()
			current(w, r)
		})
	}
	f.handlers[pattern] = h
}

// onData answers a route with the same data every time.
func (f *fakeAPI) onData(pattern string, status int, data any) {
	f.on(pattern, func(w http.ResponseWriter, _ *http.Request) { reply(w, status, data) })
}

// asked returns what was requested, without the login.
func (f *fakeAPI) asked() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recorded
	for _, c := range f.calls {
		if c.Path != "/v1/auth/login" {
			out = append(out, c)
		}
	}
	return out
}

// askedFor returns the requests that match "METHOD /path-prefix".
func (f *fakeAPI) askedFor(method, prefix string) []recorded {
	var out []recorded
	for _, c := range f.asked() {
		if c.Method == method && strings.HasPrefix(c.Path, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// apiNow is the time on the fake API's clock. It is not the test machine's, so
// that an age worked out from the wrong clock shows.
var apiNow = time.Date(2020, 3, 1, 10, 0, 0, 0, time.UTC)

func reply(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "error": nil, "ts": apiNow.Format(time.RFC3339)})
}

func fail(w http.ResponseWriter, status int, code, message string, details ...ErrorDetail) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data":  nil,
		"error": map[string]any{"code": code, "message": message, "details": details},
		"ts":    apiNow.Format(time.RFC3339),
	})
}

// result is what one run of the CLI did.
type result struct {
	code           int
	stdout, stderr string
}

// run executes the CLI against the fake API, signed in with a stored session.
// The sign-in itself is tested in auth_test.go.
func (f *fakeAPI) run(stdin string, args ...string) result {
	f.t.Helper()
	return runCLI(f.t, stdin, map[string]string{envConfigDir: signedInDir(f.t, f.srv.URL)}, f.against(args...)...)
}

// runSignedOut is run with no session.
func (f *fakeAPI) runSignedOut(stdin string, args ...string) result {
	f.t.Helper()
	return runCLI(f.t, stdin, map[string]string{envConfigDir: f.t.TempDir()}, f.against(args...)...)
}

// against is a command line that names the fake API with -api. A later -api in
// args wins.
func (f *fakeAPI) against(args ...string) []string {
	return append([]string{"-api", f.srv.URL}, args...)
}

// signedInDir is a config directory that holds a session for the API at address.
func signedInDir(t *testing.T, address string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "config")
	file := newSessionFile()
	file.Sessions[mustParseURL(t, address)] = session{Email: testEmail, Token: testToken}
	if err := (&sessionStore{dir: dir, prog: gemboProgram()}).save(file); err != nil {
		t.Fatal(err)
	}
	return dir
}

// runAdmin executes gembo-admin against the fake API, signed in with a stored
// session of its own.
func (f *fakeAPI) runAdmin(stdin string, args ...string) result {
	f.t.Helper()
	return runAdminCLI(f.t, stdin, map[string]string{envConfigDir: signedInAdminDir(f.t, f.srv.URL)}, f.against(args...)...)
}

// signedInAdminDir is a config directory where gembo-admin holds a session for
// the API at address.
func signedInAdminDir(t *testing.T, address string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "config")
	file := newSessionFile()
	file.Sessions[mustParseURL(t, address)] = session{Email: testEmail, Token: testToken}
	if err := (&sessionStore{dir: dir, prog: adminProgram()}).save(file); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runCLI(t *testing.T, stdin string, env map[string]string, args ...string) result {
	t.Helper()
	return runProgram(t, Run, stdin, env, args...)
}

// runAdminCLI is runCLI for gembo-admin.
func runAdminCLI(t *testing.T, stdin string, env map[string]string, args ...string) result {
	t.Helper()
	return runProgram(t, RunAdmin, stdin, env, args...)
}

func runProgram(t *testing.T, run func(context.Context, []string, Process) int, stdin string, env map[string]string, args ...string) result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, Process{
		Stdin:  strings.NewReader(stdin),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(k string) string { return env[k] },
	})
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func mustContain(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(text, w) {
			t.Errorf("%s does not contain %q:\n%s", what, w, text)
		}
	}
}

func mustNotContain(t *testing.T, what, text string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(text, u) {
			t.Errorf("%s contains %q:\n%s", what, u, text)
		}
	}
}

func wantCode(t *testing.T, r result, code int) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit status = %d, want %d\nstdout:\n%s\nstderr:\n%s", r.code, code, r.stdout, r.stderr)
	}
}

// decodeBody reads a recorded JSON request body.
func decodeBody(t *testing.T, c recorded) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(c.Body), &m); err != nil {
		t.Fatalf("request body is not JSON: %q: %v", c.Body, err)
	}
	return m
}
