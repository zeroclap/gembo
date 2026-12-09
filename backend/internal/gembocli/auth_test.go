package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// clock is the time on the machine the CLI runs on in these tests. The tokens
// the fake API issues end a day after it.
var clock = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

// authEnv is a CLI with a config directory of its own, a clock it controls, and
// a fake API that issues tokens and says who they belong to.
type authEnv struct {
	t   *testing.T
	f   *fakeAPI
	dir string
	now time.Time
	env map[string]string
	// readPassword is what the terminal gives; nil is no terminal.
	readPassword func() (string, error)

	mu      sync.Mutex
	issued  string
	revoked map[string]bool
	// onLogout, when set, runs as the API receives a logout, before it answers.
	onLogout func()
	// endedEverywhere is whether the API was told to end every token of the user.
	endedEverywhere bool
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()
	e := &authEnv{t: t, f: newFakeAPI(t), dir: filepath.Join(t.TempDir(), "config"), now: clock, env: map[string]string{}, revoked: map[string]bool{}}
	e.setIssued(fakeJWT(clock.Add(24 * time.Hour)))
	e.f.on("POST /v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Email, Password string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Email != testEmail || req.Password != testPassword {
			fail(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
			return
		}
		reply(w, http.StatusOK, map[string]string{"token": e.token()})
	})
	// The account route is what "auth status" asks: it knows the token it issued.
	e.f.on("GET /v1/account", func(w http.ResponseWriter, r *http.Request) {
		if !e.accepts(r) {
			fail(w, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
			return
		}
		reply(w, http.StatusOK, map[string]any{"id": "user-1", "email": testEmail, "can_resume": true})
	})
	// Logout ends the token it is given, and the account route then refuses it,
	// as the API does (issue #112).
	e.f.on("POST /v1/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if !e.accepts(r) {
			fail(w, http.StatusUnauthorized, "unauthorized", "token was ended: sign in again")
			return
		}
		e.mu.Lock()
		hook := e.onLogout
		e.mu.Unlock()
		if hook != nil {
			hook()
		}
		e.mu.Lock()
		e.revoked[e.issued] = true
		e.mu.Unlock()
		reply(w, http.StatusOK, map[string]bool{"revoked": true})
	})
	// Logout everywhere asks who is signed in by the token, so a token the API
	// does not accept is refused, and nothing is ended.
	e.f.on("POST /v1/auth/logout-all", func(w http.ResponseWriter, r *http.Request) {
		if !e.accepts(r) {
			fail(w, http.StatusUnauthorized, "unauthorized", "token was ended: sign in again")
			return
		}
		e.mu.Lock()
		hook := e.onLogout
		e.mu.Unlock()
		if hook != nil {
			hook()
		}
		e.mu.Lock()
		e.revoked[e.issued] = true
		e.endedEverywhere = true
		e.mu.Unlock()
		reply(w, http.StatusOK, map[string]bool{"revoked": true})
	})
	e.f.onData("GET /v1/positions", http.StatusOK, []any{})
	return e
}

func (e *authEnv) token() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.issued
}

// accepts is whether the API takes the token this request carries.
func (e *authEnv) accepts(r *http.Request) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return r.Header.Get("Authorization") == "Bearer "+e.issued && !e.revoked[e.issued]
}

func (e *authEnv) setIssued(token string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.issued = token
}

func (e *authEnv) run(stdin string, args ...string) result {
	e.t.Helper()
	env := map[string]string{envAPIURL: e.f.srv.URL, envConfigDir: e.dir}
	maps.Copy(env, e.env)
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), args, Process{
		Stdin:        strings.NewReader(stdin),
		Stdout:       &stdout,
		Stderr:       &stderr,
		Getenv:       func(k string) string { return env[k] },
		ReadPassword: e.readPassword,
		Now:          func() time.Time { return e.now },
	})
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// login signs in as the test account, as a script does.
func (e *authEnv) login() {
	e.t.Helper()
	r := e.run(testPassword+"\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(e.t, r, 0)
}

func (e *authEnv) store() *sessionStore { return &sessionStore{dir: e.dir} }

// key is how the fake API is keyed in the sessions file.
func (e *authEnv) key() string { return mustParseURL(e.t, e.f.srv.URL) }

func (e *authEnv) sessions() map[string]session {
	e.t.Helper()
	file, err := e.store().load()
	if err != nil {
		e.t.Fatalf("load sessions: %v", err)
	}
	return file.Sessions
}

// seed stores a session as an earlier login would have.
func (e *authEnv) seed(key string, s session) {
	e.t.Helper()
	file, err := e.store().load()
	if err != nil {
		e.t.Fatal(err)
	}
	file.Sessions[key] = s
	if err := e.store().save(file); err != nil {
		e.t.Fatal(err)
	}
}

func (e *authEnv) noSessionFile() {
	e.t.Helper()
	if _, err := os.Stat(e.store().path()); !os.IsNotExist(err) {
		e.t.Fatalf("a sessions file exists, or cannot be told apart: %v", err)
	}
}

func (e *authEnv) nothingSent() {
	e.t.Helper()
	if len(e.f.calls) != 0 {
		e.t.Fatalf("requests = %+v, want none", e.f.calls)
	}
}

// ---- login ----

func TestLoginKeepsTheSessionAndEveryCommandAfterwardsUsesIt(t *testing.T) {
	e := newAuthEnv(t)

	r := e.run(testPassword+"\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed in to "+e.key()+" as "+testEmail,
		"2026-12-10T10:00:00Z", "in 1d 0h")

	got := e.sessions()[e.key()]
	if got.Token != e.token() || got.Email != testEmail || !got.ExpiresAt.Equal(clock.Add(24*time.Hour)) || !got.SavedAt.Equal(clock) {
		t.Fatalf("stored session = %+v", got)
	}

	// No token and no password in the environment: the session is all there is.
	r = e.run("", "positions", "list")
	wantCode(t, r, 0)
	asked := e.f.askedFor("GET", "/v1/positions")
	if len(asked) != 1 || asked[0].Auth != "Bearer "+e.token() {
		t.Fatalf("requests = %+v, want one carrying the stored token", asked)
	}
	logins := 0
	for _, c := range e.f.calls {
		if c.Path == "/v1/auth/login" {
			logins++
			body := decodeBody(t, c)
			if c.Auth != "" || body["email"] != testEmail || body["password"] != testPassword {
				t.Errorf("login request = %+v", c)
			}
		}
	}
	if logins != 1 {
		t.Fatalf("logins = %d, want 1: only the sign-in signs in", logins)
	}
}

func TestLoginAsksForEmailAndPasswordAtATerminal(t *testing.T) {
	e := newAuthEnv(t)
	e.readPassword = func() (string, error) { return testPassword, nil }

	r := e.run(testEmail+"\n", "auth", "login")
	wantCode(t, r, 0)
	// The prompts are on stderr, so that stdout holds only the answer.
	mustContain(t, "stderr", r.stderr, "Email: ", "Password: ")
	mustNotContain(t, "output", r.stdout+r.stderr, testPassword)
	mustContain(t, "stdout", r.stdout, "Signed in to")
	if e.sessions()[e.key()].Email != testEmail {
		t.Fatalf("stored sessions = %+v", e.sessions())
	}

	// An email on the command line is not asked for again.
	e.readPassword = func() (string, error) { return testPassword, nil }
	r = e.run("", "auth", "login", "-email", testEmail)
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, "Password: ")
	mustNotContain(t, "stderr", r.stderr, "Email: ")
}

