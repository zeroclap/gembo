package api

// The built gembo-admin's commands against the real admin API, beside the real
// private one over the same guard, and what the built gembo says of the commands
// it no longer has (issues #398, #401).

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLIStaffHaltAndResume(t *testing.T) {
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	private := gemboServer(t, h)
	adminURL, halts, market := serveAdmin(t, h, gs)
	halts.Waiting = domain.WaitingOpens{Trades: 2, Entries: 1}
	token := staffToken(t, staffUserID)
	staff := func(stdin string, args ...string) cliRun {
		return runGemboAdminWithToken(t, adminURL, token, stdin, args...)
	}
	user := func(stdin string, args ...string) cliRun { return runGembo(t, private.URL, stdin, args...) }
	size := []string{"-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.5"}

	staff("", "health").want(t, 0, "The admin API "+adminURL+" answers (environment ci).")
	staff("", "halt", "show").want(t, 0, "Trading is not halted")
	// The question names what users are told; a no sends nothing.
	staff("n\n", "halt").want(t, 1, "Halt trading for every user of "+adminURL, domain.HaltIncident.SuggestedMessage(), "not confirmed")
	if gs.kill.Halted {
		t.Fatal("a refused question halted")
	}
	staff("y\n", "halt", "-kind", "maintenance", "-message", "Back soon.", "-back", "90m", "-note", "the venue is down").
		want(t, 0, "Trading is HALTED for every user of "+adminURL, "staff@example.test", "the venue is down",
			"2 waiting trades and 1 entry by rules")
	// The private API holds what the admin API did.
	if !gs.kill.Halted || gs.kill.Reason != "Back soon." {
		t.Fatalf("kill switch = %+v", gs.kill)
	}
	// A user reads the kind, the message and both times, never the staff's note,
	// who halted or a total over all users.
	r := user("", "guard")
	r.want(t, 0, "platform      HALTED since", "(maintenance, expected back ", "Back soon.", "your trading  not paused")
	if strings.Contains(r.stdout, "the venue is down") || strings.Contains(r.stdout, staffEmail) || strings.Contains(r.stdout, "IN USE") {
		t.Errorf("a user sees what is staff's:\n%s", r.stdout)
	}
	user("n\n", append([]string{"positions", "open"}, size...)...).want(t, 1, "this will not be opened: the platform is halted since", "Back soon.")
	// With a pause of their own too, both are said.
	user("", "trading", "pause").want(t, 0)
	user("n\n", append([]string{"positions", "open"}, size...)...).
		want(t, 1, "you paused your own trading at", ", and the platform is halted since")
	user("", "guard").want(t, 0, "platform      HALTED", "your trading  PAUSED since")
	user("", "trading", "resume").want(t, 0)
	if storedPositions(ps) != 0 {
		t.Fatal("a position was made while halted")
	}
	// Staff read the totals over all users, from the admin API alone.
	staff("", "guard", "totals").want(t, 0, "Order guard, over all users", "IN USE", "realized P&L today")
	user("", "guard", "totals").want(t, 1, "nothing was sent", "gembo-admin guard totals")

	// A change of what users are told is asked about first, with the API named.
	change := []string{"halt", "change", "-message", "Still at it.", "-back", "none", "-notify"}
	staff("n\n", change...).want(t, 1, `Change the message to "Still at it."`, "on "+adminURL+"? [y/N]", "not confirmed")
	if gs.kill.Reason != "Back soon." || halts.Told() != 1 {
		t.Fatalf("a refused change was made: %+v, told %d times", gs.kill, halts.Told())
	}
	staff("y\n", change...).want(t, 0, "every user is told again")
	if gs.kill.Reason != "Still at it." || halts.Told() != 2 {
		t.Errorf("after the change: %+v, told %d times", gs.kill, halts.Told())
	}
	var status struct {
		Halted bool                 `json:"halted"`
		Halt   *domain.PlatformHalt `json:"halt"`
	}
	r = staff("", "-json", "halt", "show")
	r.want(t, 0)
	if err := json.Unmarshal([]byte(r.stdout), &status); err != nil || !status.Halted || status.Halt == nil ||
		status.Halt.ExpectedBack != nil || status.Halt.Message != "Still at it." {
		t.Fatalf("halt show -json = %q, %v", r.stdout, err)
	}

	staff("y\n", "resume").want(t, 0, "2 waiting trades and 1 entry by rules can open", "Trading resumed for every user")
	if gs.kill.Halted {
		t.Fatalf("kill switch = %+v", gs.kill)
	}
	user("", "guard").want(t, 0, "platform      not halted")
	staff("", "resume", "-yes").want(t, 0, "nothing to resume")
	staff("", "halt", "history").want(t, 0, "maintenance", "staff@example.test", "Still at it.")

	// The market data of Redis is staff's to delete, after a yes.
	staff("n\n", "flush").want(t, 1, "Delete it on "+adminURL, "not confirmed")
	if got := market.flushes.Load(); got != 0 {
		t.Fatalf("flushed %d times without a yes", got)
	}
	staff("y\n", "flush").want(t, 0, "Deleted 17 key(s)")
	var flushed map[string]int
	r = staff("", "-json", "flush", "-yes")
	r.want(t, 0)
	if err := json.Unmarshal([]byte(r.stdout), &flushed); err != nil || flushed["deleted_keys"] != 17 {
		t.Errorf("flush -json = %q, %v", r.stdout, err)
	}
	if got := market.flushes.Load(); got != 2 {
		t.Errorf("flushed %d times, want 2", got)
	}
}

