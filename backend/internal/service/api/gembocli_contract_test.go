package api

// The gembo operator CLI (issue #71, cli/cmd/gembo) reads this API's replies
// with types of its own, so that it links none of the API's code and lives in a
// module of its own (issue #114). Its own tests run against a fake API written
// from reading these handlers. These tests run the built CLI against the real
// handlers instead, so that a change to a route, a field or the envelope that
// the CLI reads fails here and not in front of an operator.
//
// The CLI is run as a program, the way an operator runs it, because the backend
// cannot import it: the binary is built from the cli module once per test run
// (see gemboBinary) and started with a clean environment of its own.
//
// These run with the backend, not with the CLI: the CLI is an interface to the
// API, so a pull request that changes only cli/ does not run the backend job
// (CI's path filter), and a contract the CLI needs is merged before the CLI
// that uses it, or in the same pull request. The backend job runs on every
// pull request that changes backend/ and on every push to main.
//
// go test does not look at files outside the backend module, so a result cached
// before a change to cli/ would be reused, and the CLI as it is now would never
// run against these handlers. Every test here is named TestGemboCLI..., and CI
// runs that prefix with -count=1 (make test-cli-contract).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/webhook"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// gemboCLIModule is the CLI's module, beside the backend's.
const gemboCLIModule = "../../../../cli"

// cliBuild is one command of the cli module, built once.
type cliBuild struct {
	once sync.Once
	dir  string // holds the binary; removed by TestMain
	path string
	skip string // why the CLI is not there to be run
	err  error
}

var gemboBuild, gemboAdminBuild cliBuild

// TestMain removes the directories the CLI was built into.
func TestMain(m *testing.M) {
	code := m.Run()
	for _, b := range []*cliBuild{&gemboBuild, &gemboAdminBuild} {
		if b.dir != "" {
			_ = os.RemoveAll(b.dir)
		}
	}
	os.Exit(code)
}

// gemboBinary and gemboAdminBinary build cmd/gembo and cmd/gembo-admin of the
// cli module, once each, and return the path. A checkout without the cli module
// skips the tests that need it: the backend does not depend on it. CI checks
// that it is there (make test-cli-contract).
func gemboBinary(t *testing.T) string {
	t.Helper()
	return buildCLI(t, &gemboBuild, "gembo")
}

func gemboAdminBinary(t *testing.T) string {
	t.Helper()
	return buildCLI(t, &gemboAdminBuild, "gembo-admin")
}

func buildCLI(t *testing.T, b *cliBuild, command string) string {
	t.Helper()
	b.once.Do(func() {
		module, err := filepath.Abs(gemboCLIModule)
		if err != nil {
			b.err = err
			return
		}
		if _, err := os.Stat(filepath.Join(module, "go.mod")); errors.Is(err, os.ErrNotExist) {
			b.skip = "there is no cli module at " + module
			return
		}
		goTool, err := exec.LookPath("go")
		if err != nil {
			b.err = errors.New("the go tool is not in PATH, so the CLI cannot be built: " + err.Error())
			return
		}
		dir, err := os.MkdirTemp("", command+"-cli-")
		if err != nil {
			b.err = err
			return
		}
		b.dir = dir
		bin := filepath.Join(dir, command)
		build := exec.Command(goTool, "build", "-trimpath", "-o", bin, "./cmd/"+command)
		build.Dir = module
		// No cgo and no workspace: what is built is what the cli module alone says.
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
		if out, err := build.CombinedOutput(); err != nil {
			b.err = errors.New("build cli/cmd/" + command + ": " + err.Error() + "\n" + string(out))
			return
		}
		b.path = bin
	})
	if b.skip != "" {
		t.Skip(b.skip)
	}
	if b.err != nil {
		t.Fatal(b.err)
	}
	return b.path
}

type cliRun struct {
	code           int
	stdout, stderr string
}

func runGembo(t *testing.T, apiURL, stdin string, args ...string) cliRun {
	t.Helper()
	return runGemboWithToken(t, apiURL, testToken(), stdin, args...)
}

// runGemboWithToken runs the CLI signed in to apiURL with token: a config
// directory whose sessions file holds it, as "gembo auth login" would have left
// it.
func runGemboWithToken(t *testing.T, apiURL, token, stdin string, args ...string) cliRun {
	t.Helper()
	dir := t.TempDir()
	writeSessions(t, dir, "sessions.json", apiURL, token)
	return runGemboWithEnv(t, map[string]string{"GEMBO_CONFIG_DIR": dir}, stdin, append([]string{"-api", apiURL}, args...)...)
}

// runGemboAdminWithToken is runGemboWithToken for gembo-admin, which keeps its
// sessions in a file of its own.
func runGemboAdminWithToken(t *testing.T, apiURL, token, stdin string, args ...string) cliRun {
	t.Helper()
	dir := t.TempDir()
	writeSessions(t, dir, "admin-sessions.json", apiURL, token)
	return runGemboAdminWithEnv(t, map[string]string{"GEMBO_CONFIG_DIR": dir}, stdin, append([]string{"-api", apiURL}, args...)...)
}