func TestLoginWithoutATerminalNeedsThePasswordOnStdin(t *testing.T) {
	e := newAuthEnv(t)

	r := e.run("", "auth", "login")
	wantCode(t, r, 2)
	mustContain(t, "stderr", r.stderr, "not a terminal", "-password-stdin")

	r = e.run(testPassword+"\n", "auth", "login", "-password-stdin")
	wantCode(t, r, 2)
	mustContain(t, "stderr", r.stderr, "-password-stdin needs -email")

	e.nothingSent()
	e.noSessionFile()
}

// The password is the line, less its line ending and nothing else: a space at
// either end is part of it.
func TestLoginSendsThePasswordAsTyped(t *testing.T) {
	for name, tc := range map[string]struct{ stdin, want string }{
		"spaces kept":             {" pa ss \n", " pa ss "},
		"CRLF removed":            {"secret\r\n", "secret"},
		"no line ending":          {"secret", "secret"},
		"only the first line":     {"secret\nsecond line\n", "secret"},
		"leading tab, not a trim": {"\tsecret\n", "\tsecret"},
	} {
		e := newAuthEnv(t)
		e.run(tc.stdin, "auth", "login", "-email", testEmail, "-password-stdin")
		var login *recorded
		for i := range e.f.calls {
			if e.f.calls[i].Path == "/v1/auth/login" {
				login = &e.f.calls[i]
			}
		}
		if login == nil {
			t.Fatalf("%s: no login request", name)
		}
		if got := decodeBody(t, *login)["password"]; got != tc.want {
			t.Errorf("%s: password sent = %q, want %q", name, got, tc.want)
		}
	}
}

func TestLoginWithNoPasswordSendsNothing(t *testing.T) {
	for name, stdin := range map[string]string{"empty stdin": "", "a blank line": "\n", "only a line ending": "\r\n"} {
		t.Run(name, func(t *testing.T) {
			e := newAuthEnv(t)
			r := e.run(stdin, "auth", "login", "-email", testEmail, "-password-stdin")
			wantCode(t, r, 1)
			e.nothingSent()
			e.noSessionFile()
		})
	}

	t.Run("empty at the terminal", func(t *testing.T) {
		e := newAuthEnv(t)
		e.readPassword = func() (string, error) { return "", nil }
		r := e.run(testEmail+"\n", "auth", "login")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "no password")
		e.nothingSent()
	})

	t.Run("no email at the terminal", func(t *testing.T) {
		e := newAuthEnv(t)
		e.readPassword = func() (string, error) { return testPassword, nil }
		r := e.run("\n", "auth", "login")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "no email")
		e.nothingSent()
	})
}

func TestAnInterruptedPasswordPromptSendsNothingAndStoresNothing(t *testing.T) {
	e := newAuthEnv(t)
	e.readPassword = func() (string, error) { return "", context.Canceled }
	r := e.run(testEmail+"\n", "auth", "login")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "read password", "canceled")
	e.nothingSent()
	e.noSessionFile()
}

func TestAWrongPasswordStoresNothingAndIsNeverPrinted(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	before, err := os.ReadFile(e.store().path())
	if err != nil {
		t.Fatal(err)
	}

	r := e.run("wrong password\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "log in", "invalid_credentials")
	mustNotContain(t, "output", r.stdout+r.stderr, "wrong password")

	// A failed attempt leaves the working session as it was.
	after, err := os.ReadFile(e.store().path())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("a failed login changed the sessions file: %v", err)
	}
}

func TestLoginKeepsTheSessionsOfOtherAPIsAndReplacesItsOwn(t *testing.T) {
	e := newAuthEnv(t)
	other := session{Email: "other@example.test", Token: fakeJWT(clock.Add(time.Hour)), ExpiresAt: clock.Add(time.Hour)}
	e.seed("https://gembo.example.com", other)
	e.seed(e.key(), session{Email: "old@example.test", Token: "old-token"})

	e.login()

	sessions := e.sessions()
	if len(sessions) != 2 {
		t.Fatalf("sessions = %+v, want this API's and the other one", sessions)
	}
	if sessions["https://gembo.example.com"].Token != other.Token {
		t.Errorf("another API's session changed: %+v", sessions["https://gembo.example.com"])
	}
	if got := sessions[e.key()]; got.Token != e.token() || got.Email != testEmail {
		t.Errorf("this API's session was not replaced: %+v", got)
	}
}

