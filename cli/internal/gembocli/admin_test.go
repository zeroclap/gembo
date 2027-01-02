package gembocli

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// What gembo-admin has is staff's and what it takes to reach their API. A
// command of trading here would be sent with a sign-in of staff's, so the list is
// written out: adding one is a decision (issue #401).
func TestTheCommandsOfEachProgram(t *testing.T) {
	want := []string{"api", "auth", "flush", "guard", "halt", "health", "help", "resume"}
	if got := slices.Sorted(maps.Keys(adminProgram().commands)); !slices.Equal(got, want) {
		t.Errorf("gembo-admin has %v, want %v", got, want)
	}
	// Those gembo still knows by name only say where they are.
	for _, name := range []string{"flush", "guard totals", "halt", "resume"} {
		mustNotContain(t, "the usage of gembo", usageText, "\n  "+name+" ")
	}
}

// For one release gembo says where its staff commands went, and sends nothing
// whatever follows them (issue #401).
func TestGemboSendsNoStaffCommandAndSaysWhichToRun(t *testing.T) {
	f := newFakeAPI(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"halt"}, `"gembo-admin halt"`},
		{[]string{"halt", "-kind", "maintenance", "-message", "Back soon.", "-yes"}, `"gembo-admin halt"`},
		{[]string{"halt", "change", "-notify"}, `"gembo-admin halt change"`},
		{[]string{"halt", "show"}, `"gembo-admin halt show"`},
		{[]string{"halt", "history"}, `"gembo-admin halt history"`},
		{[]string{"resume", "-yes"}, `"gembo-admin resume"`},
		{[]string{"flush", "-yes"}, `"gembo-admin flush"`},
		{[]string{"guard", "totals"}, `"gembo-admin guard totals"`},
		{[]string{"guard", "totals", "-watch"}, `"gembo-admin guard totals"`},
		{[]string{"halt", "-h"}, `"gembo-admin halt"`},
	} {
		r := f.run("y\n", tc.args...)
		wantCode(t, r, 1)
		mustContain(t, strings.Join(tc.args, " "), r.stderr, "nothing was sent", tc.want, "gembo-admin api use NAME")
		mustNotContain(t, strings.Join(tc.args, " "), r.stderr, "[y/N]")
	}
	r := f.run("", "halt")
	mustContain(t, "stderr", r.stderr, "To stop only your own trading: gembo trading pause.")
	r = f.run("", "resume")
	mustContain(t, "stderr", r.stderr, "To end the pause of your own trading: gembo trading resume.")

	r = f.run("", "-json", "halt", "-yes")
	wantCode(t, r, 1)
	var out map[string]failure
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || !strings.Contains(out["error"].Message, "gembo-admin halt") {
		t.Errorf("-json stdout = %q (%v)", r.stdout, err)
	}
	// -admin is gone with them.
	wantCode(t, f.run("", "-admin", "halt"), 2)
	if len(f.calls) != 0 {
		t.Fatalf("gembo asked %+v", f.calls)
	}
}

