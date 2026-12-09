//go:build e2e

package e2eprivate

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// TestStackStartsUnderTheCIProfile starts the real processes, with no key and no
// order: Redis, Postgres, the collectors, the API, the worker and
// position-manager, under GEMBO_ENV=ci. It checks what the run relies on before it
// sends anything: the operator signs in, position-manager takes requests in live
// mode with every automatic path on and the ci cap, and a restart changes the mode.
//
// It needs the built binaries and redis-server and Postgres in PATH:
//
//	E2E_PRIVATE_BIN=bin/e2e-private-bin go test -tags e2e -run TestStackStarts ./internal/e2eprivate/
//
// and skips without E2E_PRIVATE_BIN.
func TestStackStartsUnderTheCIProfile(t *testing.T) {
	bin := os.Getenv("E2E_PRIVATE_BIN")
	if bin == "" {
		t.Skip("E2E_PRIVATE_BIN is not set")
	}
	config := os.Getenv("E2E_PRIVATE_CONFIG")
	if config == "" {
		config = "../../configs/config.yaml"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	stack, err := StartStack(ctx, StackConfig{BinDir: bin, ConfigPath: config, Exchanges: []string{"bybit", "binance", "okx"}})
	if err != nil {
		t.Fatalf("start the stack: %v", err)
	}
	defer stack.Stop()

	api := NewHTTPAPI(stack.APIURL)
	if err := api.SignIn(ctx, stack.Email, stack.Password); err != nil {
		t.Fatalf("%v\n%s", err, stack.LogTail(20))
	}
	if err := stack.StartOrderServices(); err != nil {
		t.Fatal(err)
	}

	waitGuard := func(mode orderguard.Mode) GuardView {
		t.Helper()
		var g GuardView
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
			var err error
			if g, err = api.Guard(ctx); err == nil && g.Listening && g.Published && g.Mode == mode {
				return g
			}
		}
		t.Fatalf("position-manager is not listening in %s: %+v\n%s", mode, g, stack.LogTail(20))
		return g
	}

	g := waitGuard(orderguard.ModeLive)
	if !g.AutoClose || !g.Rebalance || !g.SpreadMonitor || !g.Reconcile {
		t.Errorf("an automatic path is off: %+v", g)
	}
	if !g.MaxOrderNotional.Equal(decimal.NewFromInt(10)) || g.Halted {
		t.Errorf("order cap %s halted=%v, want the ci cap 10 and no halt", g.MaxOrderNotional, g.Halted)
	}

	// The kill switch can be set and cleared by the operator the run created.
	if err := api.Halt(ctx, "stack test"); err != nil {
		t.Fatal(err)
	}
	if g, _ := api.Guard(ctx); !g.Halted {
		t.Error("the kill switch did not turn on")
	}
	if err := api.Resume(ctx); err != nil {
		t.Fatalf("the operator cannot clear the kill switch: %v", err)
	}
	if g, _ := api.Guard(ctx); g.Halted {
		t.Error("the kill switch did not turn off")
	}

	if err := stack.RestartPositionManager(ctx, orderguard.ModeDryRun); err != nil {
		t.Fatal(err)
	}
	waitGuard(orderguard.ModeDryRun)
	if err := stack.RestartPositionManager(ctx, orderguard.ModeLive); err != nil {
		t.Fatal(err)
	}
	waitGuard(orderguard.ModeLive)

	// Routes the run reads, on an empty database.
	if active, err := api.Active(ctx); err != nil || len(active) != 0 {
		t.Errorf("active positions: %v, %v", active, err)
	}
	var ae *APIError
	if _, err := api.PnL(ctx, "00000000-0000-0000-0000-000000000000"); !errors.As(err, &ae) || ae.Status != 404 {
		t.Errorf("the P&L of a position that does not exist: %v", err)
	}
	// With no key stored the account collector has nothing to watch and exits;
	// the run stores the keys before it starts it. Any other process exiting is a
	// failure.
	if err := stack.Alive(); err != nil && !strings.HasPrefix(err.Error(), "account-data-collector exited") {
		t.Errorf("a process exited: %v", err)
	}
}