// A session is only ever sent to the API that issued it, however that API's
// address was typed.
func TestASessionIsSentOnlyToTheAPIItCameFrom(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	elsewhere := newFakeAPI(t)
	elsewhere.onData("GET /v1/positions", http.StatusOK, []any{})

	r := e.run("", "-api", elsewhere.srv.URL, "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in to "+mustParseURL(t, elsewhere.srv.URL),
		"gembo -api "+mustParseURL(t, elsewhere.srv.URL)+" auth login")
	if len(elsewhere.calls) != 0 {
		t.Fatalf("the other API received %+v", elsewhere.calls)
	}
	mustNotContain(t, "stderr", r.stderr, e.token())

	// The same API with the address typed another way is the same session.
	r = e.run("", "-api", strings.ToUpper(e.f.srv.URL[:7])+e.f.srv.URL[7:]+"/", "positions", "list")
	wantCode(t, r, 0)
}

func TestLoginToAnAPIBehindAPathPrefixIsKeptUnderThatPrefix(t *testing.T) {
	e := newAuthEnv(t)
	e.f.on("POST /gembo/v1/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]string{"token": e.token()})
	})
	e.f.onData("GET /gembo/v1/positions", http.StatusOK, []any{})
	prefixed := e.f.srv.URL + "/gembo/"

	r := e.run(testPassword+"\n", "-api", prefixed, "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 0)
	if _, ok := e.sessions()[e.key()+"/gembo"]; !ok {
		t.Fatalf("sessions = %+v, want one under the prefix", e.sessions())
	}
	r = e.run("", "-api", prefixed, "positions", "list")
	wantCode(t, r, 0)

	// The API without the prefix is another API, and has no session.
	r = e.run("", "positions", "list")
	wantCode(t, r, 1)
}