func TestHelpOfGemboAdmin(t *testing.T) {
	f := newFakeAPI(t)
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"-h"}, []string{"Usage:", "gembo-admin [-api NAME|URL]", "halt change|show|history", "resume", "flush", "guard totals", "auth login", "api use NAME", "the admin API alone"}},
		{[]string{"halt", "-h"}, []string{"Usage: gembo-admin halt", "-reason"}},
		{[]string{"halt", "change", "-h"}, []string{"Usage: gembo-admin halt change", "-notify", "-yes"}},
		{[]string{"resume", "-h"}, []string{"Usage: gembo-admin resume", "-yes"}},
		{[]string{"flush", "-h"}, []string{"Usage: gembo-admin flush", "-yes"}},
		{[]string{"guard", "totals", "-h"}, []string{"Usage: gembo-admin guard totals", "-watch"}},
		{[]string{"health", "-h"}, []string{"Usage: gembo-admin health"}},
		{[]string{"auth", "login", "-h"}, []string{"Usage: gembo-admin auth login", "gembo-admin -api prod auth login"}},
		{[]string{"api", "use", "-h"}, []string{"Usage: gembo-admin api use NAME"}},
	} {
		r := f.runAdmin("", tc.args...)
		wantCode(t, r, 0)
		mustContain(t, strings.Join(tc.args, " ")+" help", r.stderr, tc.want...)
	}
	r := f.runAdmin("", "help")
	wantCode(t, r, 0)
	mustContain(t, "help", r.stdout, "gembo-admin: the command line of Gembo's staff")

	// Of "guard" it has the totals alone: the rest is a user's.
	for _, args := range [][]string{{"guard"}, {"guard", "-watch"}} {
		r := f.runAdmin("", args...)
		wantCode(t, r, 2)
		mustContain(t, strings.Join(args, " "), r.stderr, "gembo-admin guard totals")
	}
	for _, command := range []string{"positions", "trading", "credentials", "flatten", "nonsense"} {
		r := f.runAdmin("", command)
		wantCode(t, r, 2)
		mustContain(t, command, r.stderr, "gembo-admin: unknown command", `Run "gembo-admin -h"`)
	}
	if len(f.calls) != 0 {
		t.Fatalf("help asked %+v", f.calls)
	}
}

// The admin API says which it is, and health of anything else is no answer.
func TestHealthOfGemboAdminTakesTheAdminAPIAlone(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/health", http.StatusOK, AdminHealth{Status: "ok", API: "admin", Environment: "ci"})
	r := f.runAdmin("", "health")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "The admin API "+f.srv.URL+" answers (environment ci).")
	for _, c := range f.asked() {
		if c.Auth != "" {
			t.Errorf("health sent a token: %+v", c)
		}
	}
	r = f.runAdmin("", "-json", "health")
	wantCode(t, r, 0)
	var got AdminHealth
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.API != "admin" {
		t.Errorf("stdout = %s (%v)", r.stdout, err)
	}

	// The trading API answers health too, and names itself no admin API.
	f.onData("GET /v1/health", http.StatusOK, map[string]string{"status": "ok", "environment": "ci"})
	r = f.runAdmin("", "health")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "is not the admin API")
	mustNotContain(t, "stdout", r.stdout, "answers")

	f.onData("GET /v1/health", http.StatusOK, AdminHealth{Status: "starting", API: "admin"})
	r = f.runAdmin("", "health")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not that it is ok")
}

// A password of staff's goes to the admin API alone: the trading API would take
// it too, so gembo-admin asks the API what it is before it asks for one.
func TestGemboAdminSignsInToTheAdminAPIAlone(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/health", http.StatusOK, map[string]string{"status": "ok"})
	dir := filepath.Join(t.TempDir(), "config")
	env := map[string]string{envConfigDir: dir}
	login := f.against("auth", "login", "-email", testEmail, "-password-stdin")

	r := runAdminCLI(t, testPassword+"\n", env, login...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "is not the admin API")
	mustNotContain(t, "stderr", r.stderr, "Signing in")
	for _, c := range f.calls {
		if c.Method == http.MethodPost {
			t.Fatalf("the trading API was sent %+v", c)
		}
	}

	f.onData("GET /v1/health", http.StatusOK, AdminHealth{Status: "ok", API: "admin", Environment: "dev"})
	r = runAdminCLI(t, testPassword+"\n", env, login...)
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Signed in to "+f.srv.URL+" as "+testEmail)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != adminSessionsFileName {
		t.Fatalf("directory holds %v, want only %s", entries, adminSessionsFileName)
	}
	// gembo is not signed in by it.
	r = runCLI(t, "", env, f.against("guard")...)
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in", `run "gembo -api `+f.srv.URL+` auth login"`)
}

