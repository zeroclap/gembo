// Package e2ebrowser is the harness the browser tests run against (issue #273,
// task 2 of epic #270): the operator's app, in a real browser, against Gembo's
// real API handlers, with data that is the same on every run and nothing that
// can reach a venue or an account.
//
// What it starts, and what is real:
//
//   - A throwaway redis-server, the replay market-data-collector and, from two
//     venues up, arbitrage-worker: the stack of `e2e-public`, from the venues'
//     recordings (internal/exchanges/<venue>/testdata/fixtures), through
//     e2epublic.StartStack. The markets, tickers, funding rates and
//     opportunities the API serves are what those processes stored.
//   - The API handler of internal/service/api, in this process, wired as
//     cmd/api wires it, to that Redis, with a JWT secret made for the run and
//     the denylist of the real store: sign-in, tokens, logout and the checks of
//     every request are the product's own.
//   - One user to sign in as, in a UserStore in memory (users.go), because the
//     stack has no Postgres. Its password is made for the run and handed to the
//     tests through a file, never printed.
//   - The order guard's halt and pauses of the fake world of
//     internal/e2eprivate, served by the real routes of the private API, and the
//     real admin API for a member of staff to halt with (guard.go, issue #396).
//
// What is not there, so that nothing a test does can send an order: no venue
// credential for a real venue, no account-data-collector and no
// position-manager. Synthetic balances and the read-only position and deal
// records let the browser test account workflows and follow detail links. A
// test can switch the browser order switch on to end its own pause, which sends
// nothing either: no position store takes an open.
package e2ebrowser

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/shopspring/decimal"
	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/e2epublic"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	serviceapi "github.com/zeroclap/gembo/internal/service/api"
	"github.com/zeroclap/gembo/internal/store"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
)

// OperatorEmail is the user the tests sign in as. The address is not one that
// anything can deliver to.
const OperatorEmail = "operator@gembo.invalid"

// SecondEmail is another user of the run, for what one user never receives of
// another's (issue #275).
const SecondEmail = "second@gembo.invalid"

// Environment is what the API of the harness says it is: a development stack.
const Environment = config.EnvDev

// dataTimeout is how long the stack has to have stored its first data: six
// venues at once, from a cold start.
const dataTimeout = 90 * time.Second

// Config says what to start.
type Config struct {
	// BinDir holds the built market-data-collector-replay and arbitrage-worker
	// (`make e2e-public-build`). The harness serves the API itself.
	BinDir string
	// ConfigPath is the gembo config.yaml the collector and worker load.
	ConfigPath string
	// ExchangesRoot holds each venue's package, which holds its recording.
	ExchangesRoot string
	// Exchanges are the venues to replay: every one with a recording when empty.
	Exchanges []string
	// Listen is the address the API serves on, 127.0.0.1:0 when empty. The app
	// is built to forward /api to one address (GEMBO_API_URL), so a run for it
	// names the same.
	Listen string
	// ControlListen is the address of the admin API and of a test's own
	// switches, 127.0.0.1:0 when empty.
	ControlListen string
	// WebOrigins are the origins of the app under test, which the API accepts a
	// session cookie from (issue #275). With none, nobody can sign in.
	WebOrigins []string
	// RedisServer is the redis-server executable (default "redis-server").
	RedisServer string
	// SessionFile is where the harness writes what a test needs to sign in
	// (Session), once the API can be reached, mode 0600.
	SessionFile string
	// Log receives progress lines; nil discards them.
	Log io.Writer
}

// Account is a user of the run and the password made for it.
type Account struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// Session is what a test reads from Config.SessionFile.
type Session struct {
	// URL is the origin of the API.
	URL string `json:"url"`
	// Email and Password are of the user a test signs in as.
	Email    string `json:"email"`
	Password string `json:"password"`
	// Second is another user of the run, for a test of what one user never
	// receives of another's (issue #275).
	Second Account `json:"second"`
	// ControlURL is the origin of the admin API and of the run's switches, and
	// Staff is who halts the platform through it.
	ControlURL string  `json:"control_url"`
	Staff      Account `json:"staff"`
	// Environment is what the API says it is.
	Environment config.Env `json:"environment"`
	// Exchanges are the venues whose recording is being replayed.
	Exchanges []string `json:"exchanges"`
}

