package e2epublic

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The processes under test must never see an operator's credentials or
// connection settings, even if the shell that runs the e2e has them.
func TestChildEnvInheritsNoCredentials(t *testing.T) {
	parent := []string{
		"PATH=/usr/bin", "HOME=/home/op", "HTTPS_PROXY=http://proxy:3128",
		"BYBIT_API_KEY=real-key", "BYBIT_API_SECRET=real-secret", "OKX_API_PASSPHRASE=real-pass",
		"DATABASE_URL=postgres://prod/db", "CREDENTIALS_ENCRYPTION_KEY_BASE64=abc",
		"AUTH_JWT_SECRET=operator-secret", "REDIS_ADDR=prod-redis:6379", "REDIS_PASSWORD=pw",
		"EXCHANGES=okx,binance", "CONFIG_PATH=/etc/prod.yaml", "SERVER_PORT=1", "GEMBO_ENV=dev",
	}
	cfg := StackConfig{Exchange: "bybit", Policy: DefaultSpec("bybit").Policy()}

	env := ChildEnv(parent, cfg, "127.0.0.1:7000", "127.0.0.1", 7001, 7002, "ephemeral", "ephemeral-key", "ephemeral-notify-key", "/abs/config.yaml")

	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := got[k]; dup {
			t.Errorf("%s set twice", k)
		}
		got[k] = v
	}
	for _, leaked := range []string{"BYBIT_API_KEY", "BYBIT_API_SECRET", "OKX_API_PASSPHRASE", "DATABASE_URL",
		"REDIS_PASSWORD"} {
		if _, ok := got[leaked]; ok {
			t.Errorf("%s leaked into the child environment", leaked)
		}
	}
	want := map[string]string{
		"EXCHANGES": "bybit", "REDIS_ADDR": "127.0.0.1:7000", "SERVER_HOST": "127.0.0.1", "SERVER_PORT": "7001",
		"PPROF_ADDR": "127.0.0.1:7002", "AUTH_JWT_SECRET": "ephemeral", "CONFIG_PATH": "/abs/config.yaml",
		"GEMBO_ENV": "ci", "CREDENTIALS_ENCRYPTION_KEY_BASE64": "ephemeral-key",
		"NOTIFICATIONS_ENCRYPTION_KEY_BASE64": "ephemeral-notify-key",
		"PATH":                                "/usr/bin", "HOME": "/home/op", "HTTPS_PROXY": "http://proxy:3128",
		"QUOTE_MAX_TICKER_AGE": "10s", "QUOTE_MAX_FUNDING_AGE": "2m30s", "QUOTE_MAX_FUTURE_SKEW": "2s",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if _, ok := got["DATABASE_URL"]; ok {
		t.Error("no Postgres: DATABASE_URL must be unset")
	}
}

func TestRandomSecretsDiffer(t *testing.T) {
	a, err := randomHex(32)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := randomHex(32)
	if a == b || len(a) != 64 {
		t.Fatalf("secrets must be 32 random bytes, got %q and %q", a, b)
	}
}

func TestFreePortsAreUsable(t *testing.T) {
	a, err := freePort()
	if err != nil || a == 0 {
		t.Fatalf("freePort = %d, %v", a, err)
	}
}

