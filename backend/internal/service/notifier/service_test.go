package notifier

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
)

// fake records what notifier asks of the store.
type fake struct {
	mu      sync.Mutex
	queue   []domain.ClaimedDelivery // claimed one by one, in order
	results []domain.DeliveryResult
	passes  []store.NotifyPass // answered in order, then empty
	passErr error
	passed  int
	beats   int
	pruned  []time.Time
}

func (f *fake) NotifyPass(context.Context, int, func([]domain.NotifiableEvent) []domain.EventNotification) (store.NotifyPass, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.passed++
	if f.passErr != nil {
		return store.NotifyPass{}, f.passErr
	}
	if len(f.passes) == 0 {
		return store.NotifyPass{}, nil
	}
	p := f.passes[0]
	f.passes = f.passes[1:]
	return p, nil
}

// ClaimDeliveries hands out the queue, one of a destination at a time.
func (f *fake) ClaimDeliveries(_ context.Context, _ time.Duration, limit int) ([]domain.ClaimedDelivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := min(limit, len(f.queue))
	out := f.queue[:n]
	f.queue = f.queue[n:]
	return out, nil
}

func (f *fake) FinishDelivery(_ context.Context, _ domain.ClaimedDelivery, r domain.DeliveryResult) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results = append(f.results, r)
	return true, nil
}

func (f *fake) finished() []domain.DeliveryResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.results)
}

func (f *fake) SaveNotifierStatus(context.Context) (domain.NotifierStatus, error) {
	f.beats++
	return domain.NotifierStatus{}, nil
}

func (f *fake) DeleteNotificationsBefore(_ context.Context, t time.Time) (int, error) {
	f.pruned = append(f.pruned, t)
	return 0, nil
}

func newService(f *fake, clock *time.Time) (*Service, *bytes.Buffer) {
	var out bytes.Buffer
	return New(f, slog.New(slog.NewTextHandler(&out, nil)), WithClock(func() time.Time { return *clock })), &out
}

func TestACycleReadsAllThereIsAndBeatsNowAndThen(t *testing.T) {
	clock := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	f := &fake{passes: []store.NotifyPass{
		{Events: batch, Stored: []time.Time{clock.Add(-3 * time.Second)}}, {Events: batch}, {Events: 1},
	}}
	s, out := newService(f, &clock)

	s.cycle(context.Background())
	if f.passed != 3 || f.beats != 1 || len(f.pruned) != 1 {
		t.Fatalf("%d passes, %d beats, %d removals", f.passed, f.beats, len(f.pruned))
	}
	if want := clock.AddDate(-1, 0, 0); !f.pruned[0].Equal(want) {
		t.Errorf("removed before %v, want %v", f.pruned[0], want)
	}
	if !strings.Contains(out.String(), "max_lag=3s") {
		t.Errorf("log %s", out)
	}

	clock = clock.Add(time.Second)
	s.cycle(context.Background())
	if f.beats != 1 || len(f.pruned) != 1 {
		t.Errorf("a second later: %d beats, %d removals", f.beats, len(f.pruned))
	}
	clock = clock.Add(heartbeatInterval)
	s.cycle(context.Background())
	if f.beats != 2 {
		t.Errorf("after the interval: %d beats", f.beats)
	}
}

// A heartbeat says that notifications are being stored, and a lasting fault is
// logged now and then, not every second.
func TestAFailingPassStoresNoHeartbeat(t *testing.T) {
	clock := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	f := &fake{passErr: errors.New("database away")}
	s, out := newService(f, &clock)
	for range 30 {
		s.cycle(context.Background())
		clock = clock.Add(time.Second)
	}
	if f.beats != 0 || f.passed != 30 {
		t.Errorf("%d beats, %d passes", f.beats, f.passed)
	}
	if n := strings.Count(out.String(), "notifications not stored"); n != 1 {
		t.Errorf("logged %d times", n)
	}
	f.passErr = nil
	s.cycle(context.Background())
	if f.beats != 1 {
		t.Errorf("after it came back: %d beats", f.beats)
	}
}

// Events that cannot be stored are not read again at once, for ever.
func TestAFullBatchThatFailsEndsTheCycle(t *testing.T) {
	clock := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	f := &fake{passes: []store.NotifyPass{{Events: batch, Failed: []error{errors.New("x")}}, {Events: batch}}}
	s, _ := newService(f, &clock)
	s.cycle(context.Background())
	if f.passed != 1 {
		t.Errorf("%d passes", f.passed)
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	clock := time.Now()
	f := &fake{}
	s, out := newService(f, &clock)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("run: %v", err)
	}
	if strings.Contains(out.String(), "level=WARN") {
		t.Errorf("a stop was logged as a fault: %s", out)
	}
}
