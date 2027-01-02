package api

// The built gembo's staff commands against the real admin API, beside the real
// private one over the same guard (issue #398).

import (
	"encoding/json"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLIStaffHaltAndResume(t *testing.T) {
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	private := gemboServer(t, h)
	adminURL, halts := serveAdmin(t, h, gs)
	halts.Waiting = domain.WaitingOpens{Trades: 2, Entries: 1}
	token := staffToken(t, staffUserID)
	staff := func(stdin string, args ...string) cliRun {
		return runGemboWithToken(t, adminURL, token, stdin, args...)
	}
	user := func(stdin string, args ...string) cliRun { return runGembo(t, private.URL, stdin, args...) }
	size := []string{"-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.5"}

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
	user("", "guard", "totals").want(t, 1, "that is the admin API's")

	staff("", "halt", "change", "-message", "Still at it.", "-back", "none", "-notify").want(t, 0, "every user is told again")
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
}

// Issue #398: a user who is not staff is refused on halt, resume and the
// message, from gembo as from a browser (TestThePrivateAPIHaltsAndResumesForNobody
// and the admin API's TestOnlyStaffAreServed).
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
	adminURL, halts := serveAdmin(t, h, gs)

	dir := t.TempDir()
	cli := func(url, stdin string, args ...string) cliRun {
		t.Helper()
		return runGemboWithEnv(t, map[string]string{"GEMBO_CONFIG_DIR": dir}, stdin, append([]string{"-api", url}, args...)...)
	}
	cli(adminURL, password+"\n", "auth", "login", "-email", plain.Email, "-password-stdin").want(t, 1, "staff_only", "gembo trading pause")
	cli(adminURL, "", "halt", "-yes").want(t, 1, "not signed in")

	// A sign-in at the private API is none at the admin API, and the other way
	// round.
	cli(private.URL, password+"\n", "auth", "login", "-email", plain.Email, "-password-stdin").want(t, 0, "Signed in")
	privateToken := storedToken(t, dir)
	runGemboWithToken(t, adminURL, privateToken, "", "halt", "-yes").want(t, 1, "HTTP 401")
	runGemboWithToken(t, private.URL, staffToken(t, staffUserID), "", "positions", "list").want(t, 1, "HTTP 401")
	// An admin token of someone who is not staff is refused on every staff
	// command.
	for _, args := range [][]string{
		{"halt", "-yes"}, {"halt"}, {"halt", "show"}, {"halt", "history"},
		{"halt", "change", "-message", "x"}, {"resume", "-yes"}, {"guard", "totals"},
	} {
		runGemboWithToken(t, adminURL, staffToken(t, plain.ID), "y\n", args...).want(t, 1, "staff_only", "HTTP 403")
	}
	// And the private API halts and resumes for nobody, staff included.
	cli(private.URL, "", "halt", "-yes").want(t, 1, "staff_only", "gembo trading pause")
	cli(private.URL, "y\n", "halt").want(t, 1, "admin API")
	cli(private.URL, "", "resume", "-yes").want(t, 1, "admin API")
	cli(private.URL, "", "guard", "totals").want(t, 1, "that is the admin API's")
	if gs.kill.Halted || halts.Told() != 0 {
		t.Fatalf("a refused command changed something: %+v, told %d", gs.kill, halts.Told())
	}

	// Staff sign in with the command gembo's README gives, and it works; taken
	// away, the right is gone at the next request.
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
	cli(private.URL, "", "positions", "list").want(t, 0)
}
