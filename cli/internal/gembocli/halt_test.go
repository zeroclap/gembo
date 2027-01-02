package gembocli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const suggested = "We are looking into a problem with trading."

var haltStarted = time.Date(2020, 3, 1, 9, 30, 0, 0, time.UTC)

func aHalt() *PlatformHalt {
	return &PlatformHalt{
		ID: "h1", Kind: HaltIncident, Source: "staff", Message: suggested, Note: "venue incident",
		StartedAt: haltStarted, StartedBy: "staff@example.test", UpdatedAt: haltStarted,
	}
}

func haltStatus(h *PlatformHalt) HaltStatus {
	return HaltStatus{
		Halted: h != nil, Halt: h, Waiting: HaltWaiting{Trades: 2, Entries: 1},
		SuggestedMessages: map[HaltKind]string{HaltIncident: suggested, HaltMaintenance: "Gembo is under maintenance."},
	}
}

// adminAPI is a fake of the admin API, halted as current says.
func adminAPI(t *testing.T, current *PlatformHalt) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.onData("GET /v1/order-guard/halt", http.StatusOK, haltStatus(current))
	f.onData("POST /v1/order-guard/halt", http.StatusOK, HaltReply{HaltStatus: haltStatus(aHalt()), Started: current == nil})
	f.onData("PATCH /v1/order-guard/halt", http.StatusOK, haltStatus(aHalt()))
	f.onData("POST /v1/order-guard/resume", http.StatusOK, ResumeReply{
		HaltStatus: haltStatus(nil), Resumed: current != nil, Ended: current,
	})
	return f
}

func TestHaltAsksOnceWithWhatUsersAreToldThenSends(t *testing.T) {
	f := adminAPI(t, nil)

	r := f.runAdmin("n\n", "halt")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "Halt trading for every user of "+f.srv.URL, `Users are told "`+suggested+`"`, "[y/N]", "not confirmed, nothing was sent")
	if got := f.askedFor("POST", "/v1/order-guard/halt"); len(got) != 0 {
		t.Fatalf("a refused question sent %d halts", len(got))
	}

	r = f.runAdmin("y\n", "halt", "-kind", "maintenance", "-message", "Back soon.", "-back", "2027-01-02T15:00:00Z", "-note", "upgrade")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, `Users are told "Back soon."`, "expected back 2027-01-02T15:00:00Z")
	mustContain(t, "stdout", r.stdout, "Trading is HALTED for every user of "+f.srv.URL, "staff@example.test", "venue incident",
		"2 waiting trades and 1 entry by rules can open", "gembo-admin -api "+f.srv.URL+" resume", "gembo-admin -api "+f.srv.URL+" halt change")
	got := f.askedFor("POST", "/v1/order-guard/halt")
	if len(got) != 1 {
		t.Fatalf("halt calls = %d", len(got))
	}
	want := map[string]any{"kind": "maintenance", "message": "Back soon.", "note": "upgrade", "expected_back": "2027-01-02T15:00:00Z"}
	body := decodeBody(t, got[0])
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
}

// A script says -yes, and -reason is still the note's other name.
func TestHaltWithYesAsksNothing(t *testing.T) {
	f := adminAPI(t, nil)
	r := f.runAdmin("", "halt", "-yes", "-reason", "venue incident")
	wantCode(t, r, 0)
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	if got := f.askedFor("GET", "/v1/order-guard/halt"); len(got) != 0 {
		t.Errorf("-yes read the halt first %d times", len(got))
	}
	body := decodeBody(t, f.askedFor("POST", "/v1/order-guard/halt")[0])
	if body["note"] != "venue incident" || body["kind"] != "incident" {
		t.Errorf("body = %v", body)
	}
	if _, set := body["expected_back"]; set {
		t.Errorf("a time nobody gave was sent: %v", body["expected_back"])
	}

	r = f.runAdmin("", "-json", "halt")
	wantCode(t, r, 2)
	mustContain(t, "stderr", r.stderr, "-yes")
	r = f.runAdmin("", "-json", "halt", "-yes")
	wantCode(t, r, 0)
	var reply HaltReply
	if err := json.Unmarshal([]byte(r.stdout), &reply); err != nil || !reply.Started || reply.Halt == nil {
		t.Fatalf("halt -json = %q, %v", r.stdout, err)
	}
}

