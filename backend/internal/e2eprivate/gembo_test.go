package e2eprivate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// asked is how every command line starts: the API and -json come before the
// command.
const asked = "-api http://127.0.0.1:1 -json "

// askedAdmin is how a command for the admin API starts. It is kept in the lines
// as "admin: ".
const askedAdmin = "-api " + fakeAdminURL + " -json "

// answering is a GemboCLI whose binary ends every command the same way, and the
// command lines it was given, without how each starts.
func answering(code int, stdout, stderr string) (*GemboCLI, *[]string) {
	var lines []string
	g := NewGemboCLI("gembo", "http://127.0.0.1:1", "/gembo-config", WithGemboExec(
		func(_ context.Context, binary string, _, args []string, _ string) (GemboResult, error) {
			line, ok := strings.CutPrefix(strings.Join(args, " "), asked)
			staff := false
			if !ok {
				if line, ok = strings.CutPrefix(strings.Join(args, " "), askedAdmin); ok {
					line, staff = "admin: "+line, true
				} else {
					line = "WRONG START: " + line
				}
			}
			if (binary == fakeAdminBinary) != staff {
				line = "WRONG BINARY " + binary + ": " + line
			}
			lines = append(lines, line)
			return GemboResult{Code: code, Stdout: []byte(stdout), Stderr: []byte(stderr)}, nil
		}), WithAdminCLI(fakeAdminBinary, fakeAdminURL))
	return g, &lines
}

func TestGemboCommandLines(t *testing.T) {
	ctx := context.Background()
	req := OpenRequest{Symbol: "SOL/USDT:USDT", Long: "bybit", Short: "okx", Quantity: dec("3"), Leverage: 2}
	const size = "-symbol SOL/USDT:USDT -long bybit -short okx -size-type quantity -size 3 -leverage 2"
	withThresholds := req
	withThresholds.Target, withThresholds.StopLoss, withThresholds.MaxHold = dec("-0.05"), dec("0.2"), 45*time.Second
	withThresholds.MaxImpact = dec("0.5")

	// What the commands print does not matter here, only how they are asked.
	g, lines := answering(0, `{}`, "")
	_, _ = g.Preflight(ctx, req)
	_, _ = g.Open(ctx, req)
	_, _ = g.Open(ctx, withThresholds)
	_, _, _ = g.Show(ctx, "p1")
	_ = g.Close(ctx, "p1")
	_, _ = g.Wait(ctx, "p1", domain.PositionStatusClosed, 90*time.Second)
	_, _ = g.Wait(ctx, "p1", domain.PositionStatusFailed, time.Minute)
	_, _ = g.PnL(ctx, "p1")
	_, _ = g.Reconciliation(ctx, "p1")
	_, _ = g.Equity(ctx)
	_, _ = g.Guard(ctx)
	_ = g.Halt(ctx, "e2e private")
	_ = g.Resume(ctx)
	_ = g.Health(ctx)
	today := time.Now().UTC()
	want := []string{
		"positions preflight " + size,
		"positions open " + size + " -yes",
		// A negative threshold is one argument with its flag, not a flag of its own.
		"positions open " + size + " -max-impact 0.5 -yes -target-spread=-0.05 -stop-loss-spread=0.2 -max-hold=45s",
		"positions show p1",
		"positions close p1",
		"positions wait -for closed -timeout 1m30s p1",
		"positions wait -for failed -timeout 1m0s p1",
		"pnl show p1",
		"pnl reconcile p1",
		"pnl equity -from " + today.AddDate(0, 0, -1).Format(time.DateOnly) + " -to " + today.Format(time.DateOnly),
		"guard",
		"admin: halt -note e2e private -yes",
		"admin: resume -yes",
		"health",
	}
	if !slices.Equal(*lines, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(*lines, "\n"), strings.Join(want, "\n"))
	}

	g, lines = answering(0, `[]`, "")
	_, _ = g.List(ctx)
	_, _ = g.List(ctx, domain.PositionStatusOpen, domain.PositionStatusClosing)
	_, _ = g.Funding(ctx, "p1")
	_, _ = g.Markets(ctx, "okx")
	_, _ = g.Tickers(ctx, "okx")
	_, _ = g.FundingRates(ctx, "okx")
	want = []string{
		"positions list", "positions list -status open,closing", "positions funding p1",
		"markets okx", "tickers okx", "funding-rates okx",
	}
	if !slices.Equal(*lines, want) {
		t.Errorf("ran %q, want %q", *lines, want)
	}
}