// A port chosen for a process can be taken before the process binds it, which
// the cases of the doctored-fixture test, started sixty at once, now and then
// made happen. Only that is the harness's to retry: any other exit of a process
// is what the run exists to find.
func TestPortTakenIsOnlyAProcessThatCouldNotBind(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"the API's log", &ProcessExitError{Name: "api", Err: errors.New("exit status 1"),
			LogTail: `{"level":"ERROR","msg":"api server exited with error","error":"listen tcp 127.0.0.1:37755: bind: address already in use"}`}, true},
		{"Redis's own words", errors.New("e2e start stack: redis did not become ready: redis exited\n" +
			"Could not create server TCP listening socket 127.0.0.1:6000: bind: Address already in use"), true},
		{"a worker that cannot start", &ProcessExitError{Name: "arbitrage-worker", Err: errors.New("exit status 3"),
			LogTail: "worker: cannot start"}, false},
		{"an API that never answered", errors.New("e2e start stack: api did not become healthy: context deadline exceeded"), false},
		{"a missing binary", errors.New("e2e start stack: binary bin/api: no such file or directory"), false},
	} {
		if got := portTaken(tc.err); got != tc.want {
			t.Errorf("%s: portTaken = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAStackIsStartedAgainOnlyWhenAPortWasTaken(t *testing.T) {
	taken := &ProcessExitError{Name: "api", Err: errors.New("exit status 1"), LogTail: "bind: address already in use"}
	stopped := &ProcessExitError{Name: "api", Err: errors.New("exit status 2"), LogTail: "cannot connect to redis"}
	started := &Stack{}

	// script answers each call in turn and counts them.
	script := func(calls *int, answers ...error) func(context.Context, StackConfig) (*Stack, error) {
		return func(context.Context, StackConfig) (*Stack, error) {
			err := answers[min(*calls, len(answers)-1)]
			*calls++
			if err != nil {
				return nil, err
			}
			return started, nil
		}
	}

	for _, tc := range []struct {
		name      string
		answers   []error
		wantCalls int
		wantErr   error
	}{
		{"first time", []error{nil}, 1, nil},
		{"taken twice, then up", []error{taken, taken, nil}, 3, nil},
		{"taken every time, gives up", []error{taken}, startAttempts, taken},
		{"a finding is returned at once", []error{stopped, nil}, 1, stopped},
		{"a finding after a taken port", []error{taken, stopped, nil}, 2, stopped},
	} {
		calls := 0
		s, err := startWithRetries(context.Background(), StackConfig{}, script(&calls, tc.answers...))
		if calls != tc.wantCalls {
			t.Errorf("%s: started %d times, want %d", tc.name, calls, tc.wantCalls)
		}
		if err != tc.wantErr {
			t.Errorf("%s: error %v, want %v", tc.name, err, tc.wantErr)
		}
		if (err == nil) != (s == started) {
			t.Errorf("%s: stack %v with error %v", tc.name, s, err)
		}
	}

	// A run that was cancelled is not started again.
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	retry := func(context.Context, StackConfig) (*Stack, error) {
		calls++
		cancel()
		return nil, taken
	}
	if _, err := startWithRetries(ctx, StackConfig{}, retry); err != taken || calls != 1 {
		t.Errorf("a cancelled run: %d starts, error %v; want 1 and the first error", calls, err)
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	tb := &tailBuffer{max: 20}
	for i := 0; i < 10; i++ {
		_, _ = tb.Write([]byte("line-" + string(rune('0'+i)) + "\n"))
	}
	got := tb.String()
	if len(got) > 20 || !strings.HasSuffix(got, "line-9\n") {
		t.Fatalf("tail = %q", got)
	}
	if lines := tb.lastLines(1); lines != "line-9" {
		t.Fatalf("lastLines(1) = %q", lines)
	}
	long := &tailBuffer{max: 4096}
	_, _ = long.Write([]byte(strings.Repeat("x", 1000) + "\n"))
	if l := long.lastLines(5); len(l) > 410 {
		t.Fatalf("a long line must be cut, got %d bytes", len(l))
	}
}

func TestWaitFor(t *testing.T) {
	ctx := context.Background()

	calls := 0
	if err := waitFor(ctx, time.Second, func() error {
		calls++
		if calls < 3 {
			return errors.New("not yet")
		}
		return nil
	}); err != nil || calls != 3 {
		t.Fatalf("calls=%d err=%v, want success on the third try", calls, err)
	}

	fatal := errors.New("process died")
	start := time.Now()
	err := waitFor(ctx, 10*time.Second, func() error { return &stopWaiting{fatal} })
	if !errors.Is(err, fatal) || time.Since(start) > time.Second {
		t.Fatalf("stopWaiting must end the wait at once with its cause, got %v after %s", err, time.Since(start))
	}

	if err := waitFor(ctx, 150*time.Millisecond, func() error { return errors.New("never") }); err == nil ||
		!strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want a timeout, got %v", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := waitFor(cctx, 10*time.Second, func() error { return errors.New("never") }); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestProcessLifecycle(t *testing.T) {
	t.Run("exit is observed with its output", func(t *testing.T) {
		p, err := startProc("fake", "/bin/sh", []string{"-c", "echo boom >&2; exit 3"}, nil, t.TempDir())
		if err != nil {
			t.Skipf("no /bin/sh: %v", err)
		}
		<-p.done
		if err := p.exited(); err == nil || !strings.Contains(err.Error(), "exit status 3") {
			t.Fatalf("exited = %v, want exit status 3", err)
		}
		if !strings.Contains(p.tail.String(), "boom") {
			t.Fatalf("output not captured: %q", p.tail.String())
		}
	})

	t.Run("stop terminates the whole process group", func(t *testing.T) {
		// The shell spawns a grandchild; stopping must not leave it behind.
		p, err := startProc("fake", "/bin/sh", []string{"-c", "sleep 60 & wait"}, nil, t.TempDir())
		if err != nil {
			t.Skipf("no /bin/sh: %v", err)
		}
		if p.exited() != nil {
			t.Fatal("process should be running")
		}
		start := time.Now()
		p.stop(5 * time.Second)
		if time.Since(start) > 4*time.Second {
			t.Fatalf("stop took %s; the group was not signalled", time.Since(start))
		}
		if p.exited() == nil {
			t.Fatal("process should have exited")
		}
		p.stop(time.Second) // idempotent
	})

	t.Run("a missing executable fails to start", func(t *testing.T) {
		if _, err := startProc("fake", "/nonexistent/binary", nil, nil, t.TempDir()); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestStartStackRejectsUnusableConfig(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		cfg  StackConfig
		want string
	}{
		{"unknown mode", StackConfig{Mode: "dryrun"}, "unknown mode"},
		{"binaries not built", StackConfig{Mode: ModeLive, BinDir: t.TempDir(), ConfigPath: "x"}, "make e2e-public-build"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := StartStack(ctx, tt.cfg)
			if err == nil {
				s.Stop()
				t.Fatal("want error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

// A run of several exchanges starts the processes on all of them, and a run of
// one is as it was.
func TestChildEnvNamesEveryExchange(t *testing.T) {
	policy := DefaultSpec("bybit").Policy()
	tests := []struct {
		name string
		cfg  StackConfig
		want string
	}{
		{"one", StackConfig{Exchange: "bybit", Policy: policy}, "bybit"},
		{"several, in the order given", StackConfig{Exchanges: []string{"okx", "bybit", "gate"}, Policy: policy}, "okx,bybit,gate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := ChildEnv(nil, tt.cfg, "127.0.0.1:7000", "127.0.0.1", 7001, 7002, "s", "k", "n", "/c.yaml")
			var got string
			for _, kv := range env {
				if v, ok := strings.CutPrefix(kv, "EXCHANGES="); ok {
					got = v
				}
			}
			if got != tt.want {
				t.Errorf("EXCHANGES = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReplayEnvPointsEachExchangeAtItsRecording(t *testing.T) {
	root := t.TempDir()
	dirs := map[string]string{}
	for _, id := range []string{"bybit", "okx"} {
		dirs[id] = filepath.Join(root, id)
		if err := os.Mkdir(dirs[id], 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("one recording for the one exchange", func(t *testing.T) {
		env, err := replayEnv(StackConfig{Exchange: "bybit", FixturesDir: dirs["bybit"]})
		if err != nil || len(env) != 1 || env[0] != "GEMBO_E2E_REPLAY_DIR="+dirs["bybit"] {
			t.Fatalf("env = %v, %v", env, err)
		}
	})

	t.Run("one for each of several", func(t *testing.T) {
		env, err := replayEnv(StackConfig{Exchanges: []string{"okx", "bybit"}, FixturesDirs: dirs})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"GEMBO_E2E_REPLAY_DIR_OKX=" + dirs["okx"], "GEMBO_E2E_REPLAY_DIR_BYBIT=" + dirs["bybit"]}
		if strings.Join(env, "\n") != strings.Join(want, "\n") {
			t.Fatalf("env = %v, want %v", env, want)
		}
	})

	t.Run("a relative directory is made absolute", func(t *testing.T) {
		t.Chdir(root)
		env, err := replayEnv(StackConfig{Exchanges: []string{"bybit", "okx"}, FixturesDirs: map[string]string{"bybit": "bybit", "okx": "okx"}})
		if err != nil || !strings.HasSuffix(env[0], dirs["bybit"]) || !strings.HasPrefix(env[0], "GEMBO_E2E_REPLAY_DIR_BYBIT=/") {
			t.Fatalf("env = %v, %v", env, err)
		}
	})

	for name, cfg := range map[string]StackConfig{
		"an exchange without a recording": {Exchanges: []string{"bybit", "gate"}, FixturesDirs: dirs},
		"a recording that is not there":   {Exchanges: []string{"bybit", "okx"}, FixturesDirs: map[string]string{"bybit": dirs["bybit"], "okx": filepath.Join(root, "nowhere")}},
		"a single recording that is not":  {Exchange: "bybit", FixturesDir: filepath.Join(root, "nowhere")},
	} {
		t.Run(name, func(t *testing.T) {
			if env, err := replayEnv(cfg); err == nil {
				t.Fatalf("want an error, got %v", env)
			}
		})
	}
}

func TestStartStackRejectsAnUnusableRunOfSeveral(t *testing.T) {
	ctx := context.Background()
	bins := t.TempDir()
	for _, name := range []string{apiBinary, collectorBinary, collectorReplayBinary} {
		if err := os.WriteFile(filepath.Join(bins, name), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		cfg  StackConfig
		want string
	}{
		{"both a single exchange and several", StackConfig{Mode: ModeReplay, Exchange: "bybit", Exchanges: []string{"bybit", "okx"}}, "not both"},
		{"the worker is not built", StackConfig{Mode: ModeReplay, Exchanges: []string{"bybit", "okx"}, BinDir: bins, Worker: true}, "arbitrage-worker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := StartStack(ctx, tt.cfg)
			if err == nil {
				s.Stop()
				t.Fatal("want error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}
