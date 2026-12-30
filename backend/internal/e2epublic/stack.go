package e2epublic

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
)

// Modes of a run.
const (
	ModeLive   = "live"   // the real exchange network
	ModeReplay = "replay" // recorded fixtures behind the real collector, store and API
)

// Binary names inside StackConfig.BinDir.
const (
	apiBinary             = "api"
	collectorBinary       = "market-data-collector"
	collectorReplayBinary = "market-data-collector-replay" // built with -tags e2ereplay
	workerBinary          = "arbitrage-worker"
)

// passthroughEnv is the only part of the operator's environment the processes
// under test inherit: enough to find tools, certificates and an HTTP proxy. It
// deliberately excludes everything gembo reads (exchange keys, DATABASE_URL,
// AUTH_JWT_SECRET, REDIS_*, CREDENTIALS_ENCRYPTION_KEY_BASE64, ...), so no
// credential can reach the e2e even if the operator's shell has them.
var passthroughEnv = []string{
	"PATH", "HOME", "TMPDIR", "TZ", "LANG", "LC_ALL",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

// StackConfig says what to start.
type StackConfig struct {
	// Exchange is the one exchange of a run of a venue. A run of several, which
	// is what an opportunity needs (issue #238), names them in Exchanges
	// instead; naming both is an error.
	Exchange  string
	Exchanges []string
	Mode      string // ModeLive or ModeReplay
	// BinDir holds the built binaries: api, market-data-collector and, for
	// replay, market-data-collector-replay, and arbitrage-worker when Worker is
	// set.
	BinDir string
	// ConfigPath is the gembo config.yaml the processes load (absolute or
	// relative to the caller's working directory).
	ConfigPath string
	// FixturesDir is the replay fixture directory of a run of one exchange
	// (replay mode only). A run of several gives each its own in FixturesDirs,
	// by exchange id, which must then name every one of Exchanges.
	FixturesDir  string
	FixturesDirs map[string]string
	// NoAPI leaves the API process out: the caller serves the API itself, in its
	// own process, from the Redis of the stack (the browser harness does, with a
	// user store of its own so that an operator can sign in, issue #273). The
	// stack then has no APIURL or Token, and does not wait for a health answer.
	NoAPI bool
	// Worker starts arbitrage-worker beside the collector and the API. A stack
	// of one exchange has no pair for it to find, so only a run of several has
	// a use for it.
	Worker bool
	// Drift names the symbols whose quote the replay collector moves on every
	// emission (replay mode only), so that a change of a quote can be followed to
	// the opportunity that carries it (issue #249). Nothing else is moved.
	Drift []string
	// WorkerEnv is added to the worker's environment, for a test that holds it to
	// a setting the product does not default to.
	WorkerEnv []string
	// RedisServer is the redis-server executable (default "redis-server").
	RedisServer string
	// Policy is passed to the API so its flags use the spec's thresholds.
	Policy domain.QualityPolicy
	// ParentEnv is the environment filtered for the children (default os.Environ()).
	ParentEnv []string
	// StartTimeout bounds how long the API may take to answer its health route.
	StartTimeout time.Duration
}

// ProcessExitError reports that a process under test exited. For the
// collector and the API that is a finding about the product, not about the
// harness.
type ProcessExitError struct {
	Name    string
	Err     error
	LogTail string
}

func (e *ProcessExitError) Error() string {
	return fmt.Sprintf("%s exited: %v", e.Name, e.Err)
}

// Stack is a running Redis + market-data-collector + api, and arbitrage-worker
// when it was asked for.
type Stack struct {
	APIURL string
	Token  string
	Redis  *goredis.Client

	dir   string
	procs []*proc
}

// exchangeIDs returns the exchanges the stack serves, in the order given.
func (c StackConfig) exchangeIDs() []string {
	if len(c.Exchanges) > 0 {
		return c.Exchanges
	}
	return []string{c.Exchange}
}

// filterEnv returns the passthrough variables present in parent.
func filterEnv(parent []string) []string {
	have := map[string]string{}
	for _, kv := range parent {
		if k, v, ok := strings.Cut(kv, "="); ok {
			have[k] = v
		}
	}
	var env []string
	for _, k := range passthroughEnv {
		if v, ok := have[k]; ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// ChildEnv builds the environment of the collector and API from scratch: the
// passthrough variables of parent plus the explicit settings below. Nothing
// else is inherited. GEMBO_ENV=ci holds the processes to the same startup
// checks as production, so a run also shows that they start when configured.
func ChildEnv(parent []string, cfg StackConfig, redisAddr, apiHost string, apiPort, pprofPort int, jwtSecret, credentialKey, notificationKey, configPath string) []string {
	return append(filterEnv(parent),
		"GEMBO_ENV=ci",
		"EXCHANGES="+strings.Join(cfg.exchangeIDs(), ","),
		"CONFIG_PATH="+configPath,
		"REDIS_ADDR="+redisAddr,
		"SERVER_HOST="+apiHost,
		"SERVER_PORT="+strconv.Itoa(apiPort),
		"PPROF_ADDR="+net.JoinHostPort(apiHost, strconv.Itoa(pprofPort)),
		"AUTH_JWT_SECRET="+jwtSecret,
		"CREDENTIALS_ENCRYPTION_KEY_BASE64="+credentialKey,
		"NOTIFICATIONS_ENCRYPTION_KEY_BASE64="+notificationKey,
		"LOG_LEVEL=info",
		"LOG_FORMAT=json",
		"QUOTE_MAX_TICKER_AGE="+cfg.Policy.MaxTickerAge.String(),
		"QUOTE_MAX_FUNDING_AGE="+cfg.Policy.MaxFundingAge.String(),
		"QUOTE_MAX_FUTURE_SKEW="+cfg.Policy.MaxFutureSkew.String(),
	)
}

// replayEnv returns the settings that point the replay collector at its
// recordings, with every path made absolute because the processes run in
// another working directory: one directory for every exchange, or one for each.
func replayEnv(cfg StackConfig) ([]string, error) {
	if len(cfg.FixturesDirs) == 0 {
		fixtures, err := filepath.Abs(cfg.FixturesDir)
		if err != nil {
			return nil, fmt.Errorf("e2e start stack: fixtures path: %w", err)
		}
		if _, err := os.Stat(fixtures); err != nil {
			return nil, fmt.Errorf("e2e start stack: fixtures: %w", err)
		}
		return []string{replay.DirEnv + "=" + fixtures}, nil
	}
	var env []string
	for _, id := range cfg.exchangeIDs() {
		dir, ok := cfg.FixturesDirs[id]
		if !ok {
			return nil, fmt.Errorf("e2e start stack: no fixture directory for %s", id)
		}
		fixtures, err := filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("e2e start stack: fixtures path of %s: %w", id, err)
		}
		if _, err := os.Stat(fixtures); err != nil {
			return nil, fmt.Errorf("e2e start stack: fixtures of %s: %w", id, err)
		}
		env = append(env, replay.DirEnvFor(id)+"="+fixtures)
	}
	return env, nil
}

// startAttempts is how many times StartStack starts a stack whose process could
// not bind the port it was given.
const startAttempts = 3

// StartStack starts Redis, the collector, the API and, when asked, the worker
// on loopback ports, with an ephemeral random JWT secret and encryption keys,
// and waits until the API answers. The caller must Stop it.
//
// A port is chosen before the process that is to listen on it starts, and in
// between another stack of the same run (the doctored-fixture cases start sixty
// at once) or a connection of any process can take it. A stack whose process
// found its port taken is started again, on new ports; any other failure is a
// finding and is returned as it is.
func StartStack(ctx context.Context, cfg StackConfig) (*Stack, error) {
	return startWithRetries(ctx, cfg, startStackOnce)
}

func startWithRetries(ctx context.Context, cfg StackConfig, start func(context.Context, StackConfig) (*Stack, error)) (*Stack, error) {
	for attempt := 1; ; attempt++ {
		s, err := start(ctx, cfg)
		if err == nil || attempt >= startAttempts || ctx.Err() != nil || !portTaken(err) {
			return s, err
		}
	}
}

// portTaken says whether a stack failed to start because a process could not
// bind its port: the error, or the log of the process that exited, says so.
func portTaken(err error) bool {
	text := err.Error()
	var exit *ProcessExitError
	if errors.As(err, &exit) {
		text += "\n" + exit.LogTail
	}
	return strings.Contains(strings.ToLower(text), "address already in use")
}

func startStackOnce(ctx context.Context, cfg StackConfig) (*Stack, error) {
	if cfg.Mode != ModeLive && cfg.Mode != ModeReplay {
		return nil, fmt.Errorf("e2e start stack: unknown mode %q", cfg.Mode)
	}
	if cfg.Exchange != "" && len(cfg.Exchanges) > 0 {
		return nil, errors.New("e2e start stack: name Exchange or Exchanges, not both")
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 60 * time.Second
	}
	if cfg.RedisServer == "" {
		cfg.RedisServer = "redis-server"
	}
	if cfg.ParentEnv == nil {
		cfg.ParentEnv = os.Environ()
	}

	// Absolute, because the processes run in a different working directory.
	binDir, err := filepath.Abs(cfg.BinDir)
	if err != nil {
		return nil, fmt.Errorf("e2e start stack: bin dir: %w", err)
	}
	collector := collectorBinary
	if cfg.Mode == ModeReplay {
		collector = collectorReplayBinary
	}
	collectorPath, apiPath := filepath.Join(binDir, collector), filepath.Join(binDir, apiBinary)
	workerPath := filepath.Join(binDir, workerBinary)
	binaries := []string{collectorPath}
	if !cfg.NoAPI {
		binaries = append(binaries, apiPath)
	}
	if cfg.Worker {
		binaries = append(binaries, workerPath)
	}
	for _, p := range binaries {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("e2e start stack: binary %s: %w (build it with `make e2e-public-build`)", p, err)
		}
	}
	redisPath, err := exec.LookPath(cfg.RedisServer)
	if err != nil {
		return nil, fmt.Errorf("e2e start stack: redis-server not found (%w); install Redis 7+ or pass -redis-server", err)
	}
	if redisPath, err = filepath.Abs(redisPath); err != nil {
		return nil, fmt.Errorf("e2e start stack: redis-server path: %w", err)
	}
	configPath, err := filepath.Abs(cfg.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("e2e start stack: config path: %w", err)
	}
	if _, err := os.Stat(configPath); err != nil {
		return nil, fmt.Errorf("e2e start stack: config: %w", err)
	}
	var replaySettings []string
	if cfg.Mode == ModeReplay {
		if replaySettings, err = replayEnv(cfg); err != nil {
			return nil, err
		}
	}

	// An empty working directory: the binaries call godotenv.Load(), which
	// would otherwise pick up a developer's .env (and its credentials).
	dir, err := os.MkdirTemp("", "e2e-public-*")
	if err != nil {
		return nil, fmt.Errorf("e2e start stack: temp dir: %w", err)
	}
	s := &Stack{dir: dir}
	fail := func(err error) (*Stack, error) {
		s.Stop()
		return nil, err
	}

	ports := make([]int, 3)
	for i := range ports {
		if ports[i], err = freePort(); err != nil {
			return fail(err)
		}
	}
	redisPort, apiPort, pprofPort := ports[0], ports[1], ports[2]
	redisAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(redisPort))

	secret, err := randomHex(32)
	if err != nil {
		return fail(err)
	}
	credentialKey, err := randomBase64(32)
	if err != nil {
		return fail(err)
	}
	// The API starts only with a key for webhooks of its own (issue #358).
	notificationKey, err := randomBase64(32)
	if err != nil {
		return fail(err)
	}

	redisProc, err := startProc("redis", redisPath, []string{
		"--port", strconv.Itoa(redisPort), "--bind", "127.0.0.1",
		"--save", "", "--appendonly", "no", "--dir", dir, "--loglevel", "warning",
	}, filterEnv(cfg.ParentEnv), dir)
	if err != nil {
		return fail(err)
	}
	s.add(redisProc)

	s.Redis = goredis.NewClient(&goredis.Options{Addr: redisAddr})
	if err := waitFor(ctx, 15*time.Second, func() error {
		if err := redisProc.exited(); err != nil {
			return &stopWaiting{err}
		}
		return s.Redis.Ping(ctx).Err()
	}); err != nil {
		return fail(fmt.Errorf("e2e start stack: redis did not become ready: %w\n%s", err, redisProc.tail.String()))
	}

	env := ChildEnv(cfg.ParentEnv, cfg, redisAddr, "127.0.0.1", apiPort, pprofPort, secret, credentialKey, notificationKey, configPath)
	collectorEnv := env
	if cfg.Mode == ModeReplay {
		collectorEnv = append(append([]string(nil), env...), replaySettings...)
		if len(cfg.Drift) > 0 {
			collectorEnv = append(collectorEnv, replay.DriftEnv+"="+strings.Join(cfg.Drift, ","))
		}
	}
	collectorProc, err := startProc("market-data-collector", collectorPath, nil, collectorEnv, dir)
	if err != nil {
		return fail(err)
	}
	s.add(collectorProc)
	if !cfg.NoAPI {
		apiProc, err := startProc("api", apiPath, nil, env, dir)
		if err != nil {
			return fail(err)
		}
		s.add(apiProc)
	}
	if cfg.Worker {
		workerEnv := append(append([]string(nil), env...), cfg.WorkerEnv...)
		workerProc, err := startProc(workerBinary, workerPath, nil, workerEnv, dir)
		if err != nil {
			return fail(err)
		}
		s.add(workerProc)
	}

	if cfg.NoAPI {
		return s, nil
	}
	s.APIURL = "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(apiPort))
	if s.Token, err = MintToken(secret, 2*time.Hour, time.Now()); err != nil {
		return fail(err)
	}
	client := NewAPIClient(s.APIURL, s.Token)
	if err := waitFor(ctx, cfg.StartTimeout, func() error {
		if err := s.Alive(); err != nil {
			return &stopWaiting{err}
		}
		return client.Health(ctx)
	}); err != nil {
		var exit *ProcessExitError
		if errors.As(err, &exit) {
			s.Stop()
			return nil, exit
		}
		return fail(fmt.Errorf("e2e start stack: api did not become healthy: %w\n%s", err, s.LogTail(20)))
	}
	return s, nil
}