func TestATokenThatEndedBeforeNowIsNotStored(t *testing.T) {
	e := newAuthEnv(t)
	e.setIssued(fakeJWT(clock.Add(-time.Hour)))
	r := e.run(testPassword+"\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "clock")
	e.noSessionFile()
}

func TestATokenThatStatesNoEndIsStoredAndUsed(t *testing.T) {
	e := newAuthEnv(t)
	e.setIssued("an-opaque-token")
	r := e.run(testPassword+"\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "states no end")

	// Years later it is still sent: only the API can say it is dead.
	e.now = clock.Add(10 * 365 * 24 * time.Hour)
	r = e.run("", "positions", "list")
	wantCode(t, r, 0)
	if got := e.f.askedFor("GET", "/v1/positions"); len(got) != 1 || got[0].Auth != "Bearer an-opaque-token" {
		t.Fatalf("requests = %+v", got)
	}
}

func TestLoginSaysWhenAnEnvironmentTokenStillWins(t *testing.T) {
	e := newAuthEnv(t)
	e.env[envToken] = "from-the-environment"
	r := e.run(testPassword+"\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, envToken, "instead of this session")
}

func TestLoginJSONIsTheResultAndNotTheToken(t *testing.T) {
	e := newAuthEnv(t)
	r := e.run(testPassword+"\n", "-json", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 0)
	var out struct {
		API       string    `json:"api"`
		Email     string    `json:"email"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if out.API != e.key() || out.Email != testEmail || !out.ExpiresAt.Equal(clock.Add(24*time.Hour)) {
		t.Fatalf("login -json = %+v", out)
	}
	mustNotContain(t, "stdout", r.stdout, e.token(), "token")
}

func TestLoginNeedsAPlaceToKeepTheSessionBeforeItAsksForAnything(t *testing.T) {
	// No config directory given, and none for the user: nowhere to keep it.
	e := newAuthEnv(t)
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"auth", "login", "-email", testEmail, "-password-stdin"}, Process{
		Stdin:  strings.NewReader(testPassword + "\n"),
		Stdout: &stdout, Stderr: &stderr,
		Getenv: func(k string) string { return map[string]string{envAPIURL: e.f.srv.URL}[k] },
	})
	if code != 1 || !strings.Contains(stderr.String(), "no place to keep a session") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	e.nothingSent()

	// A relative directory would keep a token wherever the command was run.
	e.env[envConfigDir] = "relative/dir"
	r := e.run(testPassword+"\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, envConfigDir, "absolute")
	e.nothingSent()
}

func TestTheSessionGoesInTheUserConfigDirectoryWhenNoneIsSet(t *testing.T) {
	e := newAuthEnv(t)
	userDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), []string{"auth", "login", "-email", testEmail, "-password-stdin"}, Process{
		Stdin:         strings.NewReader(testPassword + "\n"),
		Stdout:        &stdout,
		Stderr:        &stderr,
		Getenv:        func(k string) string { return map[string]string{envAPIURL: e.f.srv.URL}[k] },
		UserConfigDir: func() (string, error) { return userDir, nil },
		Now:           func() time.Time { return clock },
	})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(userDir, "gembo", sessionsFileName)); err != nil {
		t.Fatalf("the session is not in the user's config directory: %v", err)
	}

	// A user with no config directory is told what to set.
	code = Run(context.Background(), []string{"auth", "status"}, Process{
		Stdout: &stdout, Stderr: &stderr,
		Getenv:        func(k string) string { return map[string]string{envAPIURL: e.f.srv.URL}[k] },
		UserConfigDir: func() (string, error) { return "", errors.New("$HOME is not defined") },
	})
	if code != 1 || !strings.Contains(stderr.String(), envConfigDir) {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

// A sessions file that cannot be read is never overwritten by a sign-in: the
// sessions of other APIs in it are not this command's to lose.
func TestLoginNeverReplacesAFileItCannotRead(t *testing.T) {
	e := newAuthEnv(t)
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	junk := []byte(`{"version":1,"sessions":{"https://other.example":{"token":"keep-me"}} this is cut off`)
	if err := os.WriteFile(e.store().path(), junk, 0o600); err != nil {
		t.Fatal(err)
	}

	r := e.run(testPassword+"\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, e.store().path())
	// Not even the password was sent to the API: it could not have been kept.
	e.nothingSent()
	if got, err := os.ReadFile(e.store().path()); err != nil || !bytes.Equal(got, junk) {
		t.Fatalf("the file was changed: %q, %v", got, err)
	}
}

// ---- using the session ----

func TestAnEndedSessionIsRefusedBeforeAnythingIsSent(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.mu.Lock()
	e.f.calls = nil
	e.f.mu.Unlock()
	e.now = clock.Add(25 * time.Hour)

	r := e.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "ended 2026-12-10T10:00:00Z", "1h 0m ago", "auth login")
	mustNotContain(t, "stderr", r.stderr, e.token())
	e.nothingSent()
}

func TestASessionNeverSentAnythingBeforeItEnds(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.now = clock.Add(24*time.Hour - time.Second)
	wantCode(t, e.run("", "positions", "list"), 0)
	e.now = clock.Add(24 * time.Hour)
	wantCode(t, e.run("", "positions", "list"), 1)
}

func TestWhenTheAPIRefusesAStoredSessionTheOperatorIsToldToSignInAgain(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
	})

	r := e.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "unauthorized", "stored session", "gembo -api "+e.key()+" auth login")
	mustNotContain(t, "stderr", r.stderr, e.token())
}

func TestWhenTheAPIRefusesTheEnvironmentTokenTheVariableIsNamed(t *testing.T) {
	e := newAuthEnv(t)
	e.env[envToken] = "stale-token"
	e.f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
	})

	r := e.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "unauthorized", envToken)
	mustNotContain(t, "stderr", r.stderr, "stale-token")
}

func TestAnotherErrorIsNotBlamedOnTheSignIn(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal_error", "boom")
	})
	r := e.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "internal_error")
	mustNotContain(t, "stderr", r.stderr, "auth login")
}

func TestTheEnvironmentTokenWinsOverAStoredSession(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.env[envToken] = "script-token"

	wantCode(t, e.run("", "positions", "list"), 0)
	if got := e.f.askedFor("GET", "/v1/positions"); len(got) != 1 || got[0].Auth != "Bearer script-token" {
		t.Fatalf("requests = %+v, want the environment's token", got)
	}

	// It wins even over a stored session that has ended: a script is not signed
	// in as whoever last used the machine.
	e.now = clock.Add(48 * time.Hour)
	wantCode(t, e.run("", "positions", "list"), 0)
}

func TestTheOldSignInVariablesAreNotReadAndTheErrorSaysSo(t *testing.T) {
	e := newAuthEnv(t)
	e.env["GEMBO_EMAIL"] = testEmail
	e.env["GEMBO_PASSWORD"] = testPassword

	r := e.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in", "GEMBO_EMAIL and GEMBO_PASSWORD are no longer read", "auth login")
	mustNotContain(t, "stderr", r.stderr, testPassword)
	// Not even a login: the password in the environment is not used at all.
	e.nothingSent()
}

func TestTheLoginCommandNamesThisAPIOnlyWhenItIsNotTheDefault(t *testing.T) {
	dir := t.TempDir()
	r := runCLI(t, "", map[string]string{envConfigDir: dir}, "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, `run "gembo auth login"`)
	mustNotContain(t, "stderr", r.stderr, "-api")

	r = runCLI(t, "", map[string]string{envConfigDir: dir, envAPIURL: "https://gembo.example.com/"}, "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, `run "gembo -api https://gembo.example.com auth login"`)
}

// A sessions file that others can read is not used, and the token is not shown.
func TestAFileOthersCanReadStopsEveryCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows has no mode bits")
	}
	e := newAuthEnv(t)
	e.login()
	e.f.mu.Lock()
	e.f.calls = nil
	e.f.mu.Unlock()
	if err := os.Chmod(e.store().path(), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"positions", "list"}, {"auth", "status"}, {"auth", "logout"}} {
		r := e.run("", args...)
		wantCode(t, r, 1)
		mustContain(t, strings.Join(args, " "), r.stderr, "chmod 600")
		mustNotContain(t, strings.Join(args, " "), r.stdout+r.stderr, e.token())
	}
	r := e.run(testPassword+"\n", "auth", "login", "-email", testEmail, "-password-stdin")
	wantCode(t, r, 1)
	e.nothingSent()
}

// ---- status ----

func TestStatusSaysWhoIsSignedInUntilWhenAndAsksTheAPI(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.now = clock.Add(time.Hour)

	r := e.run("", "auth", "status")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"API         "+e.key(),
		"Signed in   yes, as "+testEmail+" (stored session)",
		"Ends        2026-12-10T10:00:00Z (in 23h 0m)",
		"Can resume  yes")
	mustNotContain(t, "output", r.stdout+r.stderr, e.token())
	if got := e.f.askedFor("GET", "/v1/account"); len(got) != 1 || got[0].Auth != "Bearer "+e.token() {
		t.Fatalf("account requests = %+v, want one carrying the session's token", got)
	}
}

func TestStatusWithoutASessionSendsNothingAndExits1(t *testing.T) {
	e := newAuthEnv(t)
	r := e.run("", "auth", "status")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Signed in   NO: not signed in", "auth login")
	e.nothingSent()
}

func TestStatusOfAnEndedSessionDoesNotAskTheAPI(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.now = clock.Add(25 * time.Hour)
	r := e.run("", "auth", "status")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Signed in   NO: the session ended 2026-12-10T10:00:00Z (1h 0m ago)")
	if got := e.f.askedFor("GET", "/v1/account"); len(got) != 0 {
		t.Fatalf("an ended token was sent: %+v", got)
	}
}

// A token that looks fine here can still be refused, after the API's signing
// key was changed, so the answer is the API's.
func TestStatusSaysWhenTheAPIDoesNotAcceptTheSession(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.setIssued(fakeJWT(clock.Add(48 * time.Hour))) // the API now knows another token

	r := e.run("", "auth", "status")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Signed in   NO: the API does not accept the stored session", "auth login")
}

func TestStatusSaysWhenItCouldNotAskTheAPI(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.srv.Close()

	r := e.run("", "auth", "status")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Signed in   NO: could not ask the API")
}

func TestStatusOfAnEnvironmentToken(t *testing.T) {
	e := newAuthEnv(t)
	e.env[envToken] = e.token()
	r := e.run("", "auth", "status")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed in   yes, as "+testEmail+" ("+envToken+")", "Ends        2026-12-10T10:00:00Z")

	e.env[envToken] = "not-the-one"
	r = e.run("", "auth", "status")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "does not accept the token in "+envToken)
}

func TestStatusListsTheSessionsOfOtherAPIs(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.seed("https://gembo.example.com", session{Email: "prod@example.test", Token: "seeded-secret-1", ExpiresAt: clock.Add(2 * time.Hour)})
	e.seed("https://old.example.com", session{Email: "old@example.test", Token: "seeded-secret-2", ExpiresAt: clock.Add(-3 * time.Hour)})
	e.seed("https://opaque.example.com", session{Email: "opaque@example.test", Token: "seeded-secret-3"})

	r := e.run("", "auth", "status")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Other stored sessions:",
		"https://gembo.example.com  prod@example.test  ends in 2h 0m",
		"https://old.example.com  old@example.test  ended 3h 0m ago",
		"https://opaque.example.com  opaque@example.test  no end stated")
	mustNotContain(t, "stdout", r.stdout, "Other stored sessions:\n  "+e.key())
	mustNotContain(t, "output", r.stdout+r.stderr, e.token(), "seeded-secret")
}

func TestStatusJSON(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.seed("https://gembo.example.com", session{Email: "prod@example.test", Token: "t", ExpiresAt: clock.Add(time.Hour)})

	r := e.run("", "-json", "auth", "status")
	wantCode(t, r, 0)
	var out struct {
		API       string                 `json:"api"`
		SignedIn  bool                   `json:"signed_in"`
		Source    string                 `json:"source"`
		Email     string                 `json:"email"`
		ExpiresAt time.Time              `json:"expires_at"`
		CanResume *bool                  `json:"can_resume"`
		Problem   string                 `json:"problem"`
		Others    []struct{ API string } `json:"other_sessions"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if out.API != e.key() || !out.SignedIn || out.Source != "session" || out.Email != testEmail || out.CanResume == nil || !*out.CanResume ||
		!out.ExpiresAt.Equal(clock.Add(24*time.Hour)) || out.Problem != "" || len(out.Others) != 1 || out.Others[0].API != "https://gembo.example.com" {
		t.Fatalf("status -json = %+v", out)
	}
	mustNotContain(t, "stdout", r.stdout, e.token())

	// A failed status still prints its answer, and exits 1.
	e.now = clock.Add(48 * time.Hour)
	r = e.run("", "-json", "auth", "status")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, `"signed_in": false`, `"problem"`)
}

// ---- logout ----

func TestLogoutEndsTheTokenAtTheAPIAndThenForgetsIt(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	token := e.token()

	// The API is asked while the session is still kept: a copy that is forgotten
	// first could not be asked again if the API cannot be reached.
	var keptWhenAsked bool
	e.onLogout = func() {
		_, err := os.Stat(e.store().path())
		keptWhenAsked = err == nil
	}

	r := e.run("", "auth", "logout")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key(), "The API ended the token")
	mustNotContain(t, "output", r.stdout+r.stderr, token, "cannot revoke", "NOT ended")
	if !keptWhenAsked {
		t.Error("the session was forgotten before the API was asked to end its token")
	}
	e.noSessionFile() // the last session takes the file with it

	asked := e.f.askedFor(http.MethodPost, "/v1/auth/logout")
	if len(asked) != 1 || asked[0].Auth != "Bearer "+token {
		t.Fatalf("logout requests = %+v, want one carrying the stored token", asked)
	}
	if got := len(e.f.asked()); got != 1 {
		t.Errorf("requests = %+v, want only the logout", e.f.asked())
	}

	// A copy of the token is dead: the API no longer accepts it.
	e.env[envToken] = token
	r = e.run("", "auth", "status")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "does not accept the token in "+envToken)
	delete(e.env, envToken)

	r = e.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in")
}

func TestLogoutWhenTheAPICannotBeReachedForgetsTheSessionAndSaysTheTokenStaysValid(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	token := e.token()
	e.f.srv.Close()

	r := e.run("", "auth", "logout")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key())
	mustContain(t, "stderr", r.stderr, "the token for "+e.key()+" was NOT ended",
		"Anyone who copied it can use it until it expires (2026-12-10T10:00:00Z, in 1d 0h)")
	mustNotContain(t, "output", r.stdout+r.stderr, token, "The API ended the token")
	e.noSessionFile()
}

func TestLogoutWhenTheAPIWillNotEndTheTokenSaysSoInItsOwnWords(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.on("POST /v1/auth/logout", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "auth_unavailable", "the token could not be ended: it stays valid until it expires")
	})

	r := e.run("", "auth", "logout")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "NOT ended", "auth_unavailable", "it stays valid until it expires", "in 1d 0h")
	e.noSessionFile()
}

