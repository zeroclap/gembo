package notifier

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// fakeSender answers each send with the next outcome and records what it sent.
type fakeSender struct {
	mu       sync.Mutex
	outcomes []domain.SendOutcome
	sent     []domain.Notification
	settings []string
	minimal  []bool
	block    chan struct{} // when set, a send waits for it
}

func (f *fakeSender) Kind() domain.ChannelKind { return domain.ChannelWebhook }

func (f *fakeSender) Send(_ context.Context, settings string, n domain.Notification, minimal bool) domain.SendOutcome {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent, f.settings, f.minimal = append(f.sent, n), append(f.settings, settings), append(f.minimal, minimal)
	if len(f.outcomes) == 0 {
		return domain.SendOutcome{Result: domain.SendDelivered}
	}
	out := f.outcomes[0]
	f.outcomes = f.outcomes[1:]
	return out
}

// opened is a cipher that opens every value but the ones it is told are broken.
type opened struct{ broken string }

func (o opened) Decrypt(v string) (string, error) {
	if v == o.broken {
		return "", errors.New("wrong key")
	}
	return "opened " + v, nil
}

func claimed(id string, attempts int, age time.Duration, topic domain.NotificationTopic) domain.ClaimedDelivery {
	return domain.ClaimedDelivery{
		ID: id, Claim: "claim", Attempts: attempts, Age: age,
		Notification: domain.Notification{ID: "n-" + id, Topic: topic, Severity: domain.SeverityCritical,
			OccurredAt: time.Now()},
		Destination: domain.Destination{ID: "d-" + id, UserID: "u", Name: "ops", Kind: domain.ChannelWebhook,
			Settings: "sealed", Minimal: true},
	}
}

func deliverer(t *testing.T, f *fake, sender Sender, broken string) (*Service, *bytes.Buffer) {
	t.Helper()
	var out syncBuffer
	s := New(f, slog.New(slog.NewTextHandler(&out, nil)), WithInterval(time.Millisecond),
		WithDelivery(opened{broken}, sender), WithRetry(10*time.Second, time.Minute))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return s, &out.Buffer
}