// The password and the keys go to gembo on stdin and are in no argument. The
// stored credential is the one the direct client then opens with.
func TestSetUpSignsInAndStoresTheKeys(t *testing.T) {
	type run struct{ line, stdin string }
	var runs []run
	g := NewGemboCLI("gembo", "http://127.0.0.1:1", "/gembo-config", WithGemboExec(
		func(_ context.Context, _ string, _, args []string, stdin string) (GemboResult, error) {
			line := strings.TrimPrefix(strings.Join(args, " "), asked)
			if rest, ok := strings.CutPrefix(line, askedAdmin); ok {
				line = "admin: " + rest
			}
			runs = append(runs, run{line, stdin})
			out := `{"email":"op@localhost"}`
			if venue, ok := strings.CutPrefix(line, "credentials add -exchange "); ok {
				venue, _, _ = strings.Cut(venue, " ")
				out = `{"id":"cred-` + venue + `","exchange_id":"` + venue + `"}`
			}
			return GemboResult{Stdout: []byte(out)}, nil
		}), WithAdminCLI(fakeAdminBinary, fakeAdminURL))
	f, srv := newFakeAPI(t)
	f.answers["POST /v1/auth/login"] = `{"token":"tok"}`
	admin, adminSrv := newFakeAPI(t)
	admin.answers["POST /v1/auth/login"] = `{"token":"staff-tok"}`
	api := NewHTTPAPI(srv.URL)
	api.UseAdminAPI(adminSrv.URL)
	creds := []domain.ExchangeCredential{
		{ExchangeID: "bybit", APIKey: "key-b", APISecret: "secret-b"},
		{ExchangeID: "okx", APIKey: "key-o", APISecret: "secret-o", Passphrase: "phrase-o"},
	}
	if err := SetUp(context.Background(), g, api, "op@localhost", "pw-1", creds); err != nil {
		t.Fatal(err)
	}
	want := []run{
		{"auth login -email op@localhost -password-stdin", "pw-1\n"},
		{"admin: auth login -email op@localhost -password-stdin", "pw-1\n"},
		{"credentials add -exchange bybit -title e2e-private bybit -default -secrets-stdin", "key-b\nsecret-b\n"},
		{"credentials add -exchange okx -title e2e-private okx -default -secrets-stdin", "key-o\nsecret-o\nphrase-o\n"},
	}
	if !slices.Equal(runs, want) {
		t.Errorf("ran %q, want %q", runs, want)
	}
	// The direct client signed in by itself, and opens with those credentials.
	if _, err := api.Create(context.Background(), OpenRequest{Symbol: "X", Long: "bybit", Short: "okx", Quantity: dec("1")}); err != nil {
		t.Fatal(err)
	}
	b := f.bodies["POST /v1/positions"]
	if f.auth["POST /v1/positions"] != "Bearer tok" || b["long_credential_id"] != "cred-bybit" || b["short_credential_id"] != "cred-okx" {
		t.Errorf("opened with %v as %q", b, f.auth["POST /v1/positions"])
	}
}

// A key that gembo did not store stops the run before anything can be sent, and
// the error holds none of it.
func TestSetUpFailsOnAKeyThatWasNotStored(t *testing.T) {
	g := NewGemboCLI("gembo", "http://127.0.0.1:1", "/gembo-config", WithGemboExec(
		func(_ context.Context, _ string, _, args []string, _ string) (GemboResult, error) {
			if strings.Contains(strings.Join(args, " "), "credentials add") {
				return GemboResult{Code: 1, Stdout: []byte(`{"error":{"message":"the key looks masked","code":"invalid_credential","status":400}}`)}, nil
			}
			return GemboResult{Stdout: []byte(`{"email":"op@localhost"}`)}, nil
		}))
	f, srv := newFakeAPI(t)
	f.answers["POST /v1/auth/login"] = `{"token":"tok"}`
	err := SetUp(context.Background(), g, NewHTTPAPI(srv.URL), "op@localhost", "pw-1",
		[]domain.ExchangeCredential{{ExchangeID: "bybit", APIKey: "key-b", APISecret: "secret-b"}})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "invalid_credential" || !strings.Contains(err.Error(), "bybit") {
		t.Fatalf("got %v, want the API's refusal of the bybit key", err)
	}
	for _, secret := range []string{"key-b", "secret-b", "pw-1"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error holds a secret: %v", err)
		}
	}
}