func TestLogoutOfATokenTheAPIAlreadyRefusesIsNotAFailure(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	// Ended before, or signed with a key the API no longer has: dead either way.
	e.f.on("POST /v1/auth/logout", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusUnauthorized, "unauthorized", "token was ended: sign in again")
	})

	r := e.run("", "auth", "logout")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key(), "The token had already ended")
	mustNotContain(t, "output", r.stdout+r.stderr, "NOT ended")
	e.noSessionFile()
}

func TestLogoutAsksNothingOfAnAPIWhoseTokenHasEnded(t *testing.T) {
	e := newAuthEnv(t)
	e.seed(e.key(), session{Email: testEmail, Token: fakeJWT(clock.Add(-time.Hour)), ExpiresAt: clock.Add(-time.Hour)})

	r := e.run("", "auth", "logout")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key(), "The token had already ended")
	e.nothingSent()
	e.noSessionFile()
}

func TestLogoutOfAnAPIThatHasNoLogoutRouteSaysItIsOlder(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.on("POST /v1/auth/logout", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })

	r := e.run("", "auth", "logout")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "NOT ended", "no logout route", "older than this gembo")
	e.noSessionFile()
}

func TestLogoutOfATokenThatStatesNoEndSaysSo(t *testing.T) {
	e := newAuthEnv(t)
	e.setIssued(strings.Join([]string{"e30", "eyJzdWIiOiJ1c2VyLTEifQ", "c2ln"}, ".")) // {} . {"sub":"user-1"} . sig
	e.login()
	e.f.on("POST /v1/auth/logout", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "auth_unavailable", "try again")
	})

	r := e.run("", "auth", "logout")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "NOT ended", "the token states no end")
}