func (s *Stack) add(p *proc) { s.procs = append(s.procs, p) }

// Reader returns the store the collector writes to, for the readback.
func (s *Stack) Reader() Reader { return redistore.New(s.Redis) }

// HistoryStore returns the store of the funding history the collector keeps.
func (s *Stack) HistoryStore() StoredReader { return redistore.New(s.Redis) }

// Alive returns an error naming the first process that has exited.
func (s *Stack) Alive() error {
	for _, p := range s.procs {
		if err := p.exited(); err != nil {
			return &ProcessExitError{Name: p.name, Err: err, LogTail: p.tail.lastLines(25)}
		}
	}
	return nil
}

// LogTail returns the last n log lines of the collector, the API and the worker,
// labelled.
func (s *Stack) LogTail(n int) string {
	var b strings.Builder
	for _, p := range s.procs {
		if p.name == "redis" {
			continue
		}
		fmt.Fprintf(&b, "--- %s (last %d lines) ---\n%s\n", p.name, n, p.tail.lastLines(n))
	}
	return b.String()
}

// Stop shuts everything down: the collector and API first, then Redis, then
// the temp directory. It is safe to call more than once.
func (s *Stack) Stop() {
	for i := len(s.procs) - 1; i >= 0; i-- {
		s.procs[i].stop(8 * time.Second)
	}
	s.procs = nil
	if s.Redis != nil {
		_ = s.Redis.Close()
		s.Redis = nil
	}
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
		s.dir = ""
	}
}