// The two programs name their APIs apart: nothing gembo is set to, now or by an
// older gembo, says where gembo-admin sends, and the other way round (issue
// #401).
func TestGemboAdminKeepsItsOwnAPIs(t *testing.T) {
	h := newAPIHome(t)
	h.name("prod")
	h.signIn(h.prod)
	for _, args := range [][]string{{"halt", "-yes"}, {"halt", "show"}, {"halt", "history"}, {"resume", "-yes"}, {"flush", "-yes"}, {"guard", "totals"}, {"auth", "status"}, {"health"}} {
		r := h.admin("", args...)
		wantCode(t, r, 1)
		mustContain(t, strings.Join(args, " "), r.stderr, "no API", "gembo-admin api add NAME URL")
	}
	r := h.admin("", "-api", "prod", "halt", "show")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, `no API is named "prod"`)
	if got := h.prod.asked(); len(got) != 0 {
		t.Fatalf("gembo's API was asked %v", got)
	}

	// What an older gembo stored for staff is not taken over.
	h.writeConfig(`{"version":1,"current":"prod","current_admin":"prod","apis":{"prod":{"url":"`+h.prod.srv.URL+`"}}}`, 0o600)
	r = h.admin("", "api", "current")
	wantCode(t, r, 1)
	h.ok("positions", "list")

	h.dev.onData("GET /v1/order-guard/halt", http.StatusOK, haltStatus(aHalt()))
	h.dev.onData("POST /v1/order-guard/halt", http.StatusOK, HaltReply{HaltStatus: haltStatus(aHalt()), Started: true})
	wantCode(t, h.admin("", "api", "add", "dev", h.dev.srv.URL), 0)
	r = h.admin("", "api", "use", "dev")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "The current API is now dev", "gembo-admin auth login")

	// gembo's session is not one of gembo-admin's, even for one address.
	r = h.admin("", "halt", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "not signed in", `"gembo-admin auth login"`)
	h.signInAs(adminProgram(), h.dev)
	before := h.requests()
	r = h.admin("", "halt", "-yes")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, "gembo-admin: using the current API dev ("+h.address(h.dev)+")")
	mustContain(t, "stdout", r.stdout, "Resume: gembo-admin resume.", "gembo-admin halt change")
	if after := h.requests(); after[0] != before[0] {
		t.Errorf("gembo's current API was asked")
	}

	r = h.ok("api", "list")
	mustContain(t, "stdout", r.stdout, "prod")
	mustNotContain(t, "stdout", r.stdout, h.address(h.dev))
	r = h.admin("", "api", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, h.address(h.dev))
	mustNotContain(t, "stdout", r.stdout, h.address(h.prod))
	wantCode(t, h.admin("", "api", "remove", "dev"), 0)
	wantCode(t, h.admin("", "api", "current"), 1)
	r = h.ok("api", "current")
	mustContain(t, "stdout", r.stdout, "prod")
}

func flushAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("DELETE /v1/flush", http.StatusOK, map[string]int{"deleted_keys": 4217})
	return f
}

func TestFlushWithoutAYesSendsNothing(t *testing.T) {
	for _, answer := range []string{"n\n", "\n", ""} {
		f := flushAPI(t)
		r := f.runAdmin(answer, "flush")
		wantCode(t, r, 1)
		mustContain(t, "stderr", r.stderr, f.srv.URL, "market data of every user", "not confirmed")
		if got := f.asked(); len(got) != 0 {
			t.Errorf("sent %+v, want nothing", got)
		}
	}
	f := flushAPI(t)
	wantCode(t, f.runAdmin("", "-json", "flush"), 2)
	wantCode(t, f.runAdmin("", "flush", "extra"), 2)
	// With no session there is nothing to ask about.
	r := runAdminCLI(t, "y\n", map[string]string{envConfigDir: t.TempDir()}, f.against("flush")...)
	wantCode(t, r, 1)
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	if got := f.asked(); len(got) != 0 {
		t.Errorf("sent %+v, want nothing", got)
	}
}

func TestFlushSaysHowManyKeysWereDeleted(t *testing.T) {
	f := flushAPI(t)
	r := f.runAdmin("y\n", "flush")
	wantCode(t, r, 0)
	oneChange(t, f, "DELETE", "/v1/flush")
	mustContain(t, "stdout", r.stdout, "Deleted 4217 key(s)", f.srv.URL)

	r = f.runAdmin("", "-json", "flush", "-yes")
	wantCode(t, r, 0)
	var got map[string]int
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got["deleted_keys"] != 4217 {
		t.Errorf("stdout = %s (%v)", r.stdout, err)
	}
}
