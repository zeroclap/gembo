package accountdatacollector

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// credentialStore answers each read of the credentials with the next of its
// answers, and with the last one from then on.
type credentialStore struct {
	store.UserStore
	answers [][]domain.ExchangeCredential
	err     error
	reads   int
	onRead  func(reads int)
}

func (s *credentialStore) ListExchangeCredentials(context.Context) ([]domain.ExchangeCredential, error) {
	s.reads++
	if s.onRead != nil {
		s.onRead(s.reads)
	}
	if s.err != nil || len(s.answers) == 0 {
		return nil, s.err
	}
	return s.answers[min(s.reads, len(s.answers))-1], nil
}

func collectorWith(users store.UserStore) *Collector {
	c := New(users, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.credentialsEvery = time.Millisecond
	return c
}

// A new installation has no credential, and the collector must stay up until it
// gets one (issue #76).
func TestWaitsForTheFirstCredential(t *testing.T) {
	// A venue with no private adapter does not count.
	unsupported := domain.ExchangeCredential{ID: "1", ExchangeID: "gate", APIKey: "k", APISecret: "s"}
	supported := domain.ExchangeCredential{ID: "2", ExchangeID: "bybit", APIKey: "k", APISecret: "s"}
	users := &credentialStore{answers: [][]domain.ExchangeCredential{
		nil,
		{unsupported},
		{unsupported, supported},
	}}

	ctx, cancel := context.WithTimeout(context.Background(), waitMax)
	defer cancel()
	clients, err := collectorWith(users).waitForCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 || clients[0].credentialID != "2" {
		t.Errorf("clients = %+v, want the one of credential 2", clients)
	}
	if users.reads != 3 {
		t.Errorf("read the credentials %d times, want 3", users.reads)
	}
}

func TestStopsWhileWaitingForACredential(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), waitMax)
	defer cancel()
	users := &credentialStore{onRead: func(reads int) {
		if reads == 2 {
			cancel()
		}
	}}

	if err := collectorWith(users).Run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want %v", err, context.Canceled)
	}
}

func TestFailsWhenTheCredentialsCannotBeRead(t *testing.T) {
	broken := errors.New("database is gone")
	ctx, cancel := context.WithTimeout(context.Background(), waitMax)
	defer cancel()

	if err := collectorWith(&credentialStore{err: broken}).Run(ctx); !errors.Is(err, broken) {
		t.Errorf("Run = %v, want it to wrap %v", err, broken)
	}
}