func TestLogoutLeavesTheSessionsOfOtherAPIs(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.seed("https://gembo.example.com", session{Email: "prod@example.test", Token: "prod-token"})

	wantCode(t, e.run("", "auth", "logout"), 0)
	sessions := e.sessions()
	if len(sessions) != 1 || sessions["https://gembo.example.com"].Token != "prod-token" {
		t.Fatalf("sessions after logout = %+v", sessions)
	}
	// Nothing was sent to the other API: it is not the one in use.
	for _, c := range e.f.asked() {
		if strings.Contains(c.Auth, "prod-token") {
			t.Errorf("the other API's token was sent to this API: %+v", c)
		}
	}
}

// The API is asked over the network, and for as long as the timeout. A sign-in
// to another API made in that time is in the file the logout saves.
func TestLogoutDoesNotLoseASignInMadeWhileTheAPIWasBeingAsked(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.onLogout = func() {
		file, err := e.store().load()
		if err != nil {
			t.Errorf("load sessions: %v", err)
			return
		}
		file.Sessions["https://gembo.example.com"] = session{Email: "prod@example.test", Token: "prod-token"}
		if err := e.store().save(file); err != nil {
			t.Errorf("save sessions: %v", err)
		}
	}

	wantCode(t, e.run("", "auth", "logout"), 0)
	sessions := e.sessions()
	if len(sessions) != 1 || sessions["https://gembo.example.com"].Token != "prod-token" {
		t.Fatalf("sessions after logout = %+v, want only the one signed in meanwhile", sessions)
	}
}

func TestLogoutWhenNotSignedInIsNotAnError(t *testing.T) {
	e := newAuthEnv(t)
	r := e.run("", "auth", "logout")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Not signed in to "+e.key(), "nothing to remove")
	e.nothingSent()

	e.seed("https://gembo.example.com", session{Token: "prod-token"})
	wantCode(t, e.run("", "auth", "logout"), 0)
	if len(e.sessions()) != 1 {
		t.Fatalf("a logout of an API with no session removed another: %+v", e.sessions())
	}
	e.nothingSent()
}

// Each token goes only to the API it was issued by, also when every session is
// ended at once.
func TestLogoutAllEndsEverySessionAtItsOwnAPI(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	token := e.token()

	other := newFakeAPI(t)
	other.onData("POST /v1/auth/logout", http.StatusOK, map[string]bool{"revoked": true})
	otherKey := mustParseURL(t, other.srv.URL)
	e.seed(otherKey, session{Email: "prod@example.test", Token: "prod-token", ExpiresAt: clock.Add(3 * time.Hour)})

	r := e.run("", "auth", "logout", "-all")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key()+". The API ended the token",
		"Signed out of "+otherKey+". The API ended the token")
	e.noSessionFile()

	if asked := e.f.askedFor(http.MethodPost, "/v1/auth/logout"); len(asked) != 1 || asked[0].Auth != "Bearer "+token {
		t.Errorf("requests to the first API = %+v, want one with its own token", asked)
	}
	if asked := other.askedFor(http.MethodPost, "/v1/auth/logout"); len(asked) != 1 || asked[0].Auth != "Bearer prod-token" {
		t.Errorf("requests to the other API = %+v, want one with its own token", asked)
	}

	r = e.run("", "auth", "logout", "-all")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "nothing was removed")
}

// One API that cannot end its token does not stop the others from being ended,
// and every session is forgotten all the same.
func TestLogoutAllSaysWhichAPIDidNotEndItsToken(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	other := newFakeAPI(t)
	other.on("POST /v1/auth/logout", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "auth_unavailable", "redis is down")
	})
	otherKey := mustParseURL(t, other.srv.URL)
	e.seed(otherKey, session{Email: "prod@example.test", Token: "prod-token", ExpiresAt: clock.Add(3 * time.Hour)})

	r := e.run("", "auth", "logout", "-all")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key()+". The API ended the token", "Signed out of "+otherKey)
	mustContain(t, "stderr", r.stderr, "the token for "+otherKey+" was NOT ended", "redis is down", "in 3h 0m")
	mustNotContain(t, "stderr", r.stderr, "the token for "+e.key()+" was NOT ended")
	e.noSessionFile()
}