func TestGemboGuard(t *testing.T) {
	g, _ := answering(0, `{"settings":{"env":"ci","mode":"live","automatic":{"auto_close":true,"rebalance":true,"spread_monitor":false,"reconcile":true},
		"caps":{"max_order_notional_usd":"10"}},"kill_switch":{"halted":true},"position_manager_listening":true}`, "")
	v, err := g.Guard(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !v.Published || !v.Listening || !v.Halted || v.Mode != orderguard.ModeLive || !v.AutoClose || v.SpreadMonitor ||
		!v.MaxOrderNotional.Equal(dec("10")) {
		t.Errorf("got %+v", v)
	}
	// Before position-manager has started once, nothing is published.
	g, _ = answering(0, `{"settings":null,"kill_switch":{"halted":false},"position_manager_listening":null}`, "")
	v, err = g.Guard(context.Background())
	if err != nil || v.Published || v.Listening {
		t.Errorf("got %+v, %v", v, err)
	}
}

// gembo -json prints the API's error on stdout, and every kind of command reads
// it there. One that exits 1 to answer "no" must not read it as that answer.
func TestGemboReportsTheAPIsError(t *testing.T) {
	ctx := context.Background()
	g, _ := answering(1, `{"error":{"message":"target_spread_pct 0.6 is already met","code":"spread_threshold_met","status":400}}`, "gembo: it failed\n")
	for name, call := range map[string]func() error{
		"open":      func() error { _, err := g.Open(ctx, OpenRequest{}); return err },
		"preflight": func() error { _, err := g.Preflight(ctx, OpenRequest{}); return err },
		"pnl":       func() error { _, err := g.PnL(ctx, "p1"); return err },
		"reconcile": func() error { _, err := g.Reconciliation(ctx, "p1"); return err },
		"equity":    func() error { _, err := g.Equity(ctx); return err },
		"wait":      func() error { _, err := g.Wait(ctx, "p1", domain.PositionStatusClosed, time.Second); return err },
		"list":      func() error { _, err := g.List(ctx); return err },
		"tickers":   func() error { _, err := g.Tickers(ctx, "okx"); return err },
	} {
		err := call()
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != "spread_threshold_met" || ae.Status != 400 || !strings.Contains(ae.Message, "already met") {
			t.Errorf("%s: got %v, want the API's code and status", name, err)
		}
	}
}

// A failure that is no answer of the API is reported as gembo said it, and is no
// APIError.
func TestGemboReportsAFailureThatIsNotTheAPIs(t *testing.T) {
	g, _ := answering(1, `{"error":{"message":"not signed in"}}`, "gembo: not signed in to http://127.0.0.1:1\n")
	_, err := g.PnL(context.Background(), "p1")
	var ae *APIError
	if err == nil || errors.As(err, &ae) || !strings.Contains(err.Error(), "not signed in to") {
		t.Errorf("got %v", err)
	}
}

func TestGemboSaysWhyThePreflightRefusedAnOpen(t *testing.T) {
	g, _ := answering(1, `{"preflight":{"can_open":false,"errors":[{"code":"min_cost","message":"under the minimum"}]},"position":null}`, "")
	_, err := g.Open(context.Background(), OpenRequest{})
	if err == nil || !strings.Contains(err.Error(), "min_cost: under the minimum") {
		t.Errorf("got %v, want the preflight's reason", err)
	}
}

// An open that gembo failed and still printed a position for is returned with it,
// so that the run knows there is one.
func TestGemboOpenReturnsThePositionItPrintedWithTheError(t *testing.T) {
	g, _ := answering(1, `{"position":{"id":"p7"}}`, "gembo: something after\n")
	p, err := g.Open(context.Background(), OpenRequest{})
	if err == nil || p.ID != "p7" {
		t.Errorf("got %q, %v", p.ID, err)
	}
}

// A command fails when its exit status, or what it printed, is not what a script
// could rely on.
func TestGemboFailures(t *testing.T) {
	ctx := context.Background()
	show := func(g *GemboCLI) error { _, _, err := g.Show(ctx, "p1"); return err }
	list := func(g *GemboCLI) error { _, err := g.List(ctx); return err }
	pnl := func(g *GemboCLI) error { _, err := g.PnL(ctx, "p1"); return err }
	wait := func(g *GemboCLI) error {
		_, err := g.Wait(ctx, "p1", domain.PositionStatusClosed, time.Second)
		return err
	}
	const shown = `{"position":{"id":"p1"},"orders":[]}`
	for _, tc := range []struct {
		name           string
		call           func(*GemboCLI) error
		code           int
		stdout, stderr string
		want           string
	}{
		{"a non-zero exit", show, 1, shown, "gembo: broke", "exited 1: gembo: broke"},
		{"wrong usage", pnl, 2, "", "gembo: usage", "exited 2"},
		{"exit 1 and nothing printed", pnl, 1, "", "gembo: cannot reach the API", "cannot reach the API"},
		{"text instead of JSON", list, 0, "no positions\n", "", "did not print the JSON"},
		{"nothing at all", list, 0, "", "", "did not print the JSON"},
		{"two values", list, 0, "[]\n[]\n", "", "more than one JSON value"},
		{"another position", show, 0, `{"position":{"id":"p2"},"orders":[]}`, "", `printed position "p2"`},
		{"exit 0 for an incomplete P&L", pnl, 0, `{"complete":false}`, "", "contradicts"},
		{"exit 1 for a complete P&L", pnl, 1, `{"complete":true}`, "", "contradicts"},
		{"a wait that exits 0 short of the status", wait, 0, `{"id":"p1","status":"open"}`, "", `as "open"`},
		{"a wait that ran out", wait, 1, `{"id":"p1","status":"open"}`, "gembo: position p1 is not closed", "is not closed"},
		{"an open with no position", func(g *GemboCLI) error { _, err := g.Open(ctx, OpenRequest{}); return err }, 0, `{"position":null}`, "", "printed no position"},
		{"a halt that left it off", func(g *GemboCLI) error { return g.Halt(ctx, "x") }, 0, `{"halted":false}`, "", "is off"},
		{"a resume that left it on", func(g *GemboCLI) error { return g.Resume(ctx) }, 0, `{"halted":true}`, "", "still on"},
		{"a resume that does not say", func(g *GemboCLI) error { return g.Resume(ctx) }, 0, `{}`, "", "still on"},
		{"an API that is not ok", func(g *GemboCLI) error { return g.Health(ctx) }, 0, `{"status":"starting"}`, "", `status "starting"`},
		{"a sign-in of someone else", func(g *GemboCLI) error { return g.SignIn(ctx, "a@x", "pw") }, 0, `{"email":"b@x"}`, "", `signed in "b@x"`},
		{"a credential with no ID", func(g *GemboCLI) error {
			_, err := g.AddCredential(ctx, domain.ExchangeCredential{ExchangeID: "okx"})
			return err
		}, 0, `{"exchange_id":"okx"}`, "", `credential ""`},
	} {
		g, _ := answering(tc.code, tc.stdout, tc.stderr)
		if err := tc.call(g); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}

// The binary gets its config directory and its stdin, and nothing else of the
// run's environment, which holds the keys of the test accounts.
func TestGemboBinaryGetsOnlyItsConfigDir(t *testing.T) {
	t.Setenv("CI_BYBIT_API_KEY", "leak")
	t.Setenv("GEMBO_SESSION", "leak")
	path := filepath.Join(t.TempDir(), "gembo")
	// A stand-in that says what it was given: its environment and stdin on stderr.
	script := "#!/bin/sh\n/usr/bin/env >&2\n/bin/cat >&2\nif [ \"$4\" = halt ]; then exit 3; fi\nif [ \"$4\" = guard ]; then exec /bin/sleep 30; fi\necho '[]'\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(ctx context.Context, env, args []string, stdin string) (GemboResult, error) {
		return execGembo(ctx, path, env, args, stdin)
	}
	g := NewGemboCLI(path, "http://127.0.0.1:1", "/gembo-config")
	list := []string{"-api", "http://127.0.0.1:1", "-json", "positions", "list"}
	res, err := run(context.Background(), g.env, list, "from-stdin\n")
	if err != nil || res.Code != 0 || strings.TrimSpace(string(res.Stdout)) != "[]" {
		t.Fatalf("got %d %q, %v", res.Code, res.Stdout, err)
	}
	got := string(res.Stderr)
	for _, want := range []string{"GEMBO_CONFIG_DIR=/gembo-config", "from-stdin"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, "leak") || strings.Contains(got, "HOME=") {
		t.Errorf("more of the environment reached gembo:\n%s", got)
	}

	// With no environment to give, it still gets none of this process's.
	res, err = run(context.Background(), nil, list, "")
	if err != nil || strings.Contains(string(res.Stderr), "leak") {
		t.Errorf("got %q, %v", res.Stderr, err)
	}

	// A non-zero exit is a result, not an error; a command cut short is an error.
	res, err = run(context.Background(), g.env, []string{"-api", "x", "-json", "halt"}, "")
	if err != nil || res.Code != 3 {
		t.Errorf("got exit %d, %v; want exit 3", res.Code, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := run(ctx, g.env, []string{"-api", "x", "-json", "guard"}, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a command that did not end: got %v", err)
	}
	if _, err := execGembo(context.Background(), filepath.Join(t.TempDir(), "missing"), g.env, nil, ""); err == nil {
		t.Error("a missing binary ran")
	}
}
