package accountdatacollector

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/store"
)

// credentialList is a user store whose credentials a test changes while the
// collector runs.
type credentialList struct {
	store.UserStore

	mu     sync.Mutex
	stored []domain.ExchangeCredential
	err    error
	reads  int
}

func (l *credentialList) ListExchangeCredentials(context.Context) ([]domain.ExchangeCredential, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reads++
	return slices.Clone(l.stored), l.err
}

func (l *credentialList) set(err error, creds ...domain.ExchangeCredential) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stored, l.err = creds, err
}

// settle waits until what is stored now has been read and acted on: the
// collector reads again only once it is done with the read before.
func (l *credentialList) settle(t *testing.T) {
	t.Helper()
	count := func() int {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.reads
	}
	want := count() + 2
	waitFor(t, "two more reads of the credentials", func() bool { return count() >= want })
}

// account is the client of one credential, and says whether it is in use.
type account struct {
	venue
	secret  string
	running atomic.Bool
}

func (a *account) Run(ctx context.Context) error {
	a.running.Store(true)
	defer a.running.Store(false)
	<-ctx.Done()
	return ctx.Err()
}

func (a *account) Balances(context.Context) (<-chan []base.Balance, error) { return nil, nil }

func (a *account) FundingHistory(context.Context) (<-chan []base.FundingHistoryEntry, error) {
	return nil, nil
}

// accounts builds the clients of a collector and keeps them.
type accounts struct {
	mu       sync.Mutex
	built    []*account
	startErr error // what the position stream of the next ones fails with
}

func (a *accounts) build(t *testing.T) func(*slog.Logger, domain.ExchangeCredential, *orderguard.Guard) (base.PrivateExchange, error) {
	return func(_ *slog.Logger, cred domain.ExchangeCredential, guard *orderguard.Guard) (base.PrivateExchange, error) {
		if guard != nil {
			t.Error("the collector's client has a guard, so it could send orders")
		}
		if cred.ExchangeID == "gate" {
			return nil, errors.New("not supported")
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, old := range a.built {
			if old.running.Load() {
				t.Errorf("a client with %q is built while the one with %q is still in use", cred.APISecret, old.secret)
			}
		}
		next := &account{secret: cred.APISecret}
		next.startErr = a.startErr
		a.built = append(a.built, next)
		return next, nil
	}
}

// inUse is the secrets of the clients that run, and how many were ever built.
func (a *accounts) inUse() (secrets string, built int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var running []string
	for _, c := range a.built {
		if c.running.Load() {
			running = append(running, c.secret)
		}
	}
	return strings.Join(running, ","), len(a.built)
}

// runCollector starts a collector on list; done receives what Run returns.
func runCollector(t *testing.T, list *credentialList, built *accounts, logs *logBuffer) (cancel context.CancelFunc, done chan error) {
	t.Helper()
	c := newCollector(&published{}, logs)
	c.userStore = list
	c.newClient = built.build(t)
	c.reloadEvery = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done = make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	return cancel, done
}

// A key is picked up, replaced and dropped without a restart (issue #148).
func TestCollectorFollowsTheStoredCredentials(t *testing.T) {
	list, built, logs := &credentialList{}, &accounts{}, &logBuffer{}
	cancel, done := runCollector(t, list, built, logs)
	collects := func(secret string, ever int) {
		t.Helper()
		waitFor(t, "a client with \""+secret+"\" in use", func() bool {
			got, n := built.inUse()
			return got == secret && n == ever
		})
	}

	list.settle(t) // with nothing stored it waits for a credential
	cred := domain.ExchangeCredential{ID: "cred-1", UserID: "user-1", ExchangeID: "bybit", Title: "main", APIKey: "key", APISecret: "first"}
	list.set(nil, cred)
	collects("first", 1)

	cred.Title, cred.IsDefault = "renamed", true
	list.set(nil, cred)
	list.settle(t)
	collects("first", 1) // the key is the same, so nothing starts again

	list.set(errors.New("database is away"))
	list.settle(t)
	collects("first", 1) // what runs goes on while the credentials cannot be read

	cred.APISecret = "second"
	list.set(nil, cred)
	collects("second", 2)

	list.set(nil)
	collects("", 2)
	list.settle(t)
	collects("", 2)

	// One that cannot be collected is reported once, not at every read.
	list.set(nil, domain.ExchangeCredential{ID: "cred-2", UserID: "user-1", ExchangeID: "gate"})
	list.settle(t)
	list.settle(t)
	if n := strings.Count(logs.String(), "skip unsupported credential"); n != 1 {
		t.Errorf("reported %d times, want once:\n%s", n, logs.String())
	}

	select {
	case err := <-done:
		t.Fatalf("the collector stopped: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v, want the cancellation", err)
		}
	case <-time.After(waitMax):
		t.Fatal("Run did not return after cancel")
	}
}

// Stopping one for a new key is not a failure, but one that fails by itself
// still stops the collector.
func TestACollectionThatFailsStopsTheCollector(t *testing.T) {
	list := &credentialList{}
	list.set(nil, domain.ExchangeCredential{ID: "cred-1", UserID: "user-1", ExchangeID: "bybit"})
	_, done := runCollector(t, list, &accounts{startErr: errors.New("no stream")}, &logBuffer{})

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no stream") {
			t.Errorf("Run returned %v, want the stream's failure", err)
		}
	case <-time.After(waitMax):
		t.Fatal("Run did not return")
	}
}
