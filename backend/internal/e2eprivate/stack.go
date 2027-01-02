package e2eprivate

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	goredis "github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/execlog"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/procrun"
	pgstore "github.com/zeroclap/gembo/internal/store/postgres"
)

// Binaries of the stack, in BinDir.
const (
	binAPI = "api"
	// binAdmin is the admin API, which the run halts and resumes through
	// (issue #398). A stack starts it only where asked (StackConfig.AdminAPI).
	binAdmin     = "admin-api"
	binMarket    = "market-data-collector"
	binAccount   = "account-data-collector"
	binWorker    = "arbitrage-worker"
	binPositions = "position-manager"
	// binGembo is the operator CLI, and binGemboAdmin staff's, both built from
	// ../cli. They are not services: the run drives them. The second is needed
	// where the admin API is started.
	binGembo      = "gembo"
	binGemboAdmin = "gembo-admin"
)

var stackBinaries = []string{binAPI, binMarket, binAccount, binWorker, binPositions, binGembo}

// passthroughEnv is the only part of the operator's environment the processes
// under test inherit: enough to find tools, certificates and an HTTP proxy. It
// excludes everything Gembo reads, so that nothing reaches the stack by accident:
// the test accounts' keys least of all, which go in through the API as an
// operator's would, and are encrypted in the database.
var passthroughEnv = []string{
	"PATH", "HOME", "TMPDIR", "TZ", "LANG", "LC_ALL",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	"http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

// StackConfig says what to start.
type StackConfig struct {
	// BinDir holds the five service binaries and gembo, and admin-api and
	// gembo-admin when the admin API is started.
	BinDir string
	// AdminAPI also starts the admin API, which halting goes through.
	AdminAPI bool
	// ConfigPath is the config.yaml the processes load; its ci caps are the ones
	// the run is held to.
	ConfigPath string
	// Exchanges are the venues the collectors watch.
	Exchanges []string
	// RedisServer is the redis-server executable (default "redis-server").
	RedisServer string
	// PostgresURL is a server the run may create and drop a database on. Empty
	// starts a server of its own, with initdb and postgres found in PostgresBin,
	// or on PATH.
	PostgresURL string
	PostgresBin string
	// ParentEnv is what the children's environment is filtered from (default
	// os.Environ()).
	ParentEnv    []string
	StartTimeout time.Duration
}

// Stack is the running system under test: Redis, Postgres, both collectors, the
// API, the worker and position-manager, and the admin API where asked for.
type Stack struct {
	APIURL string
	// AdminURL is the admin API's, empty when it was not started.
	AdminURL string
	// Email and Password sign in as the operator that was created for the run.
	Email, Password string

	cfg    StackConfig
	dir    string
	redis  *goredis.Client
	procs  []*procrun.Proc
	named  map[string]*procrun.Proc
	dbURL  string
	dbDrop func()
	env    stackEnv
	bin    string
}

// stackEnv is what the children's environments are made of.
type stackEnv struct {
	parent      []string
	exchanges   []string
	configPath  string
	redisAddr   string
	databaseURL string
	apiHost     string
	apiPort     int
	adminPort   int
	jwtSecret   string
	// adminSecret signs the admin API's tokens, and no other process has it.
	adminSecret   string
	credentialKey string
	// notificationKey is the key of webhooks, which the API starts only with
	// (issue #358).
	notificationKey string
	// executionLogDir is where position-manager keeps the execution log
	// (issue #362), which the run reads back.
	executionLogDir string
}

// childEnv builds a process's environment from scratch: the passthrough variables
// of the parent plus the settings below. GEMBO_ENV=ci holds the processes to the
// same startup checks as production. pprofPort gives each process its own port.
// mode, when set, is position-manager's order guard mode, with every automatic
// path on (owner decision 8: they are on for the test accounts).
func childEnv(e stackEnv, pprofPort int, mode orderguard.Mode) []string {
	env := append(filterEnv(e.parent),
		"GEMBO_ENV=ci",
		"EXCHANGES="+strings.Join(e.exchanges, ","),
		"CONFIG_PATH="+e.configPath,
		"REDIS_ADDR="+e.redisAddr,
		"DATABASE_URL="+e.databaseURL,
		"SERVER_HOST="+e.apiHost,
		"SERVER_PORT="+strconv.Itoa(e.apiPort),
		"PPROF_ADDR="+net.JoinHostPort(e.apiHost, strconv.Itoa(pprofPort)),
		"AUTH_JWT_SECRET="+e.jwtSecret,
		"CREDENTIALS_ENCRYPTION_KEY_BASE64="+e.credentialKey,
		"NOTIFICATIONS_ENCRYPTION_KEY_BASE64="+e.notificationKey,
		"LOG_LEVEL=info",
		"LOG_FORMAT=json",
		"TRADER_EXECUTION_LOG_DIR="+e.executionLogDir,
	)
	// WhiteBIT has no isolated margin, so position-manager opens a position there
	// only where the operator takes cross margin for it (issue #337).
	if slices.Contains(e.exchanges, "whitebit") {
		env = append(env, "TRADER_CROSS_MARGIN_EXCHANGES=whitebit")
	}
	if mode != "" {
		env = append(env,
			"ORDER_GUARD_MODE="+string(mode),
			"ORDER_GUARD_AUTO_CLOSE=true",
			"ORDER_GUARD_REBALANCE=true",
			"ORDER_GUARD_SPREAD_MONITOR=true",
			"ORDER_GUARD_RECONCILE=true",
			"ORDER_GUARD_ARMED_ENTRY=true",
			"ORDER_GUARD_EXIT_ORDER=true",
			"ORDER_GUARD_MARGIN_TOPUP=true",
			"ORDER_GUARD_MARGIN_CLOSE=true",
		)
	}
	return env
}

// adminEnv is the environment of the admin API: the database, Redis and its own
// signing key, and none of the other secrets, which it refuses to start with.
func adminEnv(e stackEnv) []string {
	return append(filterEnv(e.parent),
		"GEMBO_ENV=ci",
		"EXCHANGES="+strings.Join(e.exchanges, ","),
		"CONFIG_PATH="+e.configPath,
		"REDIS_ADDR="+e.redisAddr,
		"DATABASE_URL="+e.databaseURL,
		"ADMIN_API_HOST="+e.apiHost,
		"ADMIN_API_PORT="+strconv.Itoa(e.adminPort),
		"AUTH_ADMIN_JWT_SECRET="+e.adminSecret,
		"LOG_LEVEL=info",
		"LOG_FORMAT=json",
	)
}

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

// StartStack starts everything but the two processes that read the stored keys,
// creates the operator and waits until the API answers `gembo health`. The caller
// must Stop it. It neither signs in nor stores the test accounts' keys: SetUp
// does, and StartOrderServices then starts the rest.
func StartStack(ctx context.Context, cfg StackConfig) (*Stack, error) {
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 90 * time.Second
	}
	if cfg.RedisServer == "" {
		cfg.RedisServer = "redis-server"
	}
	if cfg.ParentEnv == nil {
		cfg.ParentEnv = os.Environ()
	}
	if len(cfg.Exchanges) == 0 {
		return nil, errors.New("e2e start stack: no exchanges")
	}
	binDir, err := filepath.Abs(cfg.BinDir)
	if err != nil {
		return nil, fmt.Errorf("e2e start stack: bin dir: %w", err)
	}
	binaries := stackBinaries
	if cfg.AdminAPI {
		binaries = append(slices.Clone(binaries), binAdmin, binGemboAdmin)
	}
	for _, b := range binaries {
		if _, err := os.Stat(filepath.Join(binDir, b)); err != nil {
			return nil, fmt.Errorf("e2e start stack: binary %s: %w", b, err)
		}
	}
	configPath, err := filepath.Abs(cfg.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("e2e start stack: config path: %w", err)
	}
	if _, err := os.Stat(configPath); err != nil {
		return nil, fmt.Errorf("e2e start stack: config: %w", err)
	}
	redisPath, err := exec.LookPath(cfg.RedisServer)
	if err != nil {
		return nil, fmt.Errorf("e2e start stack: redis-server not found (%w)", err)
	}

	// An empty working directory: the binaries call godotenv.Load(), which would
	// pick up a developer's .env and its credentials from anywhere else.
	dir, err := os.MkdirTemp("", "e2e-private-*")
	if err != nil {
		return nil, fmt.Errorf("e2e start stack: temp dir: %w", err)
	}
	s := &Stack{cfg: cfg, dir: dir, bin: binDir, named: map[string]*procrun.Proc{}}
	fail := func(err error) (*Stack, error) {
		s.Stop()
		return nil, err
	}

	redisPort, err := procrun.FreePort()
	if err != nil {
		return fail(err)
	}
	apiPort, err := procrun.FreePort()
	if err != nil {
		return fail(err)
	}
	adminPort, err := procrun.FreePort()
	if err != nil {
		return fail(err)
	}
	redisAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(redisPort))
	secret, err := randomHex(32)
	if err != nil {
		return fail(err)
	}
	adminSecret, err := randomHex(32)
	if err != nil {
		return fail(err)
	}
	key, err := randomBase64(32)
	if err != nil {
		return fail(err)
	}
	notificationKey, err := randomBase64(32)
	if err != nil {
		return fail(err)
	}
	if s.Password, err = randomHex(16); err != nil {
		return fail(err)
	}
	s.Email = "e2e-private@localhost"

	redisProc, err := procrun.Start("redis", redisPath, []string{
		"--port", strconv.Itoa(redisPort), "--bind", "127.0.0.1",
		"--save", "", "--appendonly", "no", "--dir", dir, "--loglevel", "warning",
	}, filterEnv(cfg.ParentEnv), dir)
	if err != nil {
		return fail(err)
	}
	s.add("redis", redisProc)
	s.redis = goredis.NewClient(&goredis.Options{Addr: redisAddr})
	if err := procrun.WaitFor(ctx, 15*time.Second, func() error {
		if err := redisProc.Exited(); err != nil {
			return &procrun.StopWaiting{Err: err}
		}
		return s.redis.Ping(ctx).Err()
	}); err != nil {
		return fail(fmt.Errorf("e2e start stack: redis did not become ready: %w\n%s", err, redisProc.Tail(20)))
	}

	if s.dbURL, err = s.startDatabase(ctx); err != nil {
		return fail(err)
	}
	s.env = stackEnv{
		parent: cfg.ParentEnv, exchanges: cfg.Exchanges, configPath: configPath,
		redisAddr: redisAddr, databaseURL: s.dbURL, apiHost: "127.0.0.1", apiPort: apiPort,
		adminPort: adminPort, adminSecret: adminSecret,
		jwtSecret: secret, credentialKey: key, notificationKey: notificationKey,
		executionLogDir: filepath.Join(dir, "execution-log"),
	}
	if err := s.seedOperator(ctx); err != nil {
		return fail(err)
	}

	// The API, the collectors and the worker need nothing that is stored later.
	for _, name := range []string{binAPI, binMarket, binWorker} {
		if err := s.startService(name, ""); err != nil {
			return fail(err)
		}
	}
	s.APIURL = "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(apiPort))
	if cfg.AdminAPI {
		p, err := procrun.Start(binAdmin, filepath.Join(s.bin, binAdmin), nil, adminEnv(s.env), s.dir)
		if err != nil {
			return fail(err)
		}
		s.add(binAdmin, p)
		s.AdminURL = "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(adminPort))
		staff := NewGemboCLI(filepath.Join(s.bin, binGemboAdmin), s.AdminURL, filepath.Join(s.dir, "gembo"))
		if err := procrun.WaitFor(ctx, cfg.StartTimeout, func() error {
			if err := s.Alive(); err != nil {
				return &procrun.StopWaiting{Err: err}
			}
			return staff.Health(ctx)
		}); err != nil {
			return fail(fmt.Errorf("e2e start stack: the admin API did not become healthy: %w\n%s", err, s.LogTail(20)))
		}
	}
	gembo := s.Gembo()
	if err := procrun.WaitFor(ctx, cfg.StartTimeout, func() error {
		if err := s.Alive(); err != nil {
			return &procrun.StopWaiting{Err: err}
		}
		return gembo.Health(ctx)
	}); err != nil {
		return fail(fmt.Errorf("e2e start stack: the API did not become healthy: %w\n%s", err, s.LogTail(20)))
	}
	return s, nil
}