// Getting out must not depend on the file being whole or private. The tokens in
// a file that cannot be read are not known, so they are not asked to end, and
// that is said.
func TestLogoutAllRemovesAFileThatCannotBeRead(t *testing.T) {
	e := newAuthEnv(t)
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.store().path(), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The one-API logout cannot tell which session is whose, and says why.
	wantCode(t, e.run("", "auth", "logout"), 1)

	r := e.run("", "auth", "logout", "-all")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Removed the sessions file")
	e.noSessionFile()
	e.nothingSent()
}

// The token in GEMBO_TOKEN is the script's and is never sent to be ended: the
// session that is forgotten is the stored one.
func TestLogoutSaysWhenAnEnvironmentTokenStillSignsInAndSendsOnlyTheStoredOne(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	stored := e.token()
	e.env[envToken] = "script-token"

	r := e.run("", "auth", "logout")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, envToken, "still signs this shell in")
	asked := e.f.askedFor(http.MethodPost, "/v1/auth/logout")
	if len(asked) != 1 || asked[0].Auth != "Bearer "+stored {
		t.Fatalf("logout requests = %+v, want one with the stored token and not %s", asked, envToken)
	}
}

func TestLogoutJSON(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	r := e.run("", "-json", "auth", "logout")
	wantCode(t, r, 0)
	var out struct {
		Removed  []string `json:"removed"`
		Sessions []struct {
			API       string    `json:"api"`
			Token     string    `json:"token"`
			Reason    string    `json:"reason"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || len(out.Removed) != 1 || out.Removed[0] != e.key() {
		t.Fatalf("logout -json = %q, %v", r.stdout, err)
	}
	if len(out.Sessions) != 1 || out.Sessions[0].API != e.key() || out.Sessions[0].Token != "revoked" {
		t.Fatalf("sessions = %+v, want the one signed out, revoked", out.Sessions)
	}
	mustNotContain(t, "stdout", r.stdout, e.token())

	r = e.run("", "-json", "auth", "logout")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, `"removed": []`, `"sessions": []`)
}

// ---- logout everywhere (issue #112) ----

func TestLogoutEverywhereAsksTheAPIToEndEveryTokenOfTheUserAndForgetsTheSession(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	token := e.token()
	var keptWhenAsked bool
	e.onLogout = func() {
		_, err := os.Stat(e.store().path())
		keptWhenAsked = err == nil
	}

	r := e.run("", "auth", "logout", "-everywhere")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key(), "The API ended every token of this user, on every machine",
		"within a second", "sign in again")
	mustNotContain(t, "output", r.stdout+r.stderr, token, "NOT ended")
	if !keptWhenAsked {
		t.Error("the session was forgotten before the API was asked")
	}
	e.noSessionFile()

	if got := askedExactly(e.f, http.MethodPost, "/v1/auth/logout"); len(got) != 0 {
		t.Errorf("-everywhere also asked for the one-token logout: %+v", got)
	}
	asked := askedExactly(e.f, http.MethodPost, "/v1/auth/logout-all")
	if len(asked) != 1 || asked[0].Auth != "Bearer "+token {
		t.Fatalf("logout-all requests = %+v, want one carrying the stored token", asked)
	}
	e.mu.Lock()
	ended := e.endedEverywhere
	e.mu.Unlock()
	if !ended {
		t.Error("the API was not told to end every token")
	}
}

// askedExactly is askedFor without the prefix: "/v1/auth/logout" would also
// match "/v1/auth/logout-all".
func askedExactly(f *fakeAPI, method, path string) []recorded {
	var out []recorded
	for _, c := range f.asked() {
		if c.Method == method && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

// Without the flag only the one token is asked about.
func TestLogoutWithoutEverywhereNeverAsksForEverything(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	wantCode(t, e.run("", "auth", "logout"), 0)
	if got := askedExactly(e.f, http.MethodPost, "/v1/auth/logout-all"); len(got) != 0 {
		t.Fatalf("a plain logout asked the API to end every token: %+v", got)
	}
	if got := askedExactly(e.f, http.MethodPost, "/v1/auth/logout"); len(got) != 1 {
		t.Fatalf("a plain logout asked for the one-token logout %d times, want 1", len(got))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.endedEverywhere {
		t.Error("a plain logout ended every token of the user")
	}
}

func TestLogoutEverywhereWhenTheAPICannotBeReachedSaysNothingWasEnded(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	token := e.token()
	e.f.srv.Close()

	r := e.run("", "auth", "logout", "-everywhere")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key())
	mustContain(t, "stderr", r.stderr, "the tokens of this user at "+e.key()+" were NOT ended",
		"Anyone who copied one can use it until it expires (the one stored here: 2026-12-10T10:00:00Z, in 1d 0h)")
	mustNotContain(t, "output", r.stdout+r.stderr, token, "The API ended every token")
	e.noSessionFile()
}

// The API cannot end the tokens of a user it cannot identify, so a stored token
// it refuses ends nothing: that is a failure, unlike a plain logout of a dead
// token, which is finished.
func TestLogoutEverywhereWithATokenTheAPIRefusesIsNotASuccess(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.on("POST /v1/auth/logout-all", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusUnauthorized, "unauthorized", "token was ended: sign in again")
	})

	r := e.run("", "auth", "logout", "-everywhere")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key())
	mustContain(t, "stderr", r.stderr, "the other tokens of this user at "+e.key()+" were NOT ended",
		"no longer accepts the stored token", "They stay valid until they expire", "Sign in, then run this again")
	mustNotContain(t, "output", r.stdout+r.stderr, "had already ended", "The API ended every token")
	e.noSessionFile()
}

func TestLogoutEverywhereWithAnExpiredTokenAsksNothingAndSaysSo(t *testing.T) {
	e := newAuthEnv(t)
	e.seed(e.key(), session{Email: testEmail, Token: fakeJWT(clock.Add(-time.Hour)), ExpiresAt: clock.Add(-time.Hour)})

	r := e.run("", "auth", "logout", "-everywhere")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "the other tokens of this user at "+e.key()+" were NOT ended", "has expired")
	e.nothingSent()
	e.noSessionFile()
}

func TestLogoutEverywhereOfAnAPIThatHasNoSuchRouteSaysItIsOlder(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.on("POST /v1/auth/logout-all", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })

	r := e.run("", "auth", "logout", "-everywhere")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "NOT ended", "no logout-everywhere route", "older than this gembo")
	e.noSessionFile()
}

func TestLogoutEverywhereWhenTheAPIWillNotRecordItSaysTheTokensStayValid(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.on("POST /v1/auth/logout-all", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusServiceUnavailable, "auth_unavailable", "the tokens could not be ended: they stay valid until they expire")
	})
	r := e.run("", "auth", "logout", "-everywhere")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "NOT ended", "auth_unavailable", "they stay valid until they expire")
	e.noSessionFile()
}

// -all -everywhere asks each API about its own user, with its own token.
func TestLogoutAllEverywhereAsksEachAPIWithItsOwnToken(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	token := e.token()
	other := newFakeAPI(t)
	other.onData("POST /v1/auth/logout-all", http.StatusOK, map[string]bool{"revoked": true})
	otherKey := mustParseURL(t, other.srv.URL)
	e.seed(otherKey, session{Email: "prod@example.test", Token: "prod-token", ExpiresAt: clock.Add(3 * time.Hour)})

	r := e.run("", "auth", "logout", "-all", "-everywhere")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed out of "+e.key()+". The API ended every token of this user",
		"Signed out of "+otherKey+". The API ended every token of this user")
	e.noSessionFile()
	if asked := e.f.askedFor(http.MethodPost, "/v1/auth/logout-all"); len(asked) != 1 || asked[0].Auth != "Bearer "+token {
		t.Errorf("requests to the first API = %+v, want one with its own token", asked)
	}
	if asked := other.askedFor(http.MethodPost, "/v1/auth/logout-all"); len(asked) != 1 || asked[0].Auth != "Bearer prod-token" {
		t.Errorf("requests to the other API = %+v, want one with its own token", asked)
	}
}

func TestLogoutEverywhereJSON(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	r := e.run("", "-json", "auth", "logout", "-everywhere")
	wantCode(t, r, 0)
	var out struct {
		Sessions []struct {
			Token      string `json:"token"`
			Everywhere bool   `json:"everywhere"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || len(out.Sessions) != 1 {
		t.Fatalf("logout -everywhere -json = %q, %v", r.stdout, err)
	}
	if got := out.Sessions[0]; got.Token != "revoked" || !got.Everywhere {
		t.Fatalf("session = %+v, want revoked, everywhere", got)
	}

	// A token the API refuses is "not_asked", not "already_ended".
	e.login()
	e.f.on("POST /v1/auth/logout-all", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusUnauthorized, "unauthorized", "token was ended: sign in again")
	})
	r = e.run("", "-json", "auth", "logout", "-everywhere")
	wantCode(t, r, 1)
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || len(out.Sessions) != 1 || out.Sessions[0].Token != "not_asked" {
		t.Fatalf("logout -everywhere -json with a refused token = %q, %v, want not_asked", r.stdout, err)
	}
}

