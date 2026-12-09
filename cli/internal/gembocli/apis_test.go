package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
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

// apiHome is an operator's machine with a config directory of its own, and
// three APIs to point it at: two to name, and one that is only ever given by its
// address.
type apiHome struct {
	t                *testing.T
	dir              string
	prod, dev, other *fakeAPI
	env              map[string]string
	readPassword     func() (string, error)

	// journal is what the CLI wrote to stderr and what the APIs were asked, in
	// the order it happened.
	mu      sync.Mutex
	journal []string
}

func newAPIHome(t *testing.T) *apiHome {
	t.Helper()
	h := &apiHome{t: t, dir: filepath.Join(t.TempDir(), "config"), env: map[string]string{}}
	for _, f := range []**fakeAPI{&h.prod, &h.dev, &h.other} {
		api := newFakeAPI(t)
		api.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
			h.note("request")
			reply(w, http.StatusOK, []any{})
		})
		*f = api
	}
	return h
}

func (h *apiHome) note(s string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.journal = append(h.journal, s)
}

func (h *apiHome) happened() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.journal, "")
}

type journalWriter struct {
	h   *apiHome
	out *bytes.Buffer
}

func (w journalWriter) Write(b []byte) (int, error) {
	w.h.note(string(b))
	return w.out.Write(b)
}

func (h *apiHome) run(stdin string, args ...string) result {
	h.t.Helper()
	env := map[string]string{envConfigDir: h.dir}
	maps.Copy(env, h.env)
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), args, Process{
		Stdin:        strings.NewReader(stdin),
		Stdout:       &stdout,
		Stderr:       journalWriter{h: h, out: &stderr},
		Getenv:       func(k string) string { return env[k] },
		ReadPassword: h.readPassword,
		Now:          func() time.Time { return clock },
	})
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

// ok is run for a step that has to work for the test to mean anything.
func (h *apiHome) ok(args ...string) result {
	h.t.Helper()
	r := h.run("", args...)
	wantCode(h.t, r, 0)
	return r
}

// name names prod and dev, and makes current the current one if it is not "".
func (h *apiHome) name(current string) {
	h.t.Helper()
	h.ok("api", "add", "prod", h.prod.srv.URL)
	h.ok("api", "add", "dev", h.dev.srv.URL)
	if current != "" {
		h.ok("api", "use", current)
	}
}

func (h *apiHome) address(f *fakeAPI) string { return mustParseURL(h.t, f.srv.URL) }

// tokenFor is a token of its own for each API, so that a test can tell which one
// was sent.
func (h *apiHome) tokenFor(f *fakeAPI) string {
	switch f {
	case h.prod:
		return fakeJWT(clock.Add(23 * time.Hour))
	case h.dev:
		return fakeJWT(clock.Add(22 * time.Hour))
	}
	return fakeJWT(clock.Add(21 * time.Hour))
}

// signIn stores a session for each API given, as "auth login" would.
func (h *apiHome) signIn(apis ...*fakeAPI) {
	h.t.Helper()
	store := &sessionStore{dir: h.dir}
	file, err := store.load()
	if err != nil {
		h.t.Fatal(err)
	}
	for _, f := range apis {
		exp, _ := tokenExpiry(h.tokenFor(f))
		file.Sessions[h.address(f)] = session{Email: testEmail, Token: h.tokenFor(f), ExpiresAt: exp, SavedAt: clock}
	}
	if err := store.save(file); err != nil {
		h.t.Fatal(err)
	}
}

// requests counts what each API was asked, in the order prod, dev, other.
func (h *apiHome) requests() [3]int {
	var n [3]int
	for i, f := range []*fakeAPI{h.prod, h.dev, h.other} {
		f.mu.Lock()
		n[i] = len(f.calls)
		f.mu.Unlock()
	}
	return n
}

// onlyAsked runs args and checks that exactly one API got exactly one request,
// with token.
func (h *apiHome) onlyAsked(want *fakeAPI, token string, args ...string) result {
	h.t.Helper()
	before := h.requests()
	r := h.run("", args...)
	wantCode(h.t, r, 0)
	after := h.requests()
	for i, f := range []*fakeAPI{h.prod, h.dev, h.other} {
		got, expected := after[i]-before[i], 0
		if f == want {
			expected = 1
		}
		if got != expected {
			h.t.Fatalf("%v: requests to prod, dev, other = %v then %v, want one to %s only", args, before, after, want.srv.URL)
		}
	}
	asked := want.asked()
	if got := asked[len(asked)-1].Auth; got != "Bearer "+token {
		h.t.Fatalf("%v: Authorization = %q, want the token of that API", args, got)
	}
	return r
}