// Gembo is the gembo binary the run drives, going to this stack's API, with
// gembo-admin beside it for its admin API. They keep their sessions in the
// stack's own directory, which Stop removes.
func (s *Stack) Gembo() *GemboCLI {
	return NewGemboCLI(filepath.Join(s.bin, binGembo), s.APIURL, filepath.Join(s.dir, "gembo"),
		WithAdminCLI(filepath.Join(s.bin, binGemboAdmin), s.AdminURL))
}

// StartOrderServices starts the two processes that read the stored credentials,
// once the keys are stored: the account collector, and position-manager with the
// order guard in live mode.
func (s *Stack) StartOrderServices() error {
	if err := s.startService(binAccount, ""); err != nil {
		return err
	}
	return s.startService(binPositions, orderguard.ModeLive)
}

func (s *Stack) startService(name string, mode orderguard.Mode) error {
	port, err := procrun.FreePort()
	if err != nil {
		return err
	}
	p, err := procrun.Start(name, filepath.Join(s.bin, name), nil, childEnv(s.env, port, mode), s.dir)
	if err != nil {
		return err
	}
	s.add(name, p)
	return nil
}

func (s *Stack) add(name string, p *procrun.Proc) {
	s.procs = append(s.procs, p)
	s.named[name] = p
}