// writeSessions writes the sessions file of one program: a token for one API.
func writeSessions(t *testing.T, dir, file, apiURL, token string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"version": 1, "sessions": map[string]any{apiURL: map[string]string{"token": token}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// gemboOrder gives the race detector an ordering it cannot see on its own. A
// test sets up what the handlers read (a stored position, the guard's settings),
// runs the CLI, which asks for it over HTTP, and then reads what the handlers
// wrote. When the client ran inside the test, its socket write and the server's
// read ordered the two for the detector. A subprocess is not part of the
// program it watches, so the same code reported a race that is not there: the
// CLI starts only after the setup is done and the test reads only after it has
// exited. Each run bumps the counter before it starts and reads it after it
// ends, and the server reads it before it handles a request and bumps it
// after, which are release and acquire operations on one variable: the test's
// setup is ordered before the handlers' reads, and the handlers' writes before
// the test's reads.
var gemboOrder atomic.Int64

// gemboServer serves h to the CLI, under gemboOrder, and closes it when the
// test ends.
func gemboServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gemboOrder.Load()
		defer gemboOrder.Add(1)
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runGemboWithEnv runs the built CLI with exactly the environment given: nothing
// of the developer's own, such as a session kept by "gembo auth login" in their
// home, reaches it.
func runGemboWithEnv(t *testing.T, env map[string]string, stdin string, args ...string) cliRun {
	t.Helper()
	return runBinary(t, gemboBinary(t), env, stdin, args...)
}

// runGemboAdminWithEnv is runGemboWithEnv for gembo-admin.
func runGemboAdminWithEnv(t *testing.T, env map[string]string, stdin string, args ...string) cliRun {
	t.Helper()
	return runBinary(t, gemboAdminBinary(t), env, stdin, args...)
}

func runBinary(t *testing.T, binary string, env map[string]string, stdin string, args ...string) cliRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = make([]string, 0, len(env))
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &stdout, &stderr
	code := 0
	gemboOrder.Add(1)
	err := cmd.Run()
	gemboOrder.Load()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("run %s %v: %v\nstderr:\n%s", filepath.Base(binary), args, err, stderr.String())
		}
		code = exit.ExitCode()
	}
	return cliRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func (r cliRun) want(t *testing.T, code int, contains ...string) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit status = %d, want %d\nstdout:\n%s\nstderr:\n%s", r.code, code, r.stdout, r.stderr)
	}
	for _, c := range contains {
		if !strings.Contains(r.stdout+r.stderr, c) {
			t.Errorf("output does not contain %q\nstdout:\n%s\nstderr:\n%s", c, r.stdout, r.stderr)
		}
	}
}

func statusOf(ps *mockPositionStore, id string) domain.PositionStatus {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.positions[id].Status
}