// syncBuffer is a buffer that several goroutines may log into.
type syncBuffer struct {
	mu     sync.Mutex
	Buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestWhatASendersAnswerRecords(t *testing.T) {
	hour := time.Hour
	phi := math.Phi // a variable, so that the wait is rounded as the service rounds it
	tests := []struct {
		name    string
		claimed domain.ClaimedDelivery
		outcome domain.SendOutcome
		want    domain.DeliveryResult
		gone    bool
	}{
		{"delivered", claimed("a", 1, hour, domain.TopicPositionLiquidated),
			domain.SendOutcome{Result: domain.SendDelivered},
			domain.DeliveryResult{State: domain.DeliveryDelivered}, false},
		{"retried after the first attempt", claimed("a", 1, hour, domain.TopicPositionLiquidated),
			domain.SendOutcome{Result: domain.SendRetry, Error: "down"},
			domain.DeliveryResult{State: domain.DeliveryPending, Error: "down", RetryIn: 10 * time.Second}, false},
		{"longer after the third", claimed("a", 3, hour, domain.TopicPositionLiquidated),
			domain.SendOutcome{Result: domain.SendRetry, Error: "down"},
			domain.DeliveryResult{State: domain.DeliveryPending, Error: "down",
				RetryIn: time.Duration(float64(10*time.Second) * phi * phi)}, false},
		{"at most the longest wait", claimed("a", 40, hour, domain.TopicPositionLiquidated),
			domain.SendOutcome{Result: domain.SendRetry, Error: "down"},
			domain.DeliveryResult{State: domain.DeliveryPending, Error: "down", RetryIn: time.Minute}, false},
		{"the receiver's own wait, which holds the channel", claimed("a", 1, hour, domain.TopicPositionLiquidated),
			domain.SendOutcome{Result: domain.SendRetry, Error: "busy", RetryAfter: 5 * time.Minute},
			domain.DeliveryResult{State: domain.DeliveryPending, Error: "busy", RetryIn: 5 * time.Minute,
				HoldFor: 5 * time.Minute}, false},
		{"given up after a day", claimed("a", 30, domain.MaxPushAge, domain.TopicPositionLiquidated),
			domain.SendOutcome{Result: domain.SendRetry, Error: "down"},
			domain.DeliveryResult{State: domain.DeliveryFailed, Error: "given up after 24h0m0s: down"}, false},
		{"a test is tried once", claimed("a", 1, 0, domain.TopicChannelTest),
			domain.SendOutcome{Result: domain.SendRetry, Error: "down"},
			domain.DeliveryResult{State: domain.DeliveryFailed, Error: "down"}, false},
		{"refused is not tried again", claimed("a", 1, 0, domain.TopicPositionLiquidated),
			domain.SendOutcome{Result: domain.SendRefused, Error: "internal address"},
			domain.DeliveryResult{State: domain.DeliveryFailed, Error: "internal address"}, false},
		{"gone switches the channel off and says so", claimed("a", 1, 0, domain.TopicPositionLiquidated),
			domain.SendOutcome{Result: domain.SendGone, Error: "410"},
			domain.DeliveryResult{State: domain.DeliveryFailed, Error: "410", Gone: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake{queue: []domain.ClaimedDelivery{tt.claimed}}
			sender := &fakeSender{outcomes: []domain.SendOutcome{tt.outcome}}
			deliverer(t, f, sender, "")
			eventually(t, "the result", func() bool { return len(f.finished()) == 1 })
			got := f.finished()[0]
			announce := got.Announce
			got.Announce = nil
			if got != tt.want {
				t.Errorf("recorded %+v, want %+v", got, tt.want)
			}
			if tt.gone {
				if announce == nil || announce.Topic != domain.TopicChannelDisabled || announce.UserID != "u" ||
					announce.Severity != domain.SeverityWarning || !strings.Contains(announce.Body, "ops") {
					t.Errorf("announced %+v", announce)
				}
			} else if announce != nil {
				t.Errorf("announced %+v", announce)
			}
			sender.mu.Lock()
			defer sender.mu.Unlock()
			if len(sender.sent) != 1 || sender.settings[0] != "opened sealed" || !sender.minimal[0] {
				t.Errorf("sent %+v with %v, minimal %v", sender.sent, sender.settings, sender.minimal)
			}
		})
	}
}

// What keeps a send from being made at all is mended by a release or a setting,
// so it is tried again and not given up.
func TestASendThatCannotBeMadeIsTriedAgain(t *testing.T) {
	t.Run("settings that cannot be opened", func(t *testing.T) {
		f := &fake{queue: []domain.ClaimedDelivery{claimed("a", 1, 0, domain.TopicPositionLiquidated)}}
		sender := &fakeSender{}
		deliverer(t, f, sender, "sealed")
		eventually(t, "the result", func() bool { return len(f.finished()) == 1 })
		if got := f.finished()[0]; got.State != domain.DeliveryPending || !strings.Contains(got.Error, "decrypt") {
			t.Errorf("recorded %+v", got)
		}
		if len(sender.sent) != 0 {
			t.Errorf("sent %+v", sender.sent)
		}
	})
	t.Run("a kind this build does not send", func(t *testing.T) {
		c := claimed("a", 1, 0, domain.TopicPositionLiquidated)
		c.Destination.Kind = "pigeon"
		f := &fake{queue: []domain.ClaimedDelivery{c}}
		deliverer(t, f, &fakeSender{}, "")
		eventually(t, "the result", func() bool { return len(f.finished()) == 1 })
		if got := f.finished()[0]; got.State != domain.DeliveryPending || !strings.Contains(got.Error, "pigeon") {
			t.Errorf("recorded %+v", got)
		}
	})
}

// A send that hangs holds back nothing but itself, and a stop waits for it and
// records it.
func TestASlowSendHoldsNothingElseBack(t *testing.T) {
	f := &fake{queue: []domain.ClaimedDelivery{claimed("slow", 1, 0, domain.TopicPositionLiquidated)}}
	slow := &fakeSender{block: make(chan struct{})}
	s := New(f, slog.New(slog.DiscardHandler), WithInterval(time.Millisecond), WithDelivery(opened{}, slow))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Run(ctx) }()

	// The passes go on while a send waits.
	eventually(t, "a send under way", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.queue) == 0
	})
	f.mu.Lock()
	passed := f.passed
	f.mu.Unlock()
	eventually(t, "more passes", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.passed > passed+3
	})

	cancel()
	select {
	case <-done:
		t.Fatal("stopped before the send was recorded")
	case <-time.After(20 * time.Millisecond):
	}
	close(slow.block)
	<-done
	if got := f.finished(); len(got) != 1 || got[0].State != domain.DeliveryDelivered {
		t.Errorf("recorded %+v", got)
	}
}

func TestNothingIsSentWithoutASender(t *testing.T) {
	f := &fake{queue: []domain.ClaimedDelivery{claimed("a", 1, 0, domain.TopicPositionLiquidated)}}
	s := New(f, slog.New(slog.DiscardHandler), WithInterval(time.Millisecond))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_ = s.Run(ctx)
	if len(f.queue) != 1 {
		t.Error("claimed with no sender to send it")
	}
}