// RestartPositionManager stops position-manager and starts it with the order
// guard in a mode.
func (s *Stack) RestartPositionManager(_ context.Context, mode orderguard.Mode) error {
	if old := s.named[binPositions]; old != nil {
		old.Stop(10 * time.Second)
		delete(s.named, binPositions)
	}
	return s.startService(binPositions, mode)
}

// ExecutionLog reads what position-manager recorded of its entries and exits by
// rules.
func (s *Stack) ExecutionLog() ([]execlog.Record, error) { return execlog.Read(s.env.executionLogDir) }

// ---- database ------------------------------------------------------------------

// startDatabase returns the URL of an empty database: a new one on the server the
// run was given, or on a server of its own.
func (s *Stack) startDatabase(ctx context.Context) (string, error) {
	admin := s.cfg.PostgresURL
	if admin == "" {
		var err error
		if admin, err = s.startPostgres(ctx); err != nil {
			return "", err
		}
	}
	u, err := url.Parse(admin)
	if err != nil || u.Scheme == "" {
		return "", errors.New("e2e start stack: the Postgres URL must be a postgres:// URL")
	}
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		return "", fmt.Errorf("e2e start stack: connect to Postgres: %w", err)
	}
	suffix, err := randomHex(8)
	if err != nil {
		_ = conn.Close(ctx)
		return "", err
	}
	name := "gembo_e2e_private_" + suffix
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		_ = conn.Close(ctx)
		return "", fmt.Errorf("e2e start stack: create database: %w", err)
	}
	s.dbDrop = func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = conn.Exec(dropCtx, "DROP DATABASE "+name+" WITH (FORCE)")
		_ = conn.Close(dropCtx)
	}
	u.Path = "/" + name
	return u.String(), nil
}