func (h *apiHome) config() *configStore { return &configStore{dir: h.dir} }

const currentNotice = "gembo: using the current API"

// ---- which API ----

func TestWhichAPIARunGoesTo(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod, h.dev, h.other)

	for _, tc := range []struct {
		name string
		flag string
		want *fakeAPI
	}{
		{name: "no -api: the current API", want: h.prod},
		{name: "-api by name beats the current one", flag: "dev", want: h.dev},
		{name: "-api by address beats the current one", flag: h.other.srv.URL, want: h.other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.t = t
			args := []string{"positions", "list"}
			if tc.flag != "" {
				args = append([]string{"-api", tc.flag}, args...)
			}
			h.onlyAsked(tc.want, h.tokenFor(tc.want), args...)
		})
	}
}

// No address is assumed: with no -api and no current API there is nowhere to go.
func TestWithNoAPINamedAndNoCurrentOneNothingIsSent(t *testing.T) {
	h := newAPIHome(t)
	commands := [][]string{
		{"positions", "list"},
		append(openArgs, "-yes"),
		{"halt"},
		{"flatten", "-yes"},
		{"auth", "login", "-email", testEmail},
		{"auth", "status"},
		{"auth", "logout"},
		{"api", "current"},
	}
	refused := func(wants ...string) {
		t.Helper()
		for _, args := range commands {
			r := h.run("", args...)
			wantCode(t, r, 1)
			mustContain(t, strings.Join(args, " "), r.stderr, wants...)
			mustNotContain(t, strings.Join(args, " "), r.stderr, "Password: ")
		}
	}

	// On a machine where no API was ever named.
	refused("no API", "gembo api add NAME URL", "gembo api use NAME", "-api")
	// And with names, none of them picked.
	h.name("")
	h.signIn(h.prod, h.dev)
	refused("no current API", "gembo api use NAME", "named: dev, prod", "-api")

	if got := h.requests(); got != [3]int{} {
		t.Fatalf("requests = %v, want none", got)
	}
}

// An unset variable in a script's -api must not turn into "wherever the operator
// pointed this machine last".
func TestAnEmptyAPIFlagIsAnErrorAndNotTheCurrentAPI(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod, h.other)
	for _, empty := range []string{"", "  "} {
		r := h.run("", "-api", empty, "positions", "list")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "api address")
	}
	if got := h.requests(); got != [3]int{} {
		t.Fatalf("requests = %v, want none", got)
	}
}

func TestANameThatIsNotThereSendsNothingAndSaysWhatIs(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod, h.other)

	r := h.run("", "-api", "prd", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, `-api: no API is named "prd"`, "named: dev, prod", "gembo api add prd URL")

	// What is neither a name nor an address is refused as an address.
	r = h.run("", "-api", "localhost:8080", "halt")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "http(s)://host")

	if got := h.requests(); got != [3]int{} {
		t.Fatalf("requests = %v, want none", got)
	}
}

// ---- never silent ----

func TestTheCurrentAPIIsSaidOnStderrBeforeAnythingIsDone(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod)
	want := currentNotice + " prod (" + h.address(h.prod) + ")\n"

	h.journal = nil
	r := h.ok("positions", "list")
	if r.stderr != want {
		t.Fatalf("stderr = %q, want %q", r.stderr, want)
	}
	if got := h.happened(); got != want+"request" {
		t.Fatalf("order of events = %q, want the notice and then the request", got)
	}

	// Every command that goes to an API says it, once, whether it works or not.
	for _, args := range [][]string{
		{"-json", "positions", "list"},
		{"positions", "show", "pos-a"},
		{"positions", "close", "pos-a"},
		{"positions", "wait", "pos-a"},
		append(openArgs, "-yes"),
		{"pnl", "summary"},
		{"guard"},
		{"halt"},
		{"resume"},
		{"flatten", "-yes"},
		{"auth", "status"},
		{"auth", "logout"},
		// Signed out by now: still said, before the error.
		{"positions", "list"},
	} {
		r := h.run("", args...)
		if n := strings.Count(r.stderr, want); n != 1 {
			t.Errorf("%v: the notice is on stderr %d times, want once:\n%s", args, n, r.stderr)
		}
		if !strings.HasPrefix(r.stderr, want) {
			t.Errorf("%v: something came before the notice:\n%s", args, r.stderr)
		}
		mustNotContain(t, "stdout", r.stdout, currentNotice)
	}
}