// RecordedExchanges lists the venues that have a recording under root, in
// order: the ones a run replays by default.
func RecordedExchanges(root string) []string {
	files, _ := filepath.Glob(filepath.Join(root, "*", "testdata", "fixtures", "markets.json"))
	var ids []string
	for _, f := range files {
		id := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(f))))
		if _, off := config.InactiveReason(id); !off {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// Run starts the stack and serves the API until ctx ends or a process of the
// stack dies, which is an error: a test that ran on part of a stack proves
// nothing.
func Run(ctx context.Context, cfg Config) error {
	if cfg.SessionFile == "" {
		return errors.New("e2e browser: no session file to write")
	}
	logf := func(format string, args ...any) {
		if cfg.Log != nil {
			_, _ = fmt.Fprintf(cfg.Log, format+"\n", args...)
		}
	}

	ids := cfg.Exchanges
	if len(ids) == 0 {
		ids = RecordedExchanges(cfg.ExchangesRoot)
	}
	if len(ids) == 0 {
		return fmt.Errorf("e2e browser: no recording under %s to replay", cfg.ExchangesRoot)
	}
	dirs := map[string]string{}
	for _, id := range ids {
		dirs[id] = filepath.Join(cfg.ExchangesRoot, id, "testdata", "fixtures")
	}

	logf("starting redis, the replay collector%s for %v", map[bool]string{true: " and the worker"}[len(ids) > 1], ids)
	stack, err := e2epublic.StartStack(ctx, e2epublic.StackConfig{
		Exchanges:    ids,
		Mode:         e2epublic.ModeReplay,
		BinDir:       cfg.BinDir,
		ConfigPath:   cfg.ConfigPath,
		FixturesDirs: dirs,
		Worker:       len(ids) > 1,
		NoAPI:        true,
		RedisServer:  cfg.RedisServer,
		Policy:       domain.DefaultQualityPolicy(),
	})
	if err != nil {
		return fmt.Errorf("e2e browser start stack: %w", err)
	}
	defer stack.Stop()

	st := redistore.New(stack.Redis)
	logf("waiting for the first data")
	if err := waitForData(ctx, st, stack.Alive, ids, dataTimeout); err != nil {
		return fmt.Errorf("%w\n%s", err, stack.LogTail(20))
	}

	secret, err := randomToken(32)
	if err != nil {
		return err
	}
	password, err := randomToken(18)
	if err != nil {
		return err
	}
	secondPassword, err := randomToken(18)
	if err != nil {
		return err
	}
	staffPassword, err := randomToken(18)
	if err != nil {
		return err
	}
	adminSecret, err := randomToken(32)
	if err != nil {
		return err
	}
	users := NewUsers()
	if err := seedOperator(ctx, users, OperatorEmail, password); err != nil {
		return err
	}
	if err := seedOperator(ctx, users, SecondEmail, secondPassword); err != nil {
		return err
	}
	if err := seedStaff(ctx, users, StaffEmail, staffPassword); err != nil {
		return err
	}

	operator, err := users.GetUserByEmail(ctx, OperatorEmail)
	if err != nil {
		return fmt.Errorf("e2e browser get operator: %w", err)
	}
	if err := seedBalances(ctx, users, st, operator.ID, ids); err != nil {
		return err
	}

	registry := idRegistry(ids)
	options := []serviceapi.HandlerOption{
		serviceapi.WithRedis(stack.Redis),
		serviceapi.WithJWTSecret(secret),
		serviceapi.WithTokenTTL(2 * time.Hour),
		serviceapi.WithTokenDenylist(st),
		serviceapi.WithFundingHistoryStatus(st),
		serviceapi.WithFundingHistory(st),
		serviceapi.WithUserStore(users),
		serviceapi.WithQualityPolicy(domain.DefaultQualityPolicy()),
		// The harness is a development stack, and says so: the app shows it.
		serviceapi.WithEnvironment(Environment),
		serviceapi.WithWebOrigins(cfg.WebOrigins...),
	}
	records := e2eprivate.NewLinkRecords(operator.ID)
	details := serviceapi.NewHandler(registry, st, append(slices.Clone(options),
		serviceapi.WithPositionStore(records), serviceapi.WithDealStore(records))...)
	mux := http.NewServeMux()
	mux.Handle("GET /v1/positions/{id}", details)
	mux.Handle("GET /v1/deals/{id}", details)
	ordinary := serviceapi.NewHandler(registry, st, options...)
	mux.Handle("GET /v1/deals/report", ordinary)
	mux.Handle("/", ordinary)
	guard := e2eprivate.NewGuardRecords(operator.ID)
	trading := newSwitchable(func(extra ...serviceapi.HandlerOption) http.Handler {
		return serviceapi.NewHandler(registry, st, append(slices.Clone(options), extra...)...)
	}, guard)
	for _, route := range guardRoutes {
		mux.Handle(route, trading)
	}

	listen := cfg.Listen
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("e2e browser listen: %w", err)
	}
	served := make(chan error, 2)
	ctl, err := startControl(cfg.ControlListen, users, guard, st, st, st, adminSecret, trading, served)
	if err != nil {
		_ = ln.Close()
		return err
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ctl.stop(shutdown)
	}()
	// Written before the API answers its first request, so that whoever waits
	// for it to answer finds the session there.
	session := Session{
		URL: "http://" + ln.Addr().String(), Email: OperatorEmail, Password: password,
		Second:     Account{Email: SecondEmail, Password: secondPassword},
		ControlURL: ctl.url, Staff: Account{Email: StaffEmail, Password: staffPassword},
		Environment: Environment, Exchanges: ids,
	}
	if err := writeSession(cfg.SessionFile, session); err != nil {
		_ = ln.Close()
		return err
	}
	defer func() { _ = os.Remove(cfg.SessionFile) }()

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { served <- srv.Serve(ln) }()
	logf("serving the API at %s as %s", session.URL, OperatorEmail)

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return srv.Shutdown(shutdown)
		case err := <-served:
			return fmt.Errorf("e2e browser: the API server ended: %w", err)
		case <-tick.C:
			if err := stack.Alive(); err != nil {
				_ = srv.Close()
				return fmt.Errorf("e2e browser: a process of the stack died: %w\n%s", err, stack.LogTail(20))
			}
		}
	}
}