// startPostgres starts a server of the run's own, on loopback, with no password:
// it holds only what the run puts in it and goes with the run.
func (s *Stack) startPostgres(ctx context.Context) (string, error) {
	look := func(name string) (string, error) {
		if s.cfg.PostgresBin != "" {
			return filepath.Join(s.cfg.PostgresBin, name), nil
		}
		return exec.LookPath(name)
	}
	initdb, err := look("initdb")
	if err != nil {
		return "", fmt.Errorf("e2e start stack: initdb not found (%w): pass -postgres-url or -postgres-bin", err)
	}
	postgres, err := look("postgres")
	if err != nil {
		return "", fmt.Errorf("e2e start stack: postgres not found (%w): pass -postgres-url or -postgres-bin", err)
	}
	data := filepath.Join(s.dir, "pgdata")
	if out, err := exec.CommandContext(ctx, initdb, "-D", data, "-U", "gembo", "--auth=trust", "-E", "UTF8", "--no-sync").CombinedOutput(); err != nil {
		return "", fmt.Errorf("e2e start stack: initdb: %w\n%s", err, string(out))
	}
	port, err := procrun.FreePort()
	if err != nil {
		return "", err
	}
	sock := filepath.Join(s.dir, "pgsock")
	if err := os.Mkdir(sock, 0o700); err != nil {
		return "", fmt.Errorf("e2e start stack: %w", err)
	}
	p, err := procrun.Start("postgres", postgres, []string{
		"-D", data, "-p", strconv.Itoa(port), "-h", "127.0.0.1", "-k", sock,
		"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off",
	}, filterEnv(s.cfg.ParentEnv), s.dir)
	if err != nil {
		return "", err
	}
	s.add("postgres", p)
	adminURL := fmt.Sprintf("postgres://gembo@127.0.0.1:%d/postgres?sslmode=disable", port)
	if err := procrun.WaitFor(ctx, 30*time.Second, func() error {
		if err := p.Exited(); err != nil {
			return &procrun.StopWaiting{Err: err}
		}
		conn, err := pgx.Connect(ctx, adminURL)
		if err != nil {
			return err
		}
		return conn.Close(ctx)
	}); err != nil {
		return "", fmt.Errorf("e2e start stack: postgres did not become ready: %w\n%s", err, p.Tail(20))
	}
	return adminURL, nil
}