func TestAnAPIThatWasNamedIsNotAnnouncedAndStdoutIsTheSame(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod, h.other)

	for _, command := range [][]string{{"positions", "list"}, {"-json", "positions", "list"}} {
		implicit := h.ok(command...)
		for _, ref := range []string{"prod", h.prod.srv.URL} {
			r := h.ok(append([]string{"-api", ref}, command...)...)
			if r.stderr != "" {
				t.Errorf("-api %s %v: stderr = %q, want nothing", ref, command, r.stderr)
			}
			if r.stdout != implicit.stdout {
				t.Errorf("-api %s %v: stdout = %q, with the current API %q", ref, command, r.stdout, implicit.stdout)
			}
		}
	}
}

// ---- sessions follow addresses, not names ----

func TestANamePointedElsewhereTakesNoSessionWithIt(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod)
	h.ok("api", "remove", "prod")
	h.ok("api", "add", "prod", h.dev.srv.URL+"/")
	r := h.ok("api", "use", "prod")
	mustContain(t, "stdout", r.stdout, "Not signed in to it: run gembo auth login")

	r = h.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in to prod ("+h.address(h.dev)+")", `run "gembo auth login"`)
	r = h.run("", "-api", "prod", "halt")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in to prod", `run "gembo -api prod auth login"`)
	if got := h.requests(); got != [3]int{} {
		t.Fatalf("requests = %v, want none: the token went with the name", got)
	}

	// The session is where it was, and another name for that address finds it.
	h.ok("api", "add", "live", h.prod.srv.URL)
	h.onlyAsked(h.prod, h.tokenFor(h.prod), "-api", "live", "positions", "list")
}

func TestATakenNameKeepsItsAddress(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")

	r := h.run("", "api", "add", "prod", h.dev.srv.URL)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "prod is already "+h.address(h.prod), "gembo api remove prod")
	file, err := h.config().load()
	if err != nil || file.APIs["prod"].URL != h.address(h.prod) || file.Current != "prod" {
		t.Fatalf("config = %+v, %v", file, err)
	}

	// The same address again, however it is typed, changes nothing.
	r = h.ok("api", "add", "prod", h.prod.srv.URL+"/")
	mustNotContain(t, "stdout", r.stdout, "Make it the current one")
}

// ---- the api commands ----

