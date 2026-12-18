//go:build e2e

package e2epublic

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
			{workerBinary, "./cmd/arbitrage-worker", ""},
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
			if !sc.appliesTo(rec.exchange) {
				continue
			}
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

// ---- several venues and the worker (issue #238) -------------------------------

// e2eOpportunitySpec is a run of the venues with a window that holds a few dozen
// changes of each required symbol's quotes, which the replay makes five times a
// second, and the check of how long each took to be served.
func e2eOpportunitySpec(exchanges []string) OpportunitySpec {
	s := DefaultOpportunitySpec(exchanges)
	s.Window = 7 * time.Second
	return s
}

func e2eOpportunityRun(t *testing.T, bins string, dirs map[string]string, spec OpportunitySpec, mods ...func(*StackConfig)) OpportunityReport {
	t.Helper()
	if _, err := exec.LookPath("redis-server"); err != nil {
		t.Fatalf("redis-server is required for the process-level e2e tests: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	stack := StackConfig{
		Mode:         ModeReplay,
		BinDir:       bins,
		ConfigPath:   "../../configs/config.yaml",
		FixturesDirs: dirs,
	}
	for _, mod := range mods {
		mod(&stack)
	}
	rep, err := RunOpportunities(ctx, OpportunityRunConfig{Spec: spec, Stack: stack, Commit: "test"})
	if err != nil {
		t.Fatalf("harness error: %v", err)
	}
	if testing.Verbose() || !rep.Passed() {
		rep.WriteSummary(os.Stderr)
	}
	return rep
}

// Every recording together, through the real collector, worker, Redis and API:
// a row for every pair of venues, each consistent with its own quotes.
func TestReplayOpportunitiesPass(t *testing.T) {
	ids, dirs := recordedVenues(t)

	rep := e2eOpportunityRun(t, e2eBinaries(t), dirs, e2eOpportunitySpec(ids))

	if !rep.Passed() {
		t.Fatalf("the committed recordings must make passing opportunities, got %v", rep.Violations)
	}
	if want := len(rep.Spec.expectedOpportunities()); rep.Rows < want {
		t.Errorf("%d rows read, want at least the %d that every pair of %v gives", rep.Rows, want, ids)
	}
	for _, ev := range rep.Evidence {
		if !ev.OK || ev.Served != ev.Expected {
			t.Errorf("%s %s: %d of %d pairs", ev.Symbol, ev.Kind, ev.Served, ev.Expected)
		}
	}
}

// A fixture cannot make a served row break exit > entry or the rebuild: a crossed
// or locked book is refused before a pair is built. What a doctored recording can
// do is take a venue's pairs away, and each of these does, for its own reason:
// the feed is old, a bid is zero, BTC is not listed, the funding interval is
// unknown. Each is a different venue, so that every venue's recording is shown to
// reach the stack as that venue's.
func TestReplayOpportunitiesFailDoctoredFixtures(t *testing.T) {
	bins := e2eBinaries(t) // build once, before the parallel subtests start
	ids, clean := recordedVenues(t)
	slices.Sort(ids)
	doctoring := []string{"stale-feed", "zero-bid", "missing-btc", "unknown-funding-interval"}

	for i, victim := range ids {
		name := doctoring[i%len(doctoring)]
		t.Run(victim+"/"+name, func(t *testing.T) {
			t.Parallel()
			dirs := map[string]string{}
			for id, dir := range clean {
				dirs[id] = copyFixtureDir(t, dir)
			}
			for _, sc := range scenarios {
				if sc.name == name {
					sc.doctor(t, dirs[victim])
				}
			}

			rep := e2eOpportunityRun(t, bins, dirs, e2eOpportunitySpec(ids))

			if rep.Passed() {
				t.Fatal("doctored fixtures must fail the opportunities run")
			}
			if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindOpportunityMissing}) {
				t.Fatalf("kinds = %v, want only %s: %v", got, KindOpportunityMissing, rep.Violations)
			}
			for _, v := range rep.Violations {
				if !strings.Contains(v.Detail, victim) {
					t.Errorf("%+v does not name %s, the venue that was doctored", v, victim)
				}
			}
			if rep.LogTail == "" {
				t.Error("a failing run must keep the process logs as evidence")
			}
		})
	}
}

// A worker that dies is a failing run with its log, never a pass: a worker that
// is not running serves nothing, which is what a missing pair would say, but the
// run must say why.
func TestReplayOpportunitiesWorkerCrashIsAFailure(t *testing.T) {
	real := e2eBinaries(t)
	bins := t.TempDir()
	for _, name := range []string{apiBinary, collectorBinary, collectorReplayBinary} {
		if err := os.Symlink(filepath.Join(real, name), filepath.Join(bins, name)); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\necho 'worker: cannot start' >&2\nexit 3\n"
	if err := os.WriteFile(filepath.Join(bins, workerBinary), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ids, dirs := recordedVenues(t)

	rep := e2eOpportunityRun(t, bins, dirs, e2eOpportunitySpec(ids))

	if rep.Passed() || !hasKind(rep.Violations, KindProcessExited) {
		t.Fatalf("want %s, got %v", KindProcessExited, rep.Violations)
	}
	if !strings.Contains(rep.LogTail+rep.Violations[0].Detail, workerBinary) {
		t.Errorf("the finding should name the worker: %v", rep.Violations)
	}
}

// A change of a quote reaches a served opportunity within the limit when the
// worker recomputes a symbol at once. One that is held to a recompute of each
// symbol every two seconds serves rows that are behind the collector by as much,
// and the run fails for that and nothing else (issue #249).
func TestReplayOpportunitiesFailASlowWorker(t *testing.T) {
	bins := e2eBinaries(t)
	ids, dirs := recordedVenues(t)
	rep := e2eOpportunityRun(t, bins, dirs, e2eOpportunitySpec(ids), func(c *StackConfig) {
		c.WorkerEnv = []string{"ARBITRAGE_MIN_SYMBOL_INTERVAL=2s"}
	})
	if rep.Passed() {
		t.Fatal("a worker that recomputes a symbol once in two seconds must fail the quote lag check")
	}
	if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindQuoteLag}) {
		t.Fatalf("kinds = %v, want only %s: %v", got, KindQuoteLag, rep.Violations)
	}
	if rep.QuoteLag.P95 < time.Second {
		t.Errorf("p95 = %s, want about two seconds", rep.QuoteLag.P95)
	}
}
