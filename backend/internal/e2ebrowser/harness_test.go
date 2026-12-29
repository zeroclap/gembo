package e2ebrowser

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

func TestRecordedExchangesAreTheVenuesWithAMarketsFile(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"okx/testdata/fixtures/markets.json", "aster/testdata/fixtures/markets.json", "bybit/testdata/fixtures/tickers.json", "gate/client.go", "htx/testdata/fixtures/markets.json"} {
		path := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := strings.Join(RecordedExchanges(root), ",")
	if got != "aster,okx" {
		t.Errorf("recorded exchanges = %q, want aster,okx: in order, only those with a markets recording, and not the inactive htx", got)
	}
	if got := RecordedExchanges(filepath.Join(root, "missing")); len(got) != 0 {
		t.Errorf("recorded exchanges of a directory that is not there = %v", got)
	}
}

// A clean checkout has no .e2e directory: the file is made, for its owner alone,
// whole, and without anything left beside it.
func TestWriteSessionMakesItsDirectoryAndTheFilePrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".e2e", "session.json")
	want := Session{
		URL: "http://127.0.0.1:1", Email: OperatorEmail, Password: "pw", Exchanges: []string{"bybit", "okx"},
		Second: Account{Email: SecondEmail, Password: "pw2"}, Environment: Environment,
	}
	if err := writeSession(path, want); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("session file mode = %v, want 0600: it holds the password of the run", info.Mode().Perm())
	}
	dir, _ := os.Stat(filepath.Dir(path))
	if dir.Mode().Perm() != 0o700 {
		t.Errorf("session directory mode = %v, want 0700", dir.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	var got Session
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Second != want.Second || got.Environment != "dev" {
		t.Errorf("session = %+v, want the second user and the environment kept", got)
	}
	if got.URL != want.URL || got.Email != want.Email || got.Password != want.Password || strings.Join(got.Exchanges, ",") != "bybit,okx" {
		t.Errorf("session = %+v, want %+v", got, want)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("the directory holds %d files, want only the session", len(entries))
	}

	// A second run replaces it.
	want.Password = "another"
	if err := writeSession(path, want); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	if !strings.Contains(string(raw), "another") {
		t.Errorf("the session was not replaced: %s", raw)
	}
}

func TestSeedOperatorCanSignInWithThePasswordOfTheRunOnly(t *testing.T) {
	ctx := context.Background()
	users := NewUsers()
	if err := seedOperator(ctx, users, OperatorEmail, "the password of this run"); err != nil {
		t.Fatal(err)
	}
	u, _ := users.GetUserByEmail(ctx, OperatorEmail)
	if u == nil {
		t.Fatal("the operator was not stored")
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte("the password of this run")) != nil {
		t.Error("the password of the run does not open the operator's hash")
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte("another")) == nil {
		t.Error("another password opens it")
	}
	if u.CanResume {
		t.Error("the operator may resume the order guard: a test user holds no right a real stack gives by hand")
	}
	if strings.Contains(u.PasswordHash, "the password of this run") {
		t.Error("the password is stored in the clear")
	}
}

func TestRandomTokensAreLongAndDiffer(t *testing.T) {
	a, err := randomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := randomToken(32)
	if a == b || len(a) < 40 {
		t.Errorf("tokens %q and %q: want two long, different ones", a, b)
	}
}

func TestIDRegistryHoldsTheVenuesAndReadsNone(t *testing.T) {
	reg := idRegistry([]string{"bybit", "okx"})
	if got := strings.Join(reg.IDs(), ","); got != "bybit,okx" && got != "okx,bybit" {
		t.Errorf("ids = %q", got)
	}
	ex, err := reg.Get("okx")
	if err != nil || ex.ID() != "okx" {
		t.Fatalf("get okx = %v, %v", ex, err)
	}
	if _, err := reg.Get("htx"); err == nil {
		t.Error("a venue that was not asked for is in the registry")
	}
	// Nothing that reaches a venue is there to be called.
	if _, err := ex.Markets(context.Background()); !errors.Is(err, errStoredOnly) {
		t.Errorf("markets = %v, want errStoredOnly", err)
	}
	if _, err := ex.Tickers(context.Background(), nil); !errors.Is(err, errStoredOnly) {
		t.Errorf("tickers = %v, want errStoredOnly", err)
	}
	if _, err := ex.FundingRates(context.Background()); !errors.Is(err, errStoredOnly) {
		t.Errorf("funding rates = %v, want errStoredOnly", err)
	}
}

// partialStore answers the four reads the harness waits on, and nothing else: a
// call to anything else panics on the nil interface.
type partialStore struct {
	store.Store
	markets, tickers, rates map[string]int
	opportunities           map[domain.ArbitrageType]int
}

func (s partialStore) ListMarkets(_ context.Context, id string) ([]domain.Market, error) {
	return make([]domain.Market, s.markets[id]), nil
}

func (s partialStore) ListTickers(_ context.Context, id string) ([]domain.Ticker, error) {
	return make([]domain.Ticker, s.tickers[id]), nil
}

func (s partialStore) ListFundingRates(_ context.Context, id string) ([]domain.FundingRate, error) {
	return make([]domain.FundingRate, s.rates[id]), nil
}

func (s partialStore) ListArbitrage(_ context.Context, q store.ArbitrageQuery) (store.ArbitragePage, error) {
	return store.ArbitragePage{Rows: make([]domain.Arbitrage, s.opportunities[q.Type])}, nil
}

func TestFirstMissingNamesWhatTheStackHasNotStored(t *testing.T) {
	ctx := context.Background()
	full := func() partialStore {
		return partialStore{
			markets: map[string]int{"bybit": 3, "okx": 3}, tickers: map[string]int{"bybit": 3, "okx": 3}, rates: map[string]int{"bybit": 3, "okx": 3},
			opportunities: map[domain.ArbitrageType]int{domain.ArbitrageTypeFunding: 1, domain.ArbitrageTypeSpread: 1},
		}
	}
	ids := []string{"bybit", "okx"}
	if got := firstMissing(ctx, full(), ids); got != "" {
		t.Fatalf("a complete store is missing %q", got)
	}
	for _, tc := range []struct {
		name   string
		break_ func(*partialStore)
		want   string
	}{
		{"markets", func(s *partialStore) { s.markets["okx"] = 0 }, "okx markets"},
		{"tickers", func(s *partialStore) { s.tickers["bybit"] = 0 }, "bybit tickers"},
		{"funding rates", func(s *partialStore) { s.rates["okx"] = 0 }, "okx funding rates"},
		{"funding opportunities", func(s *partialStore) { s.opportunities[domain.ArbitrageTypeFunding] = 0 }, "funding opportunities"},
		{"spread opportunities", func(s *partialStore) { s.opportunities[domain.ArbitrageTypeSpread] = 0 }, "spread opportunities"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := full()
			tc.break_(&s)
			if got := firstMissing(ctx, s, ids); got != tc.want {
				t.Errorf("missing = %q, want %q", got, tc.want)
			}
		})
	}

	// One venue has no pair, so the worker is not run and no opportunity is waited for.
	one := partialStore{markets: map[string]int{"bybit": 1}, tickers: map[string]int{"bybit": 1}, rates: map[string]int{"bybit": 1}}
	if got := firstMissing(ctx, one, []string{"bybit"}); got != "" {
		t.Errorf("a run of one venue waits for %q", got)
	}
}

func TestWaitForDataStopsWhenAProcessDiesOrTheTimeRunsOut(t *testing.T) {
	ctx := context.Background()
	empty := partialStore{}
	died := errors.New("collector exited")
	err := waitForData(ctx, empty, func() error { return died }, []string{"bybit"}, time.Minute)
	if !errors.Is(err, died) {
		t.Errorf("a stack whose process died = %v, want it to wrap the exit", err)
	}

	start := time.Now()
	err = waitForData(ctx, empty, func() error { return nil }, []string{"bybit"}, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no bybit markets was stored") {
		t.Errorf("a stack that stores nothing = %v, want it to name what is missing", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("waiting took %s past a 50ms limit", time.Since(start))
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := waitForData(cancelled, empty, func() error { return nil }, []string{"bybit"}, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("an interrupted wait = %v, want it to wrap context.Canceled", err)
	}

	ready := partialStore{markets: map[string]int{"bybit": 1}, tickers: map[string]int{"bybit": 1}, rates: map[string]int{"bybit": 1}}
	if err := waitForData(ctx, ready, func() error { return nil }, []string{"bybit"}, time.Minute); err != nil {
		t.Errorf("a stack with its data = %v", err)
	}
}