func TestGemboCLIAgainstTheRealRoutes(t *testing.T) {
	gs := &fakeGuardStore{pnl: dec("-4")}
	h, ps := newGuardHandler(gs)
	srv := gemboServer(t, h)
	cli := func(stdin string, args ...string) cliRun { return runGembo(t, srv.URL, stdin, args...) }

	size := []string{"-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.5"}

	t.Run("preflight reads the open preflight", func(t *testing.T) {
		cli("", append([]string{"positions", "preflight"}, size...)...).
			want(t, 0, "can open  yes", sizedBTC, "long bybit", "short okx")
		cli("", append([]string{"-json", "positions", "preflight"}, size...)...).
			want(t, 0, `"can_open": true`)
	})

	t.Run("a size a venue would not take creates nothing", func(t *testing.T) {
		r := cli("", "positions", "open", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.0001", "-yes")
		r.want(t, 1)
		if n := storedPositions(ps); n != 0 {
			t.Fatalf("stored positions = %d, want 0", n)
		}
	})

	// The guard has no settings yet, and the CLI says so before it asks.
	t.Run("open finds the one account of each venue and creates the position", func(t *testing.T) {
		cli("n\n", append([]string{"positions", "open"}, size...)...).
			want(t, 1, "Bybit", "OKX", "has not published its settings", "not confirmed")
		if n := storedPositions(ps); n != 0 {
			t.Fatalf("stored positions = %d after refusing the question, want 0", n)
		}

		cli("y\n", append([]string{"positions", "open"}, size...)...).
			want(t, 0, "Created position", "(pending)")
		if n := storedPositions(ps); n != 1 {
			t.Fatalf("stored positions = %d, want 1", n)
		}
		ps.mu.Lock()
		defer ps.mu.Unlock()
		for _, p := range ps.positions {
			if p.LongCredentialID != "cred-long" || p.ShortCredentialID != "cred-short" ||
				p.LongExchangeID != "bybit" || p.ShortExchangeID != "okx" || !p.RequestedSize.Equal(dec("0.5")) {
				t.Errorf("created position = %+v", p)
			}
		}
	})

	t.Run("list and show read the position", func(t *testing.T) {
		cli("", "positions", "list", "-status", "pending").want(t, 0, "pending", sizedBTC, "bybit", "okx")
		cli("", "positions", "list", "-status", "open").want(t, 0, "no positions")

		var id string
		ps.mu.Lock()
		for k := range ps.positions {
			id = k
		}
		ps.mu.Unlock()
		cli("", "positions", "show", id).want(t, 0, "Position "+id, "pending", "Orders: none")
		cli("", "positions", "show", "missing").want(t, 1, "not_found")
	})

	t.Run("close and flatten ask for closes", func(t *testing.T) {
		open := openPositionFor(ps)
		cli("", "positions", "close", open.ID).want(t, 0, "Close requested")
		if got := statusOf(ps, open.ID); got != domain.PositionStatusClosing {
			t.Fatalf("status after close = %s, want closing", got)
		}
		// Closing it twice is the API's conflict, not a second order.
		cli("", "positions", "close", open.ID).want(t, 1, "invalid_status")

		// Two open positions again, and the pending one from above.
		second := *ps.positions[open.ID]
		second.ID, second.Status = "p2", domain.PositionStatusOpen
		ps.positions[second.ID] = &second
		ps.positions[open.ID].Status = domain.PositionStatusOpen
		cli("", "flatten", "-yes").want(t, 1, "p2", "close requested", "not closable") // the pending one cannot be closed yet
		if got := statusOf(ps, "p2"); got != domain.PositionStatusClosing {
			t.Fatalf("p2 after flatten = %s, want closing", got)
		}
		if got := statusOf(ps, "p1"); got != domain.PositionStatusClosing {
			t.Fatalf("p1 after flatten = %s, want closing", got)
		}
	})

	// The age comes from the route's updated_at and the envelope's ts (#97).
	t.Run("a position left closing is reported with its age", func(t *testing.T) {
		ps.mu.Lock()
		// Half a minute past the hour, so the whole minute printed does not move.
		ps.positions["p1"].UpdatedAt = time.Now().Add(-2*time.Hour - 30*time.Second)
		ps.positions["p2"].UpdatedAt = time.Now()
		ps.mu.Unlock()

		cli("", "positions", "list", "-status", "closing").want(t, 0, "CLOSING FOR", "2h0m")
		cli("", "positions", "show", "p1").want(t, 0, "closing for 2h0m", "longer than 5m0s")
		cli("", "positions", "close", "p1").want(t, 1, "invalid_status", "closing for 2h0m", "Restarting position-manager")

		var results []struct {
			ID      string `json:"position_id"`
			Result  string `json:"result"`
			Seconds int    `json:"closing_for_seconds"`
		}
		r := cli("", "-json", "flatten", "-yes")
		r.want(t, 1)
		if err := json.Unmarshal([]byte(r.stdout), &results); err != nil {
			t.Fatalf("flatten -json: %v\n%s", err, r.stdout)
		}
		seen := 0
		for _, got := range results {
			switch got.ID {
			case "p1", "p2":
				seen++
			}
			switch got.ID {
			case "p1":
				if got.Result != "stale_closing" || got.Seconds < 7220 || got.Seconds > 7240 {
					t.Errorf("p1 = %+v, want stale after about 2h", got)
				}
			case "p2":
				if got.Result != "already_closing" || got.Seconds > 10 {
					t.Errorf("p2 = %+v, want a new close", got)
				}
			}
		}
		if seen != 2 {
			t.Errorf("results = %+v, want p1 and p2", results)
		}
	})

	t.Run("guard reads what position-manager published", func(t *testing.T) {
		cli("", "guard").want(t, 0, "mode          unknown", "platform      not halted")

		settings := orderguard.Settings{Env: "ci", Mode: orderguard.ModeLive}
		settings.Automatic.AutoClose = true
		settings.Caps.MaxOrderNotional, settings.Caps.MaxLegNotional = dec("20"), dec("50")
		settings.Caps.MaxVenueGrossNotional, settings.Caps.MaxDailyRealizedLoss = dec("100"), dec("10")
		settings.Caps.MaxOpenPositions, settings.Caps.MaxLeverage = 2, 2
		raw, err := json.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		if err := gs.SaveOrderGuardSettings(context.Background(), raw); err != nil {
			t.Fatal(err)
		}

		cli("", "guard").want(t, 0,
			"mode          live; env ci", "auto_close on", "platform      not halted",
			"max_order_notional_usd", "20", "max_leg_notional_usd", "50",
			"max_venue_gross_notional_usd", "100", "max_open_positions", "2", "max_leverage")
		cli("n\n", append([]string{"positions", "open"}, size...)...).want(t, 1, "mode live, not halted")
	})

	// The kill switch is set at the admin API (gembocli_admin_test.go); what it
	// does to this one is the same whoever set it.
	t.Run("a halt refuses an open", func(t *testing.T) {
		gs.kill = domain.KillSwitch{Halted: true, Reason: "venue incident"}
		cli("", "guard").want(t, 0, "platform      HALTED since", "venue incident")
		cli("n\n", append([]string{"positions", "open"}, size...)...).want(t, 1, "the platform is halted since", "venue incident")
		gs.kill = domain.KillSwitch{}
	})

	// Whether a close is sent comes from the published mode, whatever the kill
	// switch says.
	t.Run("a mode that sends nothing fails a close and refuses an open", func(t *testing.T) {
		raw, err := json.Marshal(orderguard.Settings{Env: "ci", Mode: orderguard.ModeOff})
		if err != nil {
			t.Fatal(err)
		}
		if err := gs.SaveOrderGuardSettings(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
		ps.mu.Lock()
		ps.positions["p1"].Status = domain.PositionStatusOpen
		ps.mu.Unlock()
		cli("", "positions", "close", "p1").want(t, 1, "Close requested", "mode is off", "will not be closed")

		before := storedPositions(ps)
		cli("", append([]string{"positions", "open", "-yes"}, size...)...).want(t, 1, "nothing was created")
		if n := storedPositions(ps); n != before {
			t.Fatalf("stored positions = %d, want %d", n, before)
		}
	})
}

// gembo serves h over HTTP and returns a way to run the CLI against it.
func gembo(t *testing.T, h http.Handler) func(args ...string) cliRun {
	t.Helper()
	srv := gemboServer(t, h)
	return func(args ...string) cliRun { return runGembo(t, srv.URL, "", args...) }
}

var openHalfBTC = []string{"positions", "open", "-yes", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "0.5"}

func TestGemboCLISendsTheSpreadLimits(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	// The spread to close at is 0.50% with these books.
	spreadBooks(h.store.(*mockStore), 0)
	cli := gembo(t, h)

	cli(append(openHalfBTC, "-target-spread", "0.6")...).want(t, 1, "spread_threshold_met", "target_spread_pct 0.6")
	if n := storedPositions(ps); n != 0 {
		t.Fatalf("stored positions = %d after a refusal, want 0", n)
	}

	cli(append(openHalfBTC, "-target-spread", "0.1", "-stop-loss-spread", "2", "-max-hold", "4h")...).
		want(t, 0, "Created position")
	p := ps.positions["pos-"+sizedBTC]
	if p == nil || p.ArbitrageType != domain.ArbitrageTypeSpread || !p.TargetSpreadPct.Equal(dec("0.1")) ||
		!p.StopLossSpreadPct.Equal(dec("2")) || p.MaxHoldDuration != 4*60*60 {
		t.Fatalf("stored position = %+v, want the spread limits", p)
	}
	cli("positions", "show", p.ID).want(t, 0, "target 0.1%", "stop-loss 2%", "max hold 14400s")
}

func TestGemboCLIWithATokenTheAPIRefuses(t *testing.T) {
	expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "test-user-id", "exp": time.Now().Add(-time.Minute).Unix(),
	}).SignedString([]byte(testJWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	openPositionFor(ps)
	srv := gemboServer(t, h)

	for name, token := range map[string]string{
		"expired":        expired,
		"another secret": tokenSignedWith("not-the-api's-secret"),
		"not a token":    "garbage",
	} {
		for _, args := range [][]string{
			{"positions", "list"},
			{"positions", "close", "p1"},
			{"positions", "wait", "p1"},
			openHalfBTC,
			{"guard"},
			{"flatten", "-yes"},
		} {
			r := runGemboWithToken(t, srv.URL, token, "", args...)
			r.want(t, 1, "unauthorized", "HTTP 401", "invalid or expired token")
			if t.Failed() {
				t.Fatalf("with a token that is %s: %v", name, args)
			}
		}
	}
	if gs.kill.Halted || storedPositions(ps) != 1 || statusOf(ps, "p1") != domain.PositionStatusOpen {
		t.Errorf("something changed: kill switch %v, %d positions, p1 %s", gs.kill.Halted, storedPositions(ps), statusOf(ps, "p1"))
	}
}

// The preflight's account of both books, as the built gembo prints it.
func TestGemboCLIPreflightShowsTheBooks(t *testing.T) {
	bybit, okx := walkedBooks()
	h := depthHandler(bybit, okx)
	WithDepthWarnImpact(dec("0.2"))(h)
	cli := gembo(t, h)
	args := []string{"positions", "preflight", "-symbol", sizedBTC, "-long", "bybit", "-short", "okx", "-size", "2"}

	cli(append(args, "-portion", "0.5")...).want(t, 0,
		"depth     long bybit: in 0.15% at 100.15, out 0.15% at 99.85 (book 0.0s old)",
		"short okx: in 0.3% at 99.7, out 0.3% at 100.3",
		"one portion of 0.5: long in 0.1% at 100.1",
		"warning   [thin_depth] okx short leg: at the whole size of 2 the impact is 0.3% going in", "can open  yes")

	okx.age = 2 * time.Minute
	cli(args...).want(t, 0, "depth     unknown: okx short: the book cannot be used: quote is stale", "can open  yes")
}

// The preflight and the create route size an open alike, so the route refuses
// only what changed between the two. What it then says reaches the operator.
func TestGemboCLIShowsWhyTheCreateRouteRejectsASize(t *testing.T) {
	h, ps := newGuardHandler(&fakeGuardStore{})
	raised := bybitLimits
	raised.minAmount = "1"
	cli := gembo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/deals" {
			h.store = newSizedStore(sizedBTC, "61000", raised.market("bybit", sizedBTC), okxLimits.market("okx", sizedBTC))
		}
		h.ServeHTTP(w, r)
	}))

	cli(openHalfBTC...).want(t, 1, "can open  yes", "order_size_rejected (HTTP 400)", "no order was sent", "[min_contracts] bybit: ")
	if n := storedPositions(ps); n != 0 {
		t.Fatalf("stored positions = %d, want 0", n)
	}
}