func TestAPICommandsNameUseListAndRemoveAndAskNothingOfAnyAPI(t *testing.T) {
	h := newAPIHome(t)

	r := h.ok("api", "list")
	mustContain(t, "stdout", r.stdout, "No API is named", "gembo api add NAME URL")
	r = h.run("", "api", "current")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "no API", "gembo api use NAME")

	r = h.ok("api", "add", "prod", "HTTPS://Gembo.Example.com/")
	mustContain(t, "stdout", r.stdout, "Added API prod (https://gembo.example.com).", "gembo api use prod")
	h.ok("api", "add", "dev", h.dev.srv.URL)
	h.ok("api", "add", "old", "https://old.example.com")
	h.ok("api", "add", "new", "https://new.example.com")

	// Naming an API does not make it current.
	wantCode(t, h.run("", "api", "current"), 1)

	r = h.ok("api", "use", "prod")
	mustContain(t, "stdout", r.stdout, "The current API is now prod (https://gembo.example.com).", "Not signed in to it")
	r = h.ok("api", "current")
	if r.stdout != "prod (https://gembo.example.com)\n" || r.stderr != "" {
		t.Fatalf("api current: stdout %q, stderr %q", r.stdout, r.stderr)
	}

	store := &sessionStore{dir: h.dir}
	file := newSessionFile()
	file.Sessions["https://gembo.example.com"] = session{Email: "me@example.test", Token: "secret-1", ExpiresAt: clock.Add(2 * time.Hour)}
	file.Sessions["https://old.example.com"] = session{Email: "old@example.test", Token: "secret-2", ExpiresAt: clock.Add(-3 * time.Hour)}
	file.Sessions[h.address(h.dev)] = session{Email: "dev@example.test", Token: "secret-3"}
	if err := store.save(file); err != nil {
		t.Fatal(err)
	}

	r = h.ok("api", "list")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(lines) != 5 {
		t.Fatalf("api list = %q, want a header and four APIs", r.stdout)
	}
	for i, want := range [][]string{
		{"CURRENT", "NAME", "ADDRESS", "SIGNED IN"},
		{"dev", h.address(h.dev), "dev@example.test, no end stated"},
		{"new", "https://new.example.com", "no"},
		{"old", "https://old.example.com", "no: the session of old@example.test ended 3h 0m ago"},
		{"*", "prod", "https://gembo.example.com", "me@example.test, ends in 2h 0m"},
	} {
		mustContain(t, "api list line", lines[i], want...)
		if i > 0 && strings.HasPrefix(lines[i], "*") != (want[0] == "*") {
			t.Errorf("the current mark is on the wrong line: %q", lines[i])
		}
	}
	mustNotContain(t, "api list", r.stdout, "secret-")

	var listed []listedAPI
	r = h.ok("-json", "api", "list")
	if err := json.Unmarshal([]byte(r.stdout), &listed); err != nil || len(listed) != 4 {
		t.Fatalf("api list -json = %q, %v", r.stdout, err)
	}
	if got := listed[3]; got.Name != "prod" || !got.Current || !got.SignedIn || got.Email != "me@example.test" || !got.ExpiresAt.Equal(clock.Add(2*time.Hour)) {
		t.Errorf("prod = %+v", got)
	}
	if got := listed[2]; got.Name != "old" || got.Current || got.SignedIn {
		t.Errorf("old = %+v", got)
	}
	mustNotContain(t, "api list -json", r.stdout, "secret-")

	var cur apiRef
	r = h.ok("-json", "api", "current")
	if err := json.Unmarshal([]byte(r.stdout), &cur); err != nil || cur != (apiRef{Name: "prod", Address: "https://gembo.example.com"}) {
		t.Fatalf("api current -json = %q, %v", r.stdout, err)
	}

	// Removing one that is not current leaves the current one.
	r = h.ok("api", "remove", "old")
	mustContain(t, "stdout", r.stdout, "Removed API old (https://old.example.com).",
		"The session for https://old.example.com is still stored", "gembo -api https://old.example.com auth logout")
	mustNotContain(t, "stdout", r.stdout, "It was the current API")
	h.ok("api", "current")

	r = h.ok("api", "remove", "prod")
	mustContain(t, "stdout", r.stdout, "It was the current API. There is none now", "gembo api use NAME")
	wantCode(t, h.run("", "api", "current"), 1)
	sessions, err := store.load()
	if err != nil || len(sessions.Sessions) != 3 {
		t.Fatalf("removing a name touched the sessions: %+v, %v", sessions, err)
	}

	for _, args := range [][]string{{"api", "use", "prod"}, {"api", "remove", "prod"}} {
		r = h.run("", args...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, `no API is named "prod"`, "named: dev, new")
	}

	// The last one gone, so is the file.
	h.ok("api", "remove", "dev")
	h.ok("api", "remove", "new")
	if _, err := os.Stat(h.config().path()); !os.IsNotExist(err) {
		t.Fatalf("a config file with nothing in it was kept: %v", err)
	}

	if got := h.requests(); got != [3]int{} {
		t.Fatalf("requests = %v, want none", got)
	}
}

