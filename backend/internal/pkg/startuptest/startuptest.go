// Package startuptest runs a command's real main as a process, so that tests
// can check what it refuses to start with. Only tests import it.
//
// A test using it hands its main to Main:
//
//	func TestMain(m *testing.M) { startuptest.Main(m, main) }
//
// Fails, Starts and Run then re-execute the test binary as that command, with
// only the environment given, in an empty directory: no config.yaml, no .env.
package startuptest

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/security"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// Values a complete configuration can use. They protect nothing.
const (
	JWTSecret     = "startup-test-jwt-secret-0123456789abcdef"
	CredentialKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=" // 32 bytes
	// NotificationKey is the key of webhooks, its own.
	NotificationKey = "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=" // 32 bytes
	// UnreachableDatabase answers nothing. A command that connects to it has
	// passed the checks that come before connecting.
	UnreachableDatabase = "postgres://gembo:not-the-dev-password@127.0.0.1:1/gembo?connect_timeout=2"
)

const (
	runMainEnv = "GEMBO_TEST_RUN_MAIN"
	// databaseEnv names a PostgreSQL server on which tests may create and drop
	// databases.
	databaseEnv = "GEMBO_TEST_DATABASE_URL"
	timeout     = time.Minute
)

// Main runs main when this process was started by Fails, Starts or Run, and the
// package's tests otherwise.
func Main(m *testing.M, main func()) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// With returns base changed by overrides. An empty value unsets the variable.
func With(base, overrides map[string]string) map[string]string {
	env := maps.Clone(base)
	for k, v := range overrides {
		if v == "" {
			delete(env, k)
			continue
		}
		env[k] = v
	}
	return env
}

// Fails runs the command and requires it to exit non-zero with every want in
// its output. It returns the output.
func Fails(t *testing.T, env map[string]string, want ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	out, err := command(t, ctx, env).CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("still running after %s:\n%s", timeout, out)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("want a non-zero exit, got %v:\n%s", err, out)
	}
	for _, w := range want {
		if !strings.Contains(string(out), w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	return string(out)
}

// Starts runs the command until it logs ready, then kills it. It fails if the
// command refuses to start or exits first.
func Starts(t *testing.T, env map[string]string, ready string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := command(t, ctx, env)
	r, w := io.Pipe()
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		_ = w.Close()
		close(done)
	}()
	defer func() {
		_ = cmd.Process.Kill()
		_ = r.Close() // lets Wait finish if the command is still writing
		<-done
	}()

	var out strings.Builder
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		line := lines.Text()
		out.WriteString(line + "\n")
		if strings.Contains(line, "refusing to start") {
			t.Fatalf("refused to start:\n%s", out.String())
		}
		if strings.Contains(line, ready) {
			return
		}
	}
	t.Fatalf("ended without logging %q:\n%s", ready, out.String())
}

// Running is a command that Run started.
type Running struct {
	cmd    *exec.Cmd
	done   chan struct{}
	err    error // how it exited, once done is closed
	output *output
}

// output collects what a command writes.
type output struct {
	mu   sync.Mutex
	text strings.Builder
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// Run starts the command and returns once it logs ready. It runs until Stop or
// Kill, or until the test ends.
func Run(t *testing.T, env map[string]string, ready string) *Running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &Running{cmd: command(t, ctx, env), done: make(chan struct{}), output: &output{}}
	r.cmd.Stdout, r.cmd.Stderr = r.output, r.output
	if err := r.cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	go func() {
		r.err = r.cmd.Wait()
		close(r.done)
	}()
	t.Cleanup(func() {
		cancel()
		<-r.done
	})
	deadline := time.After(timeout)
	for !strings.Contains(r.Output(), ready) {
		select {
		case <-r.done:
			t.Fatalf("ended without logging %q: %v\n%s", ready, r.err, r.Output())
		case <-deadline:
			t.Fatalf("did not log %q in %s:\n%s", ready, timeout, r.Output())
		case <-time.After(10 * time.Millisecond):
		}
	}
	return r
}

// Output is what the command has written so far.
func (r *Running) Output() string { return r.output.String() }

// Kill ends the command at once, as a crash would.
func (r *Running) Kill() {
	_ = r.cmd.Process.Kill()
	<-r.done
}

// Stop asks the command to stop, and requires that it does, cleanly.
func (r *Running) Stop(t *testing.T) {
	t.Helper()
	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal: %v", err)
	}
	select {
	case <-r.done:
	case <-time.After(timeout):
		t.Fatalf("still running %s after it was asked to stop:\n%s", timeout, r.Output())
	}
	if r.err != nil {
		t.Errorf("exited with %v:\n%s", r.err, r.Output())
	}
}

func command(t *testing.T, ctx context.Context, env map[string]string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{runMainEnv + "=1"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd
}

// Database creates an empty database for one test on the server at
// GEMBO_TEST_DATABASE_URL (a postgres:// URL), returns its URL and drops it
// afterwards. Without the variable the test is skipped.
func Database(t testing.TB) string {
	t.Helper()
	admin := os.Getenv(databaseEnv)
	if admin == "" {
		t.Skipf("%s is not set", databaseEnv)
	}
	u, err := url.Parse(admin)
	if err != nil || u.Scheme == "" {
		t.Fatalf("%s must be a postgres:// URL", databaseEnv)
	}

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect %s: %v", databaseEnv, err)
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatalf("random name: %v", err)
	}
	name := "gembo_test_" + hex.EncodeToString(suffix)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := conn.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop database: %v", err)
		}
		_ = conn.Close(ctx)
	})

	u.Path = "/" + name
	return u.String()
}

// SeedCredential migrates the database at databaseURL and saves one user with
// one exchange credential through the real store, encrypted with CredentialKey
// or as given. The venue is Gate, which has no private adapter, so no service
// connects anywhere with it.
func SeedCredential(t *testing.T, databaseURL string, encrypted bool) {
	t.Helper()
	ctx := context.Background()
	ps, err := pgstore.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer ps.Close()
	if err := ps.RunMigrations(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if encrypted {
		cipher, err := security.NewCredentialCipherFromBase64(CredentialKey)
		if err != nil {
			t.Fatalf("cipher: %v", err)
		}
		ps.WithCredentialCipher(cipher)
	}

	user := &domain.User{Email: "startup@example.test", PasswordHash: "unused"}
	if err := ps.CreateUser(ctx, user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	cred := &domain.ExchangeCredential{
		UserID: user.ID, ExchangeID: "gate", Title: "startup test",
		APIKey: "test-key", APISecret: "test-secret",
	}
	if err := ps.CreateExchangeCredential(ctx, cred); err != nil {
		t.Fatalf("create credential: %v", err)
	}
}