// seedOperator migrates the database and creates the operator the run signs in
// as, who is staff and so may halt and resume.
func (s *Stack) seedOperator(ctx context.Context) error {
	store, err := pgstore.New(ctx, s.dbURL)
	if err != nil {
		return fmt.Errorf("e2e start stack: open the database: %w", err)
	}
	defer store.Close()
	if err := store.RunMigrations(); err != nil {
		return fmt.Errorf("e2e start stack: migrations: %w", err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(s.Password), bcrypt.MinCost)
	if err != nil {
		return fmt.Errorf("e2e start stack: hash the password: %w", err)
	}
	u := &domain.User{Email: s.Email, PasswordHash: string(hash), IsStaff: true}
	if err := store.CreateUser(ctx, u); err != nil {
		return fmt.Errorf("e2e start stack: create the operator: %w", err)
	}
	return nil
}

// ---- state ---------------------------------------------------------------------

// Alive returns an error naming the first process that has exited.
func (s *Stack) Alive() error {
	for _, p := range s.procs {
		if err := p.Exited(); err != nil {
			// A process that was stopped on purpose is not in named.
			if s.named[p.Name] == p {
				return fmt.Errorf("%s exited: %w\n%s", p.Name, err, p.Tail(25))
			}
		}
	}
	return nil
}

// LogTail returns the last n log lines of every service, labelled. A secret is
// never in them: the processes log no key.
func (s *Stack) LogTail(n int) string {
	var b strings.Builder
	for _, name := range []string{binAPI, binAdmin, binMarket, binAccount, binWorker, binPositions} {
		if p := s.named[name]; p != nil {
			fmt.Fprintf(&b, "--- %s (last %d lines) ---\n%s\n", name, n, p.Tail(n))
		}
	}
	return b.String()
}

// Stop shuts everything down, services first, then Postgres and Redis, and
// drops the run's database. It is safe to call more than once.
func (s *Stack) Stop() {
	for i := len(s.procs) - 1; i >= 0; i-- {
		if s.procs[i].Name == "postgres" || s.procs[i].Name == "redis" {
			continue
		}
		s.procs[i].Stop(8 * time.Second)
	}
	if s.dbDrop != nil {
		s.dbDrop()
		s.dbDrop = nil
	}
	for i := len(s.procs) - 1; i >= 0; i-- {
		if s.procs[i].Name == "postgres" || s.procs[i].Name == "redis" {
			s.procs[i].Stop(8 * time.Second)
		}
	}
	s.procs = nil
	if s.redis != nil {
		_ = s.redis.Close()
		s.redis = nil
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