// A halt is not lost to a read that failed: it is asked about all the same. A
// run the API says no to is told so, and asked nothing.
func TestHaltWhenThePresentHaltCannotBeRead(t *testing.T) {
	f := adminAPI(t, nil)
	f.on("GET /v1/order-guard/halt", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal", "database is slow")
	})
	r := f.runAdmin("y\n", "halt")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, "warning: the present halt could not be read", "Users are told the suggested text of a incident halt")
	if got := f.askedFor("POST", "/v1/order-guard/halt"); len(got) != 1 {
		t.Fatalf("halt calls = %d", len(got))
	}

	f.on("GET /v1/order-guard/halt", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusForbidden, "staff_only", "only staff use this API. To stop your own trading, pause it: gembo trading pause")
	})
	r = f.runAdmin("y\n", "halt")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "staff_only", "gembo trading pause")
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	if got := f.askedFor("POST", "/v1/order-guard/halt"); len(got) != 1 {
		t.Fatalf("a refused user's halt was sent: %d calls", len(got))
	}
}

func TestHaltingWhatIsHaltedAsksNothingAndSaysSo(t *testing.T) {
	f := adminAPI(t, aHalt())
	r := f.runAdmin("", "halt")
	wantCode(t, r, 0)
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	mustContain(t, "stdout", r.stdout, "already halted", "since 2020-03-01T09:30:00Z, so nothing changed")
}

func TestHaltThatFailsIsNotReportedAsHalted(t *testing.T) {
	f := adminAPI(t, nil)
	f.on("POST /v1/order-guard/halt", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal", "database is down")
	})
	r := f.runAdmin("", "halt", "-yes")
	wantCode(t, r, 1)
	mustNotContain(t, "stdout", r.stdout, "HALTED")
	mustContain(t, "stderr", r.stderr, "database is down")
}

func TestHaltFlagsAreChecked(t *testing.T) {
	f := adminAPI(t, nil)
	for _, args := range [][]string{
		{"halt", "-kind", "holiday"},
		{"halt", "-back", "yesterday"},
		{"halt", "-back", "-1h"},
		{"halt", "now"},
		{"halt", "change"},
		{"halt", "history", "-limit", "0"},
		{"resume", "now"},
	} {
		wantCode(t, f.runAdmin("", args...), 2)
	}
	if got := f.askedFor("POST", "/v1/order-guard"); len(got) != 0 {
		t.Errorf("a wrong command line sent %v", got)
	}
}

func TestHaltChangeSendsOnlyWhatIsGiven(t *testing.T) {
	f := adminAPI(t, aHalt())
	r := f.runAdmin("y\n", "halt", "change", "-message", "Still working on it.")
	wantCode(t, r, 0)
	mustContain(t, "stderr", r.stderr, `Change the message to "Still working on it." of the halt on `+f.srv.URL+"? [y/N]")
	mustContain(t, "stdout", r.stdout, "Users are not told again")
	r = f.runAdmin("", "halt", "change", "-back", "none", "-notify", "-yes")
	wantCode(t, r, 0)
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	mustContain(t, "stdout", r.stdout, "every user is told again")

	got := f.askedFor("PATCH", "/v1/order-guard/halt")
	if len(got) != 2 {
		t.Fatalf("changes = %d", len(got))
	}
	first, second := decodeBody(t, got[0]), decodeBody(t, got[1])
	if first["message"] != "Still working on it." || first["notify"] != false || len(first) != 2 {
		t.Errorf("first = %v", first)
	}
	if back, ok := second["expected_back"]; !ok || back != "" || second["notify"] != true || len(second) != 2 {
		t.Errorf("second = %v", second)
	}
}

// A change of what users are told is asked about first, naming the API, and
// nothing is sent without a yes (issue #401).
func TestHaltChangeAsksBeforeItSends(t *testing.T) {
	f := adminAPI(t, aHalt())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-message", "Soon."}, `Change the message to "Soon." of the halt on `},
		{[]string{"-message", ""}, "Change the message to the suggested text of the halt on "},
		{[]string{"-back", "none", "-note", "n"}, "Change the time it is expected back to not stated, the note of staff of the halt on "},
		{[]string{"-back", "2027-01-02T15:00:00Z", "-notify"}, "Change the time it is expected back to 2027-01-02T15:00:00Z of the halt, and tell every user again, on "},
		{[]string{"-notify"}, "Tell every user of the halt again on "},
	} {
		r := f.runAdmin("n\n", append([]string{"halt", "change"}, tc.args...)...)
		wantCode(t, r, 1)
		mustContain(t, strings.Join(tc.args, " "), r.stderr, tc.want+f.srv.URL+"? [y/N]", "not confirmed")
	}
	wantCode(t, f.runAdmin("", "-json", "halt", "change", "-notify"), 2)
	// With no session there is nothing to ask about.
	r := runAdminCLI(t, "y\n", map[string]string{envConfigDir: t.TempDir()}, f.against("halt", "change", "-notify")...)
	wantCode(t, r, 1)
	mustNotContain(t, "stderr", r.stderr, "[y/N]")
	if got := f.askedFor("PATCH", "/v1/order-guard/halt"); len(got) != 0 {
		t.Fatalf("a change nobody confirmed was sent: %v", got)
	}
}