// Issue #401: gembo has none of staff's commands any more. It sends nothing for
// one, staff or not, and says which command to run.
func TestGemboCLISendsNoStaffCommand(t *testing.T) {
	gs := &fakeGuardStore{}
	h, _ := newGuardHandler(gs)
	var requests atomic.Int64
	private := gemboServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		h.ServeHTTP(w, r)
	}))
	for command, instead := range map[string]string{
		"halt": "gembo-admin halt", "resume": "gembo-admin resume", "flush": "gembo-admin flush",
	} {
		runGembo(t, private.URL, "y\n", command, "-yes").want(t, 1, "nothing was sent", instead)
	}
	runGembo(t, private.URL, "", "guard", "totals").want(t, 1, "nothing was sent", "gembo-admin guard totals")
	if got := requests.Load(); got != 0 || gs.kill.Halted {
		t.Fatalf("gembo sent %d requests, kill switch %+v", got, gs.kill)
	}
}

// Issues #398, #401: a user who is not staff is refused on every staff command,
// from gembo-admin as from a browser
// (TestThePrivateAPIHaltsResumesAndFlushesForNobody and the admin API's
// TestOnlyStaffAreServed).
func TestGemboCLIStaffCommandsRefuseEveryoneElse(t *testing.T) {
	const password = "correct horse battery staple"
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	gs := &fakeGuardStore{}
	h, _ := newGuardHandler(gs)
	us := h.userStore.(*mockUserStore)
	plain := &domain.User{ID: "plain-1", Email: "plain@example.test", PasswordHash: string(hash)}
	boss := &domain.User{ID: staffUserID, Email: staffEmail, PasswordHash: string(hash), IsStaff: true}
	for _, u := range []*domain.User{plain, boss} {
		us.usersByID[u.ID], us.usersByEmail[u.Email] = u, u
	}
	private := gemboServer(t, h)
	adminURL, halts, market := serveAdmin(t, h, gs)

	dir := t.TempDir()
	env := map[string]string{"GEMBO_CONFIG_DIR": dir}
	cli := func(url, stdin string, args ...string) cliRun {
		t.Helper()
		return runGemboAdminWithEnv(t, env, stdin, append([]string{"-api", url}, args...)...)
	}
	cli(adminURL, password+"\n", "auth", "login", "-email", plain.Email, "-password-stdin").want(t, 1, "staff_only", "gembo trading pause")
	cli(adminURL, "", "halt", "-yes").want(t, 1, "not signed in")

	// gembo-admin sends no password to the private API, which would take it.
	cli(private.URL, password+"\n", "auth", "login", "-email", boss.Email, "-password-stdin").want(t, 1, "is not the admin API")

	// A sign-in at the private API is none at the admin API, and the other way
	// round.
	userDir := t.TempDir()
	runGemboWithEnv(t, map[string]string{"GEMBO_CONFIG_DIR": userDir}, password+"\n",
		"-api", private.URL, "auth", "login", "-email", plain.Email, "-password-stdin").want(t, 0, "Signed in")
	privateToken := storedToken(t, userDir)
	runGemboAdminWithToken(t, adminURL, privateToken, "", "halt", "-yes").want(t, 1, "HTTP 401")
	runGemboWithToken(t, private.URL, staffToken(t, staffUserID), "", "positions", "list").want(t, 1, "HTTP 401")
	// An admin token of someone who is not staff is refused on every staff
	// command.
	for _, args := range [][]string{
		{"halt", "-yes"}, {"halt"}, {"halt", "show"}, {"halt", "history"},
		{"halt", "change", "-message", "x", "-yes"}, {"resume", "-yes"}, {"flush", "-yes"}, {"guard", "totals"},
	} {
		runGemboAdminWithToken(t, adminURL, staffToken(t, plain.ID), "y\n", args...).want(t, 1, "staff_only", "HTTP 403")
	}
	// And the private API halts, resumes and flushes for nobody, staff included,
	// and serves no totals over all users.
	atPrivate := func(stdin string, args ...string) cliRun {
		t.Helper()
		return runGemboAdminWithToken(t, private.URL, testToken(), stdin, args...)
	}
	atPrivate("", "halt", "-yes").want(t, 1, "staff_only", "gembo trading pause")
	atPrivate("y\n", "halt").want(t, 1, "admin API")
	atPrivate("", "resume", "-yes").want(t, 1, "admin API")
	atPrivate("", "flush", "-yes").want(t, 1, "staff_only", "gembo-admin flush")
	atPrivate("", "guard", "totals").want(t, 1, "that is the admin API's")
	if gs.kill.Halted || halts.Told() != 0 || market.flushes.Load() != 0 {
		t.Fatalf("a refused command changed something: %+v, told %d, flushed %d", gs.kill, halts.Told(), market.flushes.Load())
	}

	// Staff sign in with the command gembo-admin's README gives, and it works;
	// taken away, the right is gone at the next request.
	cli(adminURL, password+"\n", "auth", "login", "-email", boss.Email, "-password-stdin").want(t, 0, "Signed in to "+adminURL)
	cli(adminURL, "", "halt", "-yes").want(t, 0, "Trading is HALTED")
	cli(adminURL, "", "auth", "status").want(t, 0, "yes, as "+boss.Email)
	us.mu.Lock()
	us.usersByID[boss.ID] = &domain.User{ID: boss.ID, Email: boss.Email, PasswordHash: string(hash)}
	us.mu.Unlock()
	cli(adminURL, "", "resume", "-yes").want(t, 1, "staff_only")
	if !gs.kill.Halted {
		t.Fatal("a user who is no longer staff resumed")
	}
	// Signing out of the admin API ends that token, staff or no longer, and
	// leaves the private API's.
	cli(adminURL, "", "auth", "logout").want(t, 0, "The API ended the token")
	runGemboWithEnv(t, map[string]string{"GEMBO_CONFIG_DIR": userDir}, "", "-api", private.URL, "positions", "list").want(t, 0)
}