func TestLogoutJSONSaysWhenATokenIsStillValid(t *testing.T) {
	e := newAuthEnv(t)
	e.login()
	e.f.srv.Close()

	r := e.run("", "-json", "auth", "logout")
	wantCode(t, r, 1)
	var out struct {
		Sessions []struct {
			Token     string    `json:"token"`
			Reason    string    `json:"reason"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || len(out.Sessions) != 1 {
		t.Fatalf("logout -json = %q, %v", r.stdout, err)
	}
	got := out.Sessions[0]
	if got.Token != "still_valid" || got.Reason == "" || !got.ExpiresAt.Equal(clock.Add(24*time.Hour)) {
		t.Fatalf("session = %+v, want still_valid with a reason and the token's end", got)
	}
}

// ---- usage ----

func TestAuthUsageErrorsExit2AndSendNothing(t *testing.T) {
	e := newAuthEnv(t)
	for _, args := range [][]string{
		{"auth"},
		{"auth", "nope"},
		{"auth", "login", "extra"},
		{"auth", "status", "extra"},
		{"auth", "logout", "extra"},
		{"auth", "logout", "-everywhere", "extra"},
		{"auth", "login", "-nope"},
		{"auth", "login", "-email"},
	} {
		r := e.run("", args...)
		if r.code != 2 {
			t.Errorf("%v: exit status = %d, want 2\n%s", args, r.code, r.stderr)
		}
	}
	e.nothingSent()
}

func TestAuthHelpIsPrintedAndExits0(t *testing.T) {
	e := newAuthEnv(t)
	for _, sub := range []string{"login", "status", "logout"} {
		r := e.run("", "auth", sub, "-h")
		wantCode(t, r, 0)
		mustContain(t, "auth "+sub+" -h", r.stderr, "Usage: gembo auth "+sub)
	}
	mustContain(t, "usage", e.run("", "-h").stderr, "auth login", "auth status", "auth logout", "-everywhere", envConfigDir)
	mustContain(t, "auth logout -h", e.run("", "auth", "logout", "-h").stderr, "-everywhere", "every token of the signed-in user")
}

// Nothing a person types, and nothing the API answers, shows up as a terminal
// control sequence.
func TestStatusCleansWhatItPrints(t *testing.T) {
	e := newAuthEnv(t)
	e.seed("https://gembo.example.com", session{Email: "evil\x1b[31m@example.test", Token: "t", ExpiresAt: clock.Add(time.Hour)})
	r := e.run("", "auth", "status")
	mustNotContain(t, "stdout", r.stdout, "\x1b")
}