// waitForData waits until every venue has stored markets, tickers and funding
// rates, and, from two venues up, until the worker has stored an opportunity of
// each kind.
func waitForData(ctx context.Context, st store.Store, alive func() error, ids []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var missing string
	for {
		if err := alive(); err != nil {
			return fmt.Errorf("e2e browser: a process of the stack died while it started: %w", err)
		}
		if missing = firstMissing(ctx, st, ids); missing == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("e2e browser: no %s was stored in %s", missing, timeout)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("e2e browser: interrupted while waiting for %s: %w", missing, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// firstMissing names the first thing the stack has not stored yet, or "".
func firstMissing(ctx context.Context, st store.Store, ids []string) string {
	for _, id := range ids {
		if m, err := st.ListMarkets(ctx, id); err != nil || len(m) == 0 {
			return id + " markets"
		}
		if t, err := st.ListTickers(ctx, id); err != nil || len(t) == 0 {
			return id + " tickers"
		}
		if f, err := st.ListFundingRates(ctx, id); err != nil || len(f) == 0 {
			return id + " funding rates"
		}
	}
	if len(ids) > 1 {
		for _, kind := range []domain.ArbitrageType{domain.ArbitrageTypeFunding, domain.ArbitrageTypeSpread} {
			if page, err := st.ListArbitrage(ctx, store.ArbitrageQuery{Type: kind, Limit: 1}); err != nil || len(page.Rows) == 0 {
				return string(kind) + " opportunities"
			}
		}
	}
	return ""
}

func seedOperator(ctx context.Context, users *Users, email, password string) error {
	// Not staff: the user a browser test signs in as holds no right that the
	// operator of a real stack has to give by hand.
	return seedUser(ctx, users, &domain.User{Email: email}, password)
}

// seedStaff is who halts the platform through the admin API, and signs in to no
// screen.
func seedStaff(ctx context.Context, users *Users, email, password string) error {
	return seedUser(ctx, users, &domain.User{Email: email, IsStaff: true}, password)
}

func seedUser(ctx context.Context, users *Users, user *domain.User, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		return fmt.Errorf("e2e browser hash password: %w", err)
	}
	user.PasswordHash = string(hash)
	return users.CreateUser(ctx, user)
}

// seedBalances gives the operator two separate readings at one venue and a
// third at another. The API reads them through Redis and the credential store.
func seedBalances(ctx context.Context, users *Users, st store.Store, userID string, ids []string) error {
	fixtures := []struct {
		exchange, title, currency string
		amount                    decimal.Decimal
		age                       time.Duration
	}{
		{"bybit", "Collateral", "USDT", decimal.New(123456789, -8), 3 * time.Minute},
		{"bybit", "Reserve", "USDT", decimal.NewFromInt(31), 2 * time.Hour},
		{"okx", "Treasury", "USDC", decimal.NewFromInt(60), time.Minute},
	}
	for _, fixture := range fixtures {
		if !slices.Contains(ids, fixture.exchange) {
			continue
		}
		credential := domain.ExchangeCredential{
			UserID: userID, ExchangeID: fixture.exchange, Title: fixture.title,
			APIKey: "replay-placeholder", APISecret: "replay-placeholder", Passphrase: "replay-placeholder",
			IsDefault: fixture.title != "Reserve",
		}
		if err := users.CreateExchangeCredential(ctx, &credential); err != nil {
			return fmt.Errorf("e2e browser seed account: %w", err)
		}
		if err := st.SetBalance(ctx, domain.Balance{
			UserID: userID, CredentialID: credential.ID, ExchangeID: fixture.exchange,
			Currency: fixture.currency, Total: fixture.amount, Free: fixture.amount,
			UpdatedAt: time.Now().Add(-fixture.age).UTC(),
		}); err != nil {
			return fmt.Errorf("e2e browser seed balance: %w", err)
		}
	}
	return nil
}

// writeSession writes the file for the owner alone, whole or not at all.
func writeSession(path string, s Session) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("e2e browser encode session: %w", err)
	}
	// A clean checkout has no directory for it yet.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("e2e browser write session: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".session-*")
	if err != nil {
		return fmt.Errorf("e2e browser write session: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("e2e browser write session: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("e2e browser write session: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("e2e browser write session: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("e2e browser write session: %w", err)
	}
	return nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("e2e browser random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// idRegistry lists the venues by id and does nothing else with them: the API
// reads what the collector stored, and a registry of live adapters would let a
// route reach the venue itself (an order book read), which a test must never do.
func idRegistry(ids []string) *base.Registry {
	reg := base.NewRegistry()
	for _, id := range ids {
		reg.Register(venueID(id))
	}
	return reg
}

// venueID is a base.Exchange that only has an id.
type venueID string

var errStoredOnly = errors.New("the harness serves what the collector stored, and reads no venue")

func (v venueID) ID() string                { return string(v) }
func (v venueID) Run(context.Context) error { return nil }
func (v venueID) Markets(context.Context) ([]domain.Market, error) {
	return nil, errStoredOnly
}
func (v venueID) Tickers(context.Context, []string) (<-chan domain.Ticker, error) {
	return nil, errStoredOnly
}
func (v venueID) FundingRates(context.Context) (<-chan domain.FundingRate, error) {
	return nil, errStoredOnly
}
