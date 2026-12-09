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

// answering is a GemboCLI whose binary ends every command the same way, and the
// command lines it was given.
func answering(code int, stdout, stderr string) (*GemboCLI, *[]string) {
	var lines []string
	g := NewGemboCLI("gembo", "http://127.0.0.1:1", "tok", WithGemboExec(
		func(_ context.Context, _, args []string) (GemboResult, error) {
			lines = append(lines, strings.Join(args, " "))
			return GemboResult{Code: code, Stdout: []byte(stdout), Stderr: []byte(stderr)}, nil
		}))
	return g, &lines
}

func TestGemboCommandLines(t *testing.T) {
	ctx := context.Background()
	req := OpenRequest{Symbol: "SOL/USDT:USDT", Long: "bybit", Short: "okx", Quantity: dec("3"), Leverage: 2}
	const size = "-symbol SOL/USDT:USDT -long bybit -short okx -size-type quantity -size 3 -leverage 2"
	withThresholds := req
	withThresholds.Target, withThresholds.StopLoss, withThresholds.MaxHold = dec("-0.05"), dec("0.2"), 45*time.Second

	// What the commands print does not matter here, only how they are asked.
	g, lines := answering(0, `{}`, "")
	_, _ = g.Preflight(ctx, req)
	_, _ = g.Open(ctx, req)
	_, _ = g.Open(ctx, withThresholds)
	_, _, _ = g.Show(ctx, "p1")
	_ = g.Close(ctx, "p1")
	_, _ = g.Wait(ctx, "p1", domain.PositionStatusClosed, 90*time.Second)
	_, _ = g.PnL(ctx, "p1")
	_, _ = g.Reconciliation(ctx, "p1")
	_, _ = g.Equity(ctx)
	_, _ = g.Guard(ctx)
	_ = g.Halt(ctx, "e2e private")
	_ = g.Resume(ctx)
	today := time.Now().UTC()
	want := []string{
		"-json positions preflight " + size,
		"-json positions open " + size + " -yes",
		// A negative threshold is one argument with its flag, not a flag of its own.
		"-json positions open " + size + " -yes -target-spread=-0.05 -stop-loss-spread=0.2 -max-hold=45s",
		"-json positions show p1",
		"-json positions close p1",
		"-json positions wait -for closed -timeout 1m30s p1",
		"-json pnl show p1",
		"-json pnl reconcile p1",
		"-json pnl equity -from " + today.AddDate(0, 0, -1).Format(time.DateOnly) + " -to " + today.Format(time.DateOnly),
		"-json guard",
		"-json halt -reason e2e private",
		"-json resume",
	}
	if !slices.Equal(*lines, want) {
		t.Errorf("ran\n%s\nwant\n%s", strings.Join(*lines, "\n"), strings.Join(want, "\n"))
	}

	g, lines = answering(0, `[]`, "")
	_, _ = g.List(ctx)
	_, _ = g.List(ctx, domain.PositionStatusOpen, domain.PositionStatusClosing)
	if want := []string{"-json positions list", "-json positions list -status open,closing"}; !slices.Equal(*lines, want) {
		t.Errorf("ran %q, want %q", *lines, want)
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

func TestGemboReportsTheAPIsError(t *testing.T) {
	g, _ := answering(1, "", "gembo: api spread_threshold_met (HTTP 400): target_spread_pct 0.6 is already met\n")
	_, err := g.Open(context.Background(), OpenRequest{})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "spread_threshold_met" || ae.Status != 400 || !strings.Contains(ae.Message, "already met") {
		t.Errorf("got %v, want the API's code and status", err)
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
	} {
		g, _ := answering(tc.code, tc.stdout, tc.stderr)
		if err := tc.call(g); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error with %q", tc.name, err, tc.want)
		}
	}
}

// The binary gets the API's address and the token, and nothing else of the run's
// environment, which holds the keys of the test accounts.
func TestGemboBinaryGetsOnlyItsAPIAndToken(t *testing.T) {
	t.Setenv("CI_BYBIT_API_KEY", "leak")
	t.Setenv("GEMBO_SESSION", "leak")
	path := filepath.Join(t.TempDir(), "gembo")
	// A stand-in that says what it was given: its environment on stderr.
	script := "#!/bin/sh\n/usr/bin/env >&2\nif [ \"$2\" = halt ]; then exit 3; fi\nif [ \"$2\" = guard ]; then exec /bin/sleep 30; fi\necho '[]'\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	run := execGembo(path)
	g := NewGemboCLI(path, "http://127.0.0.1:1", "tok")
	res, err := run(context.Background(), g.env, []string{"-json", "positions", "list"})
	if err != nil || res.Code != 0 || strings.TrimSpace(string(res.Stdout)) != "[]" {
		t.Fatalf("got %d %q, %v", res.Code, res.Stdout, err)
	}
	got := string(res.Stderr)
	for _, want := range []string{"GEMBO_API_URL=http://127.0.0.1:1", "GEMBO_TOKEN=tok"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	if strings.Contains(got, "leak") || strings.Contains(got, "HOME=") {
		t.Errorf("more of the environment reached gembo:\n%s", got)
	}

	// With no environment to give, it still gets none of this process's.
	res, err = run(context.Background(), nil, []string{"-json", "positions", "list"})
	if err != nil || strings.Contains(string(res.Stderr), "leak") {
		t.Errorf("got %q, %v", res.Stderr, err)
	}

	// A non-zero exit is a result, not an error; a command cut short is an error.
	res, err = run(context.Background(), g.env, []string{"-json", "halt"})
	if err != nil || res.Code != 3 {
		t.Errorf("got exit %d, %v; want exit 3", res.Code, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := run(ctx, g.env, []string{"-json", "guard"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a command that did not end: got %v", err)
	}
	if _, err := execGembo(filepath.Join(t.TempDir(), "missing"))(context.Background(), g.env, nil); err == nil {
		t.Error("a missing binary ran")
	}
}