func TestHaltShowAndHistory(t *testing.T) {
	ended := haltStarted.Add(time.Hour)
	f := adminAPI(t, aHalt())
	f.onData("GET /v1/order-guard/halts", http.StatusOK, []PlatformHalt{
		{Kind: HaltIncident, Source: HaltByGuard, Message: "Halted by a limit.", StartedAt: haltStarted},
		{Kind: HaltMaintenance, Source: "staff", Message: "Upgrade.", StartedAt: haltStarted.Add(-24 * time.Hour), EndedAt: &ended, StartedBy: "a@x.test", EndedBy: "b@x.test"},
	})
	r := f.runAdmin("", "halt", "show")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Trading is HALTED", suggested, "venue incident", "2 waiting trades")

	r = f.runAdmin("", "halt", "history", "-limit", "2")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "order guard", "holds", "a@x.test", "b@x.test", "Upgrade.")
	if got := f.askedFor("GET", "/v1/order-guard/halts"); len(got) != 1 || !strings.Contains(got[0].Path, "limit=2") {
		t.Errorf("history asked %v", got)
	}

	none := adminAPI(t, nil)
	r = none.runAdmin("", "halt", "show")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Trading is not halted")
}

// Issue #398: before a resume, gembo says how many waiting trades and entries by
// rules can open, over all users, and asks.
func TestResumeSaysWhatCanOpenAndAsks(t *testing.T) {
	f := adminAPI(t, aHalt())
	r := f.runAdmin("n\n", "resume")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "halted since 2020-03-01T09:30:00Z", "2 waiting trades and 1 entry by rules can open",
		"Resume trading for every user of "+f.srv.URL+"? [y/N]")
	if got := f.askedFor("POST", "/v1/order-guard/resume"); len(got) != 0 {
		t.Fatalf("a refused question sent %d resumes", len(got))
	}

	r = f.runAdmin("y\n", "resume")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Trading resumed for every user of "+f.srv.URL)
	if got := f.askedFor("POST", "/v1/order-guard/resume"); len(got) != 1 {
		t.Fatalf("resume calls = %d", len(got))
	}

	wantCode(t, f.runAdmin("", "-json", "resume"), 2)
	r = f.runAdmin("", "-json", "resume", "-yes")
	wantCode(t, r, 0)
	var reply ResumeReply
	if err := json.Unmarshal([]byte(r.stdout), &reply); err != nil || !reply.Resumed {
		t.Fatalf("resume -json = %q, %v", r.stdout, err)
	}
}

// Resuming lets orders go: without knowing what can open, or with nothing to
// end, nothing is sent.
func TestResumeSendsNothingWhenThereIsNothingToEndOrItCannotBeRead(t *testing.T) {
	f := adminAPI(t, nil)
	r := f.runAdmin("", "resume", "-yes")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "not halted", "nothing to resume")
	r = f.runAdmin("", "-json", "resume", "-yes")
	wantCode(t, r, 0)
	var out map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out["resumed"] != false {
		t.Errorf("resume -json when not halted = %q, %v", r.stdout, err)
	}

	f.on("GET /v1/order-guard/halt", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal", "database is down")
	})
	r = f.runAdmin("", "resume", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "database is down")
	if got := f.askedFor("POST", "/v1/order-guard/resume"); len(got) != 0 {
		t.Errorf("resume was sent %d times", len(got))
	}
}

// An address that is not the admin API's is told so, rather than "not found".
func TestAnAPIWithNoPlatformHaltSaysWhichToName(t *testing.T) {
	f := newFakeAPI(t)
	f.on("POST /v1/order-guard/halt", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusForbidden, "staff_only", "only staff halt. To stop your own trading, pause it: gembo trading pause")
	})
	for _, args := range [][]string{{"halt"}, {"halt", "show"}, {"halt", "history"}, {"resume", "-yes"}} {
		r := f.runAdmin("y\n", args...)
		wantCode(t, r, 1)
		mustContain(t, strings.Join(args, " "), r.stderr, "that is the admin API's", "gembo-admin api use NAME")
		mustNotContain(t, strings.Join(args, " "), r.stderr, "[y/N]")
	}
	// -yes asks nothing first, and the private API's own refusal says the rest.
	r := f.runAdmin("", "halt", "-yes")
	wantCode(t, r, 1)
	mustContain(t, "stderr", r.stderr, "staff_only", "gembo trading pause")
}