func randomHex(n int) (string, error) {
	b, err := randomBytes(n)
	return hex.EncodeToString(b), err
}

func randomBase64(n int) (string, error) {
	b, err := randomBytes(n)
	return base64.StdEncoding.EncodeToString(b), err
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("e2e random secret: %w", err)
	}
	return b, nil
}

// freePort asks the kernel for an unused loopback port. There is a small
// window before the process binds it; StartStack starts again when that costs
// a process its port.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("e2e free port: %w", err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// stopWaiting makes waitFor give up at once instead of retrying.
type stopWaiting struct{ err error }

func (e *stopWaiting) Error() string { return e.err.Error() }
func (e *stopWaiting) Unwrap() error { return e.err }

// waitFor retries fn every 100 ms until it succeeds, returns a *stopWaiting,
// the context ends or the timeout elapses.
func waitFor(ctx context.Context, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		last = fn()
		if last == nil {
			return nil
		}
		var stop *stopWaiting
		if errors.As(last, &stop) {
			return stop.err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s: %w", timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ---- processes ---------------------------------------------------------------

type proc struct {
	name string
	cmd  *exec.Cmd
	done chan struct{}
	err  error // set before done is closed
	tail *tailBuffer
}

func startProc(name, bin string, args, env []string, dir string) (*proc, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Dir = dir
	tail := &tailBuffer{max: 64 << 10}
	cmd.Stdout, cmd.Stderr = tail, tail
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("e2e start %s: %w", name, err)
	}
	p := &proc{name: name, cmd: cmd, done: make(chan struct{}), tail: tail}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// exited returns a non-nil error once the process has exited.
func (p *proc) exited() error {
	select {
	case <-p.done:
		if p.err == nil {
			return errors.New("exited with status 0")
		}
		return p.err
	default:
		return nil
	}
}

// stop asks the process group to terminate and kills it after grace.
func (p *proc) stop(grace time.Duration) {
	select {
	case <-p.done:
		return
	default:
	}
	signalGroup(p.cmd.Process.Pid, false)
	select {
	case <-p.done:
	case <-time.After(grace):
		signalGroup(p.cmd.Process.Pid, true)
		<-p.done
	}
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// lastLines returns the last n lines, each cut to 400 bytes so a single huge
// log line cannot flood the evidence.
func (t *tailBuffer) lastLines(n int) string {
	lines := strings.Split(strings.TrimRight(t.String(), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		if len(l) > 400 {
			lines[i] = l[:400] + "…"
		}
	}
	return strings.Join(lines, "\n")
}
