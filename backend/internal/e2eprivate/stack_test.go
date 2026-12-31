package e2eprivate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/pkg/orderguard"
)

func testEnv(parent ...string) stackEnv {
	return stackEnv{
		parent: parent, exchanges: []string{"bybit", "okx"}, configPath: "/c.yaml", redisAddr: "127.0.0.1:1",
		databaseURL: "postgres://x@127.0.0.1:2/e2e", apiHost: "127.0.0.1", apiPort: 3, jwtSecret: "jwt", credentialKey: "key",
		notificationKey: "notify-key",
	}
}

func TestChildEnvHoldsOnlyWhatItIsGiven(t *testing.T) {
	parent := []string{
		"PATH=/usr/bin", "HOME=/h",
		"CI_BYBIT_API_KEY=leak", "CI_OKX_API_SECRET=leak", "BYBIT_API_KEY=leak", "DATABASE_URL=postgres://prod/x",
		"AUTH_JWT_SECRET=dev", "ORDER_GUARD_MODE=live", "GEMBO_ENV=prod", "REDIS_ADDR=prod:6379",
	}
	env := childEnv(testEnv(parent...), 9000, "")
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "leak") || strings.Contains(joined, "prod") || strings.Contains(joined, "=dev") {
		t.Errorf("the parent's environment reached a process:\n%s", joined)
	}
	for _, want := range []string{"GEMBO_ENV=ci", "EXCHANGES=bybit,okx", "DATABASE_URL=postgres://x@127.0.0.1:2/e2e",
		"AUTH_JWT_SECRET=jwt", "NOTIFICATIONS_ENCRYPTION_KEY_BASE64=notify-key", "PATH=/usr/bin", "PPROF_ADDR=127.0.0.1:9000", "SERVER_PORT=3"} {
		if !hasEntry(env, want) {
			t.Errorf("missing %s in\n%s", want, joined)
		}
	}
	// No guard setting unless a mode is asked for: only position-manager reads one.
	if strings.Contains(joined, "ORDER_GUARD") {
		t.Errorf("a guard setting without a mode:\n%s", joined)
	}
	if strings.Contains(joined, "CI_") {
		t.Error("a test account's key variable reached a process")
	}
}

func TestChildEnvTurnsEveryAutomaticPathOnWithAMode(t *testing.T) {
	env := childEnv(testEnv(), 1, orderguard.ModeDryRun)
	for _, want := range []string{"ORDER_GUARD_MODE=dry_run", "ORDER_GUARD_AUTO_CLOSE=true", "ORDER_GUARD_REBALANCE=true",
		"ORDER_GUARD_SPREAD_MONITOR=true", "ORDER_GUARD_RECONCILE=true", "ORDER_GUARD_ARMED_ENTRY=true",
		"ORDER_GUARD_EXIT_ORDER=true", "ORDER_GUARD_MARGIN_TOPUP=true",
		"ORDER_GUARD_MARGIN_CLOSE=true"} {
		if !hasEntry(env, want) {
			t.Errorf("missing %s", want)
		}
	}
}

// The execution log goes to the run's own directory, never where the service
// would put it by itself, so that the run reads what it caused and nothing else.
func TestChildEnvNamesTheRunsExecutionLog(t *testing.T) {
	e := testEnv("TRADER_EXECUTION_LOG_DIR=/var/log/gembo")
	e.executionLogDir = "/tmp/run/execution-log"
	env := childEnv(e, 1, "")
	if !hasEntry(env, "TRADER_EXECUTION_LOG_DIR=/tmp/run/execution-log") || hasEntry(env, "TRADER_EXECUTION_LOG_DIR=/var/log/gembo") {
		t.Errorf("environment:\n%s", strings.Join(env, "\n"))
	}
}

// position-manager opens nothing on WhiteBIT unless it is told to take cross
// margin there (issue #337), so a run that trades it says so.
func TestChildEnvTakesCrossMarginOnWhiteBITAlone(t *testing.T) {
	const want = "TRADER_CROSS_MARGIN_EXCHANGES=whitebit"
	e := testEnv("TRADER_CROSS_MARGIN_EXCHANGES=bybit")
	if env := childEnv(e, 1, ""); strings.Contains(strings.Join(env, "\n"), "TRADER_CROSS") {
		t.Errorf("a run without WhiteBIT takes cross margin:\n%s", env)
	}
	e.exchanges = []string{"bybit", "whitebit"}
	if env := childEnv(e, 1, ""); !hasEntry(env, want) {
		t.Errorf("missing %s", want)
	}
}

func hasEntry(env []string, want string) bool {
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}

func TestStartStackRefusesWhatIsMissingBeforeStartingAnything(t *testing.T) {
	if _, err := StartStack(t.Context(), StackConfig{BinDir: t.TempDir(), ConfigPath: "x", Exchanges: []string{"bybit"}}); err == nil {
		t.Error("a stack with no binaries started")
	}
	if _, err := StartStack(t.Context(), StackConfig{BinDir: t.TempDir(), ConfigPath: "x"}); err == nil {
		t.Error("a stack with no exchanges started")
	}

	// Every service is there and gembo is not.
	dir := t.TempDir()
	for _, b := range []string{binAPI, binMarket, binAccount, binWorker, binPositions} {
		if err := os.WriteFile(filepath.Join(dir, b), nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	_, err := StartStack(t.Context(), StackConfig{BinDir: dir, ConfigPath: "x", Exchanges: []string{"bybit"}})
	if err == nil || !strings.Contains(err.Error(), "binary gembo") {
		t.Errorf("a stack without gembo: got %v, want an error that names it", err)
	}
}