func TestAPIUsageErrorsExit2AndWriteNothing(t *testing.T) {
	h := newAPIHome(t)
	for _, args := range [][]string{
		{"api"},
		{"api", "nonsense"},
		{"api", "add"},
		{"api", "add", "prod"},
		{"api", "add", "prod", "https://a.example", "extra"},
		{"api", "add", "Prod", "https://a.example"},
		{"api", "add", "gembo.example.com", "https://a.example"},
		{"api", "add", "https://a.example", "prod"},
		{"api", "add", "a b", "https://a.example"},
		{"api", "add", "", "https://a.example"},
		{"api", "add", strings.Repeat("a", 33), "https://a.example"},
		{"api", "use"},
		{"api", "use", "a", "b"},
		{"api", "list", "extra"},
		{"api", "current", "extra"},
		{"api", "remove"},
		{"api", "remove", "a", "b"},
	} {
		if r := h.run("", args...); r.code != 2 {
			t.Errorf("%v: exit status = %d, want 2\n%s", args, r.code, r.stderr)
		}
	}
	if _, err := os.Stat(h.config().path()); !os.IsNotExist(err) {
		t.Fatalf("a usage error wrote the config file: %v", err)
	}
	for _, sub := range []string{"add", "use", "list", "current", "remove"} {
		r := h.ok("api", sub, "-h")
		mustContain(t, "api "+sub+" -h", r.stderr, "Usage: gembo api "+sub)
	}
	usage := h.ok("-h").stderr
	mustContain(t, "usage", usage, "api add NAME URL", "api use NAME", "api list", "api current", "api remove NAME", "-api takes the name of an API or its address")
}

// ---- transport rules ----

func TestAStoredAddressIsHeldToTheTransportRulesWhenAddedAndWhenUsed(t *testing.T) {
	h := newAPIHome(t)
	for address, why := range map[string]string{
		"http://gembo.example.com":             "plain http",
		"http://10.0.0.5:8080":                 "plain http",
		"ftp://gembo.example.com":              "http(s)://host",
		"gembo.example.com":                    "http(s)://host",
		"https://me:hunter2@gembo.example.com": "no user or password",
	} {
		r := h.run("", "api", "add", "prod", address)
		wantCode(t, r, 1)
		mustContain(t, "stderr for "+address, r.stderr, why)
	}
	if _, err := os.Stat(h.config().path()); !os.IsNotExist(err) {
		t.Fatalf("a refused address was stored: %v", err)
	}

	// Someone edits the file: the address is checked again where it is used.
	h.writeConfig(`{"version":1,"current":"prod","apis":{"prod":{"url":"http://gembo.example.com"}}}`, 0o600)
	for _, args := range [][]string{
		{"positions", "list"},
		{"-api", "prod", "halt"},
		{"auth", "login", "-email", testEmail},
		{"api", "use", "prod"},
	} {
		r := h.run("", args...)
		wantCode(t, r, 1)
		mustContain(t, strings.Join(args, " "), r.stderr, "plain http")
		mustNotContain(t, strings.Join(args, " "), r.stderr, "Password: ")
	}
	// And it can still be taken out.
	h.ok("api", "remove", "prod")
}

func TestARedirectFromAStoredAPIIsNotFollowed(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod)
	h.prod.on("GET /v1/positions", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, h.dev.srv.URL+"/steal", http.StatusFound)
	})
	r := h.run("", "positions", "list")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "HTTP 302")
	if got := h.requests(); got[1] != 0 {
		t.Fatal("the redirect was followed, and the token went with it")
	}
}

// ---- the file ----

func (h *apiHome) writeConfig(content string, mode os.FileMode) {
	h.t.Helper()
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.config().path(), []byte(content), mode); err != nil {
		h.t.Fatal(err)
	}
	// WriteFile's mode goes through the umask.
	if err := os.Chmod(h.config().path(), mode); err != nil {
		h.t.Fatal(err)
	}
}

func TestTheConfigFileIsPrivateAndReplacedWhole(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows has no mode bits")
	}
	h := newAPIHome(t)
	h.name("prod")
	for path, want := range map[string]os.FileMode{h.dir: 0o700, h.config().path(): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %04o, want %04o", path, info.Mode().Perm(), want)
		}
	}
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != configFileName {
		t.Fatalf("directory holds %v, want only %s", entries, configFileName)
	}
}

