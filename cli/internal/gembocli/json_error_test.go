package gembocli

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// printedFailure reads the one document stdout holds.
func printedFailure(t *testing.T, r result) failure {
	t.Helper()
	var out struct {
		Error *failure `json:"error"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.Error == nil {
		t.Fatalf("stdout = %q (%v), want an error object", r.stdout, err)
	}
	return *out.Error
}

// A script reads why a command failed from stdout, with the API's own code.
func TestJSONSaysWhyACommandFailed(t *testing.T) {
	f := newFakeAPI(t)
	detail := ErrorDetail{Code: "min_cost", Message: "under the minimum", Exchange: "okx"}
	f.on("GET /v1/positions/pos-a", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "spread_threshold_met", "already met", detail)
	})
	r := f.run("", "-json", "positions", "show", "pos-a")
	wantCode(t, r, 1)
	want := failure{Message: "already met", Code: "spread_threshold_met", Status: http.StatusConflict, Details: []ErrorDetail{detail}}
	if got := printedFailure(t, r); !reflect.DeepEqual(got, want) {
		t.Errorf("error = %+v, want %+v", got, want)
	}
	// stderr says it as before.
	mustContain(t, "stderr", r.stderr, "gembo: api spread_threshold_met (HTTP 409): already met")
}

// A failure that is no answer of the API has a message and no code.
func TestJSONFailureWithoutAnAnswerOfTheAPI(t *testing.T) {
	f := newFakeAPI(t)
	r := f.runSignedOut("", "-json", "positions", "list")
	wantCode(t, r, 1)
	got := printedFailure(t, r)
	if got.Code != "" || got.Status != 0 || got.Details != nil {
		t.Errorf("error = %+v, want a message only", got)
	}
	mustContain(t, "message", got.Message, "not signed in")
	if strings.Contains(r.stdout, `"code"`) || strings.Contains(r.stdout, `"status"`) {
		t.Errorf("stdout = %s, want no empty fields", r.stdout)
	}
}

// A command that has printed its answer prints no second document, and one that
// was not asked for JSON, or was asked wrongly, prints nothing on stdout.
func TestNoErrorObject(t *testing.T) {
	fastPolls(t)
	f := newFakeAPI(t)
	readings(f, "pos-a", at("failed"))
	r := f.run("", "-json", "positions", "wait", "pos-a")
	wantCode(t, r, 1)
	var p Position
	if err := json.Unmarshal([]byte(r.stdout), &p); err != nil || p.ID != "pos-a" {
		t.Errorf("stdout = %q (%v), want the position alone", r.stdout, err)
	}

	f = newFakeAPI(t)
	f.on("GET /v1/positions", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusInternalServerError, "internal", "no")
	})
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"positions", "list"}, 1},
		{[]string{"-json", "positions", "list", "-nonsense"}, 2},
		{[]string{"-json", "nonsense"}, 2},
	} {
		r := f.run("", tc.args...)
		wantCode(t, r, tc.code)
		if r.stdout != "" {
			t.Errorf("%v: stdout = %q, want nothing", tc.args, r.stdout)
		}
	}
}