// oneJSON reads stdout as exactly one JSON value.
func oneJSON[T any](t *testing.T, r cliRun) T {
	t.Helper()
	var v T
	dec := json.NewDecoder(strings.NewReader(r.stdout))
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s\nstderr:\n%s", err, r.stdout, r.stderr)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		t.Fatalf("stdout holds more than one JSON value:\n%s", r.stdout)
	}
	return v
}

func hasKeys(t *testing.T, what string, got any, keys ...string) map[string]any {
	t.Helper()
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want an object", what, got)
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			t.Errorf("%s has no %q: %v", what, k, m)
		}
	}
	return m
}

// -json is what a script reads, so each command's shape is held to.
func TestGemboCLIJSONOfEveryCommand(t *testing.T) {
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	signals := &fakeSignaler{listeners: 1}
	h.signals = signals
	settings := orderguard.Settings{Env: "ci", Mode: orderguard.ModeLive, Caps: config.OrderCaps{
		MaxOrderNotional: dec("100000"), MaxLegNotional: dec("100000"), MaxVenueGrossNotional: dec("100000"),
		MaxOpenPositions: 5, MaxLeverage: 2, MaxDailyRealizedLoss: dec("10"),
	}}
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.SaveOrderGuardSettings(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	cli := gembo(t, h)
	run := func(code int, args ...string) any {
		t.Helper()
		r := cli(append([]string{"-json"}, args...)...)
		r.want(t, code)
		return oneJSON[any](t, r)
	}
	position := []string{"id", "status", "symbol", "long_exchange_id", "short_exchange_id", "long_filled_base_qty", "short_filled_base_qty"}
	preflight := []string{"symbol", "can_open", "errors", "warnings", "long", "short", "order_base_qtys",
		"depth", "portion_depth", "depth_issues"}

	hasKeys(t, "preflight", run(0, append([]string{"positions", "preflight"}, openHalfBTC[3:]...)...), preflight...)

	opened := hasKeys(t, "open", run(0, openHalfBTC...), "preflight", "position")
	hasKeys(t, "open.preflight", opened["preflight"], preflight...)
	created := hasKeys(t, "open.position", opened["position"], position...)
	id, _ := created["id"].(string)

	listed, ok := run(0, "positions", "list").([]any)
	if !ok || len(listed) != 1 {
		t.Fatalf("list = %v, want an array of one", listed)
	}
	hasKeys(t, "list[0]", listed[0], position...)

	shown := hasKeys(t, "show", run(0, "positions", "show", id), "position", "orders")
	hasKeys(t, "show.position", shown["position"], position...)

	delete(ps.positions, id)
	openPositionFor(ps)
	if got := hasKeys(t, "close", run(0, "positions", "close", "p1"), position...); got["status"] != "closing" {
		t.Errorf("close status = %v, want closing", got["status"])
	}
	ps.positions["p1"].Status = domain.PositionStatusClosed
	hasKeys(t, "wait", run(0, "positions", "wait", "p1"), position...)

	state := hasKeys(t, "guard", run(0, "guard"), "settings", "settings_at", "kill_switch", "halt",
		"open_positions", "waiting_trades", "waiting_entries", "position_manager_listening")
	hasKeys(t, "guard.settings", state["settings"], "env", "mode", "automatic", "caps")
	if _, served := state["usage"]; served {
		t.Errorf("guard: the private API serves a user the totals over all users: %v", state["usage"])
	}

	// Halting and resuming are the admin API's, which gembo-admin asks.
	adminURL, _, _ := serveAdmin(t, h, gs)
	staff := func(args ...string) any {
		t.Helper()
		r := runGemboAdminWithToken(t, adminURL, staffToken(t, staffUserID), "", append([]string{"-json"}, args...)...)
		r.want(t, 0)
		return oneJSON[any](t, r)
	}
	status := []string{"halted", "halt", "waiting", "suggested_messages"}
	halt := []string{"id", "kind", "source", "message", "note", "expected_back", "started_at", "started_by", "ended_at", "ended_by"}
	if got := hasKeys(t, "halt", staff("halt", "-yes"), append(status, "started")...); got["halted"] != true || got["started"] != true {
		t.Errorf("halt = %v", got)
	}
	hasKeys(t, "halt show", staff("halt", "show"), status...)
	hasKeys(t, "halt change", staff("halt", "change", "-note", "n", "-yes"), status...)
	resumed := hasKeys(t, "resume", staff("resume", "-yes"), append(status, "resumed", "ended")...)
	if resumed["halted"] != false || resumed["resumed"] != true {
		t.Errorf("resume = %v", resumed)
	}
	hasKeys(t, "resume.ended", resumed["ended"], halt...)
	if history, ok := staff("halt", "history").([]any); !ok || len(history) != 1 {
		t.Errorf("halt history = %v, want an array of one", history)
	} else {
		hasKeys(t, "history[0]", history[0], halt...)
	}
	if got := hasKeys(t, "resume again", staff("resume", "-yes"), "halted", "resumed", "ended"); got["resumed"] != false {
		t.Errorf("resume of nothing = %v", got)
	}

	flattened := func(result string, args ...string) {
		t.Helper()
		ps.positions["p1"].Status = domain.PositionStatusOpen
		got, ok := run(0, append([]string{"flatten", "-yes"}, args...)...).([]any)
		if !ok || len(got) != 1 {
			t.Fatalf("flatten = %v, want an array of one", got)
		}
		if r := hasKeys(t, "flatten[0]", got[0], "position_id", "symbol", "status", "result"); r["result"] != result {
			t.Errorf("flatten %v result = %v, want %s", args, r["result"], result)
		}
	}
	flattened("close_requested")
	// position-manager closes it as it takes the request.
	signals.during = func(context.Context) {
		ps.mu.Lock()
		defer ps.mu.Unlock()
		ps.positions["p1"].Status = domain.PositionStatusClosed
	}
	flattened("closed", "-wait", "1m")
}

// goneSignaler is a position-manager that is listening when asked about, and
// gone when the request is published.
type goneSignaler struct{ fakeSignaler }

func (g *goneSignaler) PubSubNumSub(ctx context.Context, _ ...string) *goredis.MapStringIntCmd {
	cmd := goredis.NewMapStringIntCmd(ctx)
	cmd.SetVal(map[string]int64{rediskey.PositionManagerListening(): 1})
	return cmd
}

// With position-manager not listening, the CLI must not report anything as asked
// for (issue #95).
func TestGemboCLIWhenPositionManagerIsNotListening(t *testing.T) {
	for name, tt := range map[string]struct {
		signals  signaler
		guard    string
		openSays string
	}{
		"known beforehand":     {&fakeSignaler{}, "NOT LISTENING", "position-manager is not listening"},
		"gone after the check": {&goneSignaler{}, "listening for requests", "position_manager_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			h, ps := newGuardHandler(&fakeGuardStore{})
			h.signals = tt.signals
			cli := gembo(t, h)

			cli("guard").want(t, 0, tt.guard)
			cli(openHalfBTC...).want(t, 1, tt.openSays)
			if n := storedPositions(ps); n != 0 {
				t.Fatalf("stored positions = %d, want 0", n)
			}

			openPositionFor(ps)
			cli("positions", "close", "p1").want(t, 1, "position_manager_unavailable")
			// Run again: it must not read as "already closing".
			for _, args := range [][]string{{"flatten", "-yes"}, {"flatten", "-yes", "-wait", "1m"}} {
				cli(args...).want(t, 1, "p1", "position_manager_unavailable")
			}
			if got := statusOf(ps, "p1"); got != domain.PositionStatusOpen {
				t.Fatalf("status = %s, want open", got)
			}
		})
	}
}

