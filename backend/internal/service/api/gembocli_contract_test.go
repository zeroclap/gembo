package api

// The gembo operator CLI (issue #71, cmd/gembo) reads this API's replies with
// types of its own, so that it links none of the API's code. Its own tests run
// against a fake API written from reading these handlers. This test runs the
// CLI against the real handlers instead, so that a change to a route, a field
// or the envelope that the CLI reads fails here and not in front of an operator.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/gembocli"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

type cliRun struct {
	code           int
	stdout, stderr string
}

func runGembo(t *testing.T, apiURL, stdin string, args ...string) cliRun {
	t.Helper()
	env := map[string]string{"GEMBO_API_URL": apiURL, "GEMBO_TOKEN": testToken()}
	var stdout, stderr bytes.Buffer
	code := gembocli.Run(context.Background(), args, gembocli.Process{
		Stdin:  strings.NewReader(stdin),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(k string) string { return env[k] },
	})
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
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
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
		cli("", "guard").want(t, 0, "mode          unknown", "kill switch   off")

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
			"mode          live; env ci", "auto_close on", "kill switch   off",
			"max_order_notional_usd", "20", "max_leg_notional_usd", "50",
			"max_venue_gross_notional_usd", "100", "max_open_positions", "2", "max_leverage",
			"realized P&L today -4")
		cli("n\n", append([]string{"positions", "open"}, size...)...).want(t, 1, "mode live, kill switch off")
	})

	t.Run("halt and resume set the kill switch", func(t *testing.T) {
		cli("", "halt", "-reason", "venue incident").want(t, 0, "Kill switch ON", "venue incident")
		if !gs.kill.Halted || !strings.Contains(gs.kill.Reason, "venue incident") {
			t.Fatalf("kill switch = %+v", gs.kill)
		}
		cli("", "guard").want(t, 0, "kill switch   ON", "venue incident")
		cli("n\n", append([]string{"positions", "open"}, size...)...).want(t, 1, "kill switch is ON")

		cli("", "resume").want(t, 0, "Kill switch off")
		if gs.kill.Halted {
			t.Fatalf("kill switch = %+v, want cleared", gs.kill)
		}
		cli("", "halt").want(t, 0, "Kill switch ON") // a halt needs nothing but the command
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

		cli("", "resume").want(t, 0, "Kill switch off")
		before := storedPositions(ps)
		cli("", append([]string{"positions", "open", "-yes"}, size...)...).want(t, 1, "nothing was created")
		if n := storedPositions(ps); n != before {
			t.Fatalf("stored positions = %d, want %d", n, before)
		}
	})
}
