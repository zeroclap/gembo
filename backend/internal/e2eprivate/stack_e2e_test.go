//go:build e2e

package e2eprivate

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

// TestStackStartsUnderTheCIProfile starts the real processes, with no key and no
// order: Redis, Postgres, the collectors, the API, the worker and
// position-manager, under GEMBO_ENV=ci. It checks what the run relies on before it
// sends anything: the API answers `gembo health`, the operator signs in with
// gembo, position-manager takes requests in live mode with every automatic path
// on and the ci cap, a restart changes the mode, and gembo reads what the run
// reads.
//
// It needs the built binaries (make e2e-private-build) and redis-server and
// Postgres in PATH:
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

	stack, err := StartStack(ctx, StackConfig{BinDir: bin, ConfigPath: config, Exchanges: []string{"bybit", "binance", "okx"}, AdminAPI: true})
	if err != nil {
		t.Fatalf("start the stack: %v", err)
	}
	defer stack.Stop()

	gembo, api := stack.Gembo(), NewHTTPAPI(stack.APIURL)
	api.UseAdminAPI(stack.AdminURL)
	if err := SetUp(ctx, gembo, api, stack.Email, stack.Password, nil); err != nil {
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
			if g, err = gembo.Guard(ctx); err == nil && g.Listening && g.Published && g.Mode == mode {
				return g
			}
		}
		t.Fatalf("position-manager is not listening in %s: %+v\n%s", mode, g, stack.LogTail(20))
		return g
	}

	g := waitGuard(orderguard.ModeLive)
	if !g.AutoClose || !g.Rebalance || !g.SpreadMonitor || !g.Reconcile || !g.ArmedEntry || !g.ExitOrder ||
		!g.MaxLegNotional.Equal(decimal.NewFromInt(15)) {
		t.Errorf("an automatic path is off: %+v", g)
	}
	if !g.MaxOrderNotional.Equal(decimal.NewFromInt(12)) || g.Halted {
		t.Errorf("order cap %s halted=%v, want the ci cap 12 and no halt", g.MaxOrderNotional, g.Halted)
	}

	// The kill switch can be set and cleared by the operator the run created.
	if err := gembo.Halt(ctx, "stack test"); err != nil {
		t.Fatal(err)
	}
	if g, err := gembo.Guard(ctx); err != nil || !g.Halted {
		t.Errorf("the kill switch did not turn on: %v", err)
	}
	if err := gembo.Resume(ctx); err != nil {
		t.Fatalf("the operator cannot clear the kill switch: %v", err)
	}
	if g, err := gembo.Guard(ctx); err != nil || g.Halted {
		t.Errorf("the kill switch did not turn off: %v", err)
	}

	if err := stack.RestartPositionManager(ctx, orderguard.ModeDryRun); err != nil {
		t.Fatal(err)
	}
	waitGuard(orderguard.ModeDryRun)
	if err := stack.RestartPositionManager(ctx, orderguard.ModeLive); err != nil {
		t.Fatal(err)
	}
	waitGuard(orderguard.ModeLive)

	// What the run reads, on an empty database.
	if listed, err := gembo.List(ctx); err != nil || len(listed) != 0 {
		t.Errorf("gembo positions list: %v, %v", listed, err)
	}
	if active, err := api.Active(ctx); err != nil || len(active) != 0 {
		t.Errorf("active positions: %v, %v", active, err)
	}
	for _, venue := range []string{"bybit", "binance", "okx"} {
		// The collector may not have stored anything yet; each list is read all
		// the same.
		if _, err := NewPublicData(gembo, nil).Snapshot(ctx, []string{venue}); err != nil {
			t.Errorf("gembo market data of %s: %v", venue, err)
		}
	}
	const nowhere = "00000000-0000-0000-0000-000000000000"
	for what, read := range map[string]func() error{
		"the P&L":     func() error { _, err := gembo.PnL(ctx, nowhere); return err },
		"the funding": func() error { _, err := gembo.Funding(ctx, nowhere); return err },
		"the wait":    func() error { _, err := gembo.Wait(ctx, nowhere, domain.PositionStatusFailed, time.Minute); return err },
	} {
		var ae *APIError
		if err := read(); !errors.As(err, &ae) || ae.Status != 404 {
			t.Errorf("%s of a position that does not exist: %v", what, err)
		}
	}
	// With no key stored the account collector waits for one (issue #148), so no
	// process has exited.
	if err := stack.Alive(); err != nil {
		t.Errorf("a process exited: %v", err)
	}
}