// "gembo auth" against the real login, the real token check and the real
// account route: what the CLI keeps after a sign-in is what the API accepts,
// and what it refuses it says so.
func TestGemboCLIAuthAgainstTheRealRoutes(t *testing.T) {
	const email, password = "operator@example.test", "correct horse battery staple"
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	users := newMockUserStore()
	user := &domain.User{ID: "operator-1", Email: email, PasswordHash: string(hash)}
	users.usersByID[user.ID], users.usersByEmail[email] = user, user

	// The write these steps try: deleting the user's pending position, which
	// needs a session and nothing else.
	deletePending := []string{"positions", "delete", "-yes", "p1"}
	build := func(secret string) *Handler {
		h, ps := newGuardHandler(&fakeGuardStore{})
		p := openPositionFor(ps)
		p.UserID, p.Status = user.ID, domain.PositionStatusPending
		h.userStore, h.jwtSecret, h.tokenTTL = users, secret, 24*time.Hour
		return h
	}
	var current atomic.Pointer[Handler]
	current.Store(build(testJWTSecret))
	srv := gemboServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { current.Load().ServeHTTP(w, r) }))
	stillPending := func() bool {
		ps := current.Load().positionStore.(*mockPositionStore)
		ps.mu.Lock()
		defer ps.mu.Unlock()
		p := ps.positions["p1"]
		return p != nil && p.Status == domain.PositionStatusPending
	}

	// A machine is a config directory: its own sessions file.
	dir := t.TempDir()
	cliAt := func(dir, stdin string, args ...string) cliRun {
		t.Helper()
		return runGemboWithEnv(t, map[string]string{"GEMBO_CONFIG_DIR": dir}, stdin, append([]string{"-api", srv.URL}, args...)...)
	}
	cli := func(stdin string, args ...string) cliRun {
		t.Helper()
		return cliAt(dir, stdin, args...)
	}

	cli("", "positions", "list").want(t, 1, "not signed in")
	cli("wrong\n", "auth", "login", "-email", email, "-password-stdin").want(t, 1, "invalid_credentials")

	r := cli(password+"\n", "auth", "login", "-email", email, "-password-stdin")
	r.want(t, 0, "Signed in to "+srv.URL+" as "+email, "The session ends")

	// The token the CLI kept is one the real middleware accepts, and the real
	// account route says who it is.
	cli("", "auth", "status").want(t, 0, "Signed in   yes, as "+email)
	cli("", "positions", "list").want(t, 0)

	// The API's signing key changes: the session looks fine here and is refused.
	current.Store(build("another signing key, at least 32 bytes long"))
	cli("", "auth", "status").want(t, 1, "NO: the API does not accept the stored session")
	cli("", "positions", "list").want(t, 1, "unauthorized", "stored session", "auth login")

	// The user is deleted while the session is stored. Every route notices, not
	// only the account one: a read (positions) and a write (a close, which is
	// also refused and asks for nothing) both fail, with the operator told to
	// sign in again, and the API says why.
	current.Store(build(testJWTSecret))
	cli("", "positions", "list").want(t, 0)
	delete(users.usersByID, user.ID)
	cli("", "auth", "status").want(t, 1, "NO: the API does not accept the stored session (account no longer exists)")
	cli("", "positions", "list").want(t, 1, "unauthorized", "account no longer exists", "stored session", "auth login")
	cli("", deletePending...).want(t, 1, "unauthorized", "account no longer exists", "auth login")
	if !stillPending() {
		t.Fatal("a deleted user's session deleted a position")
	}
	// The account is back (restored from a backup, say) and so is the session:
	// the token was never ended, its user was missing.
	users.usersByID[user.ID] = user
	cli("", "positions", "list").want(t, 0)

	// Logout asks the real API to end the token, and then the CLI forgets it. A
	// copy of the token, as someone who read the file would hold it, no longer
	// works: the real middleware refuses it on a read route and on a write route,
	// and the CLI tells the operator who holds it to sign in again.
	copied := storedToken(t, dir)
	h := current.Load()
	cli("", "auth", "logout").want(t, 0, "Signed out of "+srv.URL, "The API ended the token")
	cli("", "positions", "list").want(t, 1, "not signed in")
	runGemboWithToken(t, srv.URL, copied, "", "positions", "list").want(t, 1, "unauthorized", "token was ended", "auth login")
	runGemboWithToken(t, srv.URL, copied, "", "auth", "status").want(t, 1, "does not accept the stored session")
	if h.denylist == nil || len(h.denylist.(*fakeDenylist).revoked) != 1 {
		t.Fatalf("denylist = %+v, want the one token that logged out", h.denylist)
	}

	// Logout everywhere (issue #112): the operator is signed in on two machines,
	// the second's token is copied out as a leak would be, and one command from
	// the first ends all of them. The real route reads who is asking from the
	// real token, writes the user's cutoff, and the real middleware then refuses
	// every token of the user, on a read route and on a write route.
	laptop2 := t.TempDir()
	cli(password+"\n", "auth", "login", "-email", email, "-password-stdin").want(t, 0, "Signed in to")
	cliAt(laptop2, password+"\n", "auth", "login", "-email", email, "-password-stdin").want(t, 0, "Signed in to")
	leaked := storedToken(t, laptop2)
	cli("", "positions", "list").want(t, 0)
	cliAt(laptop2, "", "positions", "list").want(t, 0)

	cli("", "auth", "logout", "-everywhere").want(t, 0, "Signed out of "+srv.URL, "The API ended every token of this user, on every machine")
	deny := current.Load().denylist.(*fakeDenylist)
	cutoff := deny.cutoff(user.ID)
	if cutoff.IsZero() {
		t.Fatal("the API recorded no cutoff for the user")
	}
	if n := len(deny.revoked); n != 1 {
		t.Errorf("revoked tokens = %d, want the one from the plain logout above and none added by logging out everywhere", n)
	}
	cli("", "positions", "list").want(t, 1, "not signed in")
	// The other machine's session and the copied token are both refused, and the
	// position is not deleted: the write route does not get past the middleware.
	cliAt(laptop2, "", "positions", "list").want(t, 1, "unauthorized", "every token of this user was ended", "auth login")
	cliAt(laptop2, "", deletePending...).want(t, 1, "unauthorized", "every token of this user was ended")
	runGemboWithToken(t, srv.URL, leaked, "", "positions", "list").want(t, 1, "unauthorized", "every token of this user was ended")
	if !stillPending() {
		t.Fatal("a token that was ended by logging out everywhere deleted a position")
	}
	// What the second machine is told to do works the second after: a sign-in
	// made in the cutoff's own second would be ended with the rest.
	time.Sleep(time.Until(cutoff.Add(time.Second)) + 50*time.Millisecond)
	cliAt(laptop2, password+"\n", "auth", "login", "-email", email, "-password-stdin").want(t, 0, "Signed in to")
	cliAt(laptop2, "", "positions", "list").want(t, 0)
	runGemboWithToken(t, srv.URL, leaked, "", "positions", "list").want(t, 1, "every token of this user was ended")

	// A machine whose stored token was ended from elsewhere cannot ask for
	// anything: the API does not know who is asking. Logging out everywhere from
	// it is a failure that says so, not a logout that is claimed to be finished,
	// and the session is forgotten all the same.
	cli(password+"\n", "auth", "login", "-email", email, "-password-stdin").want(t, 0, "Signed in to")
	cliAt(laptop2, "", "auth", "logout", "-everywhere").want(t, 0, "The API ended every token of this user")
	cli("", "auth", "logout", "-everywhere").want(t, 1,
		"the other tokens of this user at "+srv.URL+" were NOT ended", "no longer accepts the stored token", "Sign in, then run this again")
	cli("", "positions", "list").want(t, 1, "not signed in")
}