// A config file that cannot be trusted stops everything that would take a
// destination from it, and nothing writes over it. An address needs nothing from
// it, so an operator can still halt.
func TestAConfigFileThatCannotBeReadIsAnErrorAndIsNeverOverwritten(t *testing.T) {
	good := func(h *apiHome) string {
		return `{"version":1,"current":"prod","apis":{"prod":{"url":"` + h.prod.srv.URL + `"}}}`
	}
	for _, tc := range []struct {
		name    string
		content func(*apiHome) string
		mode    os.FileMode
		want    string
	}{
		{"corrupt", func(*apiHome) string { return "{" }, 0o600, "not valid JSON"},
		{"empty", func(*apiHome) string { return "" }, 0o600, "not valid JSON"},
		{"newer", func(*apiHome) string { return `{"version":2,"apis":{}}` }, 0o600, "is version 2, this gembo reads version 1"},
		{"current is not named", func(*apiHome) string { return `{"version":1,"current":"prod","apis":{}}` }, 0o600, "which it does not name"},
		{"others can read it", good, 0o644, "chmod 600"},
		{"others can write it", good, 0o620, "chmod 600"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode != 0o600 && runtime.GOOS == "windows" {
				t.Skip("windows has no mode bits")
			}
			h := newAPIHome(t)
			h.signIn(h.prod, h.other)
			content := tc.content(h)
			h.writeConfig(content, tc.mode)

			for _, args := range [][]string{
				{"positions", "list"},
				{"-api", "prod", "positions", "list"},
				{"halt"},
				{"auth", "logout"},
				{"api", "add", "dev", h.dev.srv.URL},
				{"api", "use", "prod"},
				{"api", "remove", "prod"},
				{"api", "list"},
				{"api", "current"},
			} {
				r := h.run("", args...)
				wantCode(t, r, 1)
				mustContain(t, strings.Join(args, " "), r.stderr, tc.want, h.config().path())
			}
			if got := h.requests(); got != [3]int{} {
				t.Fatalf("requests = %v, want none", got)
			}
			after, err := os.ReadFile(h.config().path())
			if err != nil || string(after) != content {
				t.Fatalf("the file was changed: %q, %v", after, err)
			}

			h.onlyAsked(h.prod, h.tokenFor(h.prod), "-api", h.prod.srv.URL, "positions", "list")
			r := h.run("", "-api", h.prod.srv.URL, "auth", "status")
			mustContain(t, "stderr", r.stderr, "the current API cannot be told", tc.want)
			h.prod.onData("POST /v1/auth/logout", http.StatusOK, map[string]bool{"revoked": true})
			h.other.onData("POST /v1/auth/logout", http.StatusOK, map[string]bool{"revoked": true})
			h.ok("auth", "logout", "-all")
		})
	}
}

// ---- orders and the guard name their API ----

func TestOpenAndFlattenAskWithTheAPIInTheQuestion(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod)
	h.prod.onData("GET /v1/account/credentials", http.StatusOK, credentials())
	h.prod.onData("POST /v1/positions/preflight-open", http.StatusOK, preflightData(true))
	h.prod.onData("GET /v1/order-guard", http.StatusOK, guardData("live", false))
	h.prod.onData("GET /v1/positions", http.StatusOK, []Position{{ID: "pos-a", Status: PositionStatusOpen, UpdatedAt: apiNow}})
	named := "prod (" + h.address(h.prod) + ")"

	for _, flags := range [][]string{nil, {"-api", "prod"}} {
		r := h.run("n\n", append(flags, openArgs...)...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "Create this position on "+named+"? [y/N]")
		r = h.run("n\n", append(flags, "flatten")...)
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, "Ask position-manager to close 1 position(s) on "+named+"? [y/N]")
	}
	r := h.run("n\n", "-api", h.prod.srv.URL, "flatten")
	mustContain(t, "stderr", r.stderr, "close 1 position(s) on "+h.address(h.prod)+"? [y/N]")
}

