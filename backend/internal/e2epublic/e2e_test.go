//go:build e2e

package e2epublic

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Process-level tests for the replay e2e (issue #7). They start the real
// redis-server, the replay collector and the API binaries, so they need
// redis-server in PATH and are kept out of `go test ./...` by the e2e build
// tag. Run them with `make test-e2e`.
//
// Binaries are built once into a temp dir unless E2E_BIN_DIR points at a
// directory already holding them (CI reuses the ones `make e2e-public-build`
// made).

var (
	buildOnce sync.Once
	binDir    string
	buildErr  error
)

func e2eBinaries(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		if dir := os.Getenv("E2E_BIN_DIR"); dir != "" {
			binDir = dir
			return
		}
		binDir, buildErr = os.MkdirTemp("", "e2e-public-bins-*")
		if buildErr != nil {
			return
		}
		for _, b := range []struct {
			out, pkg string
			tags     string
		}{
			{apiBinary, "./cmd/api", ""},
			{collectorBinary, "./cmd/market-data-collector", ""},
			{collectorReplayBinary, "./cmd/market-data-collector", "e2ereplay"},
		} {
			args := []string{"build", "-o", filepath.Join(binDir, b.out)}
			if b.tags != "" {
				args = append(args, "-tags", b.tags)
			}
			cmd := exec.Command("go", append(args, b.pkg)...)
			cmd.Dir = "../.." // backend/
			if out, err := cmd.CombinedOutput(); err != nil {
				buildErr = &buildFailure{b.pkg, string(out), err}
				return
			}
		}
	})
	if buildErr != nil {
		t.Fatalf("build binaries: %v", buildErr)
	}
	return binDir
}

type buildFailure struct {
	pkg, out string
	err      error
}

func (e *buildFailure) Error() string { return e.pkg + ": " + e.err.Error() + "\n" + e.out }

func e2eSpec(exchange string) Spec {
	s := DefaultSpec(exchange)
	s.Window = 4 * time.Second
	return s
}

func e2eRun(t *testing.T, fixtures string, spec Spec) Report {
	t.Helper()
	if _, err := exec.LookPath("redis-server"); err != nil {
		t.Fatalf("redis-server is required for the process-level e2e tests: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rep, err := Run(ctx, RunConfig{
		Spec: spec,
		Stack: StackConfig{
			Mode:        ModeReplay,
			BinDir:      e2eBinaries(t),
			ConfigPath:  "../../configs/config.yaml",
			FixturesDir: fixtures,
		},
		Commit: "test",
	})
	if err != nil {
		t.Fatalf("harness error: %v", err)
	}
	if testing.Verbose() || !rep.Passed() {
		rep.WriteSummary(os.Stderr)
	}
	return rep
}

func TestReplayE2EPasses(t *testing.T) {
	e2eBinaries(t) // build once, before the parallel subtests start
	for _, rec := range allRecordings(t) {
		t.Run(rec.name, func(t *testing.T) {
			t.Parallel()
			rep := e2eRun(t, copyFixtureDir(t, rec.dir), e2eSpec(rec.exchange))
			if !rep.Passed() {
				t.Fatalf("the committed recording must pass the replay e2e, got %v", rep.Violations)
			}
			if len(rep.History) == 0 {
				t.Error("no funding history was checked")
			}
			for _, rb := range rep.Readback {
				if !rb.Equal {
					t.Errorf("readback %s %s differs: %v", rb.Kind, rb.Symbol, rb.Diff)
				}
			}
		})
	}
}

// The acceptance criterion of issue #7, for every venue with a recording
// (issue #27): doctored fixtures (stale feed, zero bid, missing BTC, ...) make
// the replay e2e fail, for the reason doctored.
func TestReplayE2EFailsDoctoredFixtures(t *testing.T) {
	e2eBinaries(t) // build once, before the parallel subtests start
	for _, rec := range allRecordings(t) {
		for _, sc := range scenarios {
			t.Run(rec.name+"/"+sc.name, func(t *testing.T) {
				t.Parallel()
				dir := copyFixtureDir(t, rec.dir)
				sc.doctor(t, dir)

				rep := e2eRun(t, dir, e2eSpec(rec.exchange))

				if rep.Passed() {
					t.Fatal("doctored fixtures must fail the replay e2e")
				}
				if !hasKind(rep.Violations, sc.wantKind) {
					t.Fatalf("want a %q violation, got %v", sc.wantKind, kinds(rep.Violations))
				}
				if rep.LogTail == "" {
					t.Error("a failing run must keep the process logs as evidence")
				}
			})
		}
	}
}

// A collector that cannot start is a failing run with its log, not a harness
// error and never a pass: here the fixture directory is empty, so the replay
// build refuses to fall back to live data and the collector exits.
func TestReplayE2ECollectorCrashIsAFailure(t *testing.T) {
	spec := e2eSpec("bybit")
	rep := e2eRun(t, t.TempDir(), spec)

	if rep.Passed() || !hasKind(rep.Violations, KindProcessExited) {
		t.Fatalf("want %s, got %v", KindProcessExited, kinds(rep.Violations))
	}
}