// storedToken reads the token "gembo auth login" kept in the sessions file.
func storedToken(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Sessions map[string]struct {
			Token string `json:"token"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &file); err != nil || len(file.Sessions) != 1 {
		t.Fatalf("sessions file = %s (%v), want one session", raw, err)
	}
	for _, s := range file.Sessions {
		return s.Token
	}
	return ""
}

// The inbox commands against the real handlers and routes (issue #356).
func TestGemboCLIReadsTheInbox(t *testing.T) {
	f := newFakeInbox()
	f.seen, f.next = time.Now(), 7
	cli := gembo(t, newInboxHandler(f))

	cli("notifications", "list").want(t, 0, "mine", "info", mineID, "1 unread.", "notifications list -before 7")
	cli("notifications", "list", "-unread", "-severity", "warning", "-limit", "5", "-before", "9").want(t, 0, "mine")
	if q := f.query; !q.Unread || q.Severity != domain.SeverityWarning || q.Limit != 5 || q.Before != 9 {
		t.Errorf("query %+v", q)
	}
	cli("notifications", "show", mineID).want(t, 0, "mine", mineID)
	cli("notifications", "show", theirsID).want(t, 1, "not_found")
	cli("notifications", "read", mineID).want(t, 0, "Marked 1 read.")
	cli("notifications", "read", "-all").want(t, 0, "Marked 1 read.")
	cli("notifications", "read", theirsID).want(t, 1, "nothing was marked")
}

// The channel commands against the real handlers and routes (issue #358). What
// a command sends is what the API takes, and what it prints is what the API
// answers.
func TestGemboCLIKeepsTheChannels(t *testing.T) {
	f := newFakeInbox()
	f.deliveries = []domain.Delivery{{Destination: "pager", State: domain.DeliveryDelivered}}
	h := newInboxHandler(f)
	box := channelBox(t)
	WithChannels(box, webhook.Policy{})(h)
	srv := gemboServer(t, h)
	cli := func(stdin string, args ...string) cliRun {
		return runGembo(t, srv.URL, stdin, append([]string{"notifications", "channels"}, args...)...)
	}

	cli("", "list").want(t, 0, "No channels.")
	cli(hookURL+"\n", "add", "webhook", "-name", "pager", "-url-stdin", "-severity", "warning", "-topics", "position.*").
		want(t, 0, "Added channel pager", "hooks.example.com/…1234", "whsec_")
	if len(f.destinations) != 1 || held(t, box, f.destinations[0].Settings).URL != hookURL ||
		f.destinations[0].MinSeverity != domain.SeverityWarning {
		t.Fatalf("stored %+v", f.destinations)
	}
	id := f.destinations[0].ID
	cli("https://10.0.0.1/x\n", "add", "webhook", "-name", "lan", "-url-stdin").want(t, 1, "invalid_destination")
	cli("", "list").want(t, 0, "pager", "warning", "position.*", id)

	cli("", "test", id).want(t, 0, "Delivered to pager.")
	if len(f.tests) != 1 || f.tests[0].Topic != domain.TopicChannelTest {
		t.Fatalf("raised %+v", f.tests)
	}
	cli("", "update", "-rotate-secret", id).want(t, 0, "Updated channel pager", "whsec_")
	cli("", "update", "-disable", "-topics", "all", id).want(t, 0, "off", "topics all")
	p := f.patches[len(f.patches)-1]
	if p.Enabled == nil || *p.Enabled || p.Topics == nil || len(*p.Topics) != 0 {
		t.Errorf("patch %+v", p)
	}
	cli("", "test", id).want(t, 1, "destination_disabled")
	cli("", "remove", "-yes", id).want(t, 0, "Removed the channel pager")
	if len(f.destinations) != 0 {
		t.Errorf("left %+v", f.destinations)
	}
}

func TestGemboCLISetsItsRuleWarnings(t *testing.T) {
	cli := gembo(t, newRuleWarningsHandler(&fakeDistances{byUser: map[string]domain.RuleWarningDistances{}}))

	cli("notifications", "rule-warnings").want(t, 0, "none, so you are not told")
	cli("notifications", "rule-warnings", "-funding", "5", "-spread", "0.05").want(t, 0,
		"funding within 5 points of APR", "spread within 0.05 points")
	// One distance named leaves the other as it is.
	cli("notifications", "rule-warnings", "-funding", "8").want(t, 0, "funding within 8 points", "spread within 0.05 points")
	cli("notifications", "rule-warnings", "-spread", "off").want(t, 0, "funding within 8 points")
	cli("notifications", "rule-warnings", "-funding", "-1").want(t, 1, "invalid_distances", "over 0")
	cli("-json", "notifications", "rule-warnings").want(t, 0, `"funding_apr_pct"`, `"spread_pct"`)
}

func TestGemboCLISetsItsLiquidationWarnings(t *testing.T) {
	cli := gembo(t, newLevelsHandler(&fakeLevels{byUser: map[string]domain.LiquidationLevels{}}))

	cli("notifications", "liquidation-warnings").want(t, 0, "warn at 30% and under", "urgent at 15%", "starts with")
	cli("notifications", "liquidation-warnings", "-warn", "22.5", "-urgent", "9").want(t, 0, "warn at 22.5% and under, urgent at 9%")
	// One level named leaves the other as it is.
	cli("notifications", "liquidation-warnings", "-warn", "25").want(t, 0, "warn at 25% and under, urgent at 9%")
	cli("notifications", "liquidation-warnings", "-urgent", "30").want(t, 1, "invalid_levels", "urgent_pct must not be over warn_pct")
	cli("-json", "notifications", "liquidation-warnings").want(t, 0, `"warn_pct"`, `"default"`)
}