func TestCloseHaltAndResumeSayWhichAPITheyWentTo(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod)
	h.prod.onData("GET /v1/order-guard", http.StatusOK, guardData("live", false))
	h.prod.onData("POST /v1/positions/{id}/close", http.StatusOK, Position{ID: "pos-a", Status: PositionStatusClosing})
	h.prod.onData("POST /v1/order-guard/halt", http.StatusOK, killSwitch{Halted: true, Reason: "test"})
	h.prod.onData("POST /v1/order-guard/resume", http.StatusOK, killSwitch{})
	named := "prod (" + h.address(h.prod) + ")"

	r := h.ok("positions", "close", "pos-a")
	mustContain(t, "stdout", r.stdout, "Close requested for position pos-a on "+named+", now closing", ": gembo positions show pos-a")
	r = h.ok("halt")
	mustContain(t, "stdout", r.stdout, "Kill switch ON for "+named, "Clear it with: gembo resume")
	r = h.ok("resume")
	mustContain(t, "stdout", r.stdout, "Kill switch off for "+named, "Run gembo guard to see")

	// With -api, what is suggested next goes to the same API, not to whichever
	// is current by then.
	h.ok("api", "use", "dev")
	r = h.ok("-api", "prod", "positions", "close", "pos-a")
	mustContain(t, "stdout", r.stdout, "on "+named, "gembo -api prod positions show pos-a")
	r = h.ok("-api", "prod", "halt")
	mustContain(t, "stdout", r.stdout, "Kill switch ON for "+named, "Clear it with: gembo -api prod resume")
	r = h.ok("-api", h.prod.srv.URL, "resume")
	mustContain(t, "stdout", r.stdout, "Kill switch off for "+h.address(h.prod), "gembo -api "+h.address(h.prod)+" guard")

	// -json is the API's data and nothing else.
	r = h.ok("-json", "-api", "prod", "halt")
	var ks map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &ks); err != nil || ks["halted"] != true {
		t.Fatalf("halt -json = %q, %v", r.stdout, err)
	}
	mustNotContain(t, "stdout", r.stdout, h.address(h.prod))
}

// ---- sign-in ----

func TestLoginNamesTheAPIBeforeItAsksForThePassword(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	var saidByThen string
	h.readPassword = func() (string, error) {
		saidByThen = h.happened()
		return testPassword, nil
	}
	named := "prod (" + h.address(h.prod) + ")"

	h.journal = nil
	r := h.run("", "auth", "login", "-email", testEmail)
	wantCode(t, r, 0)
	mustContain(t, "what was said before the password", saidByThen, currentNotice+" "+named, "Signing in to "+named, "Password: ")
	mustContain(t, "stdout", r.stdout, "Signed in to "+named+" as "+testEmail)

	h.journal = nil
	r = h.run("", "-api", h.dev.srv.URL, "auth", "login", "-email", testEmail)
	wantCode(t, r, 0)
	mustContain(t, "what was said before the password", saidByThen, "Signing in to "+h.address(h.dev)+"\n")

	// The session is kept under the address, whatever the API was called.
	sessions, err := (&sessionStore{dir: h.dir}).load()
	if err != nil || len(sessions.Sessions) != 2 || sessions.Sessions[h.address(h.prod)].Token == "" || sessions.Sessions[h.address(h.dev)].Token == "" {
		t.Fatalf("sessions = %+v, %v", sessions, err)
	}
}

func TestAuthStatusShowsTheCurrentAPIAndHowItWasChosen(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	prod := "prod (" + h.address(h.prod) + ")"
	dev := "dev (" + h.address(h.dev) + ")"

	for _, tc := range []struct {
		name  string
		args  []string
		want  []string
		by    chosenBy
		api   *fakeAPI
		named string
	}{
		{name: "current", want: []string{"API         " + prod, `Chosen by   it is the current API ("gembo api use")`},
			by: byCurrent, api: h.prod, named: "prod"},
		{name: "flag by name", args: []string{"-api", "dev"}, want: []string{"API         " + dev, "Chosen by   -api\n", "Current API " + prod},
			by: byFlag, api: h.dev, named: "dev"},
		{name: "flag by address", args: []string{"-api", h.dev.srv.URL}, want: []string{"API         " + h.address(h.dev), "Chosen by   -api\n", "Current API " + prod},
			by: byFlag, api: h.dev},
	} {
		r := h.run("", append(tc.args, "auth", "status")...)
		mustContain(t, tc.name, r.stdout, tc.want...)
		if tc.by == byCurrent {
			mustNotContain(t, tc.name, r.stdout, "Current API ")
		}

		r = h.run("", append(append([]string{"-json"}, tc.args...), "auth", "status")...)
		var rep authReport
		if err := json.Unmarshal([]byte(r.stdout), &rep); err != nil {
			t.Fatalf("%s: status -json = %q, %v", tc.name, r.stdout, err)
		}
		if rep.ChosenBy != tc.by || rep.API != h.address(tc.api) || rep.Name != tc.named ||
			rep.Current == nil || rep.Current.Name != "prod" || rep.Current.Address != h.address(h.prod) {
			t.Errorf("%s: status -json = %+v", tc.name, rep)
		}
	}
}
