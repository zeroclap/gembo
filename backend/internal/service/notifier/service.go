// Package notifier fills each user's inbox (issue #356, design in #350). It
// reads the deal events that position-manager and the api wrote, stores the
// notifications internal/pkg/notify makes of them, and numbers every
// notification, whoever raised it. It sends nothing and calls no venue.
//
// Everything it knows is in Postgres, and one pass is one transaction, so it can
// be stopped or killed at any moment: what it had not finished is done by the
// next pass, once. While it is down the inbox does not move, and it catches up
// when it runs again.
package notifier

import (
	"context"
	"log/slog"
	"time"

	"github.com/zeroclap/gembo/internal/pkg/notify"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	// interval is how often the database is asked for something to do.
	interval = time.Second
	// batch is the most deal events one pass reads.
	batch = 500
	// heartbeatInterval is how often the heartbeat is stored.
	heartbeatInterval = 5 * time.Second
	// repeatInterval is the least time between two logs of one lasting fault.
	repeatInterval = time.Minute
	// pruneInterval is how often what is too old is removed.
	pruneInterval = time.Hour
)

// keepYears is how long a notification is kept.
const keepYears = 1

// Service is the notifier.
type Service struct {
	store store.NotifierStore
	log   *slog.Logger
	now   func() time.Time

	interval time.Duration

	// When each was last done.
	beat, pruned time.Time
	// When each lasting fault was last logged.
	logged map[string]time.Time
}

// Option changes a Service.
type Option func(*Service)

// WithInterval sets how often the database is asked, for tests.
func WithInterval(d time.Duration) Option { return func(s *Service) { s.interval = d } }

// WithClock sets the clock, for tests.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New returns a notifier over st.
func New(st store.NotifierStore, log *slog.Logger, opts ...Option) *Service {
	s := &Service{store: st, log: log, now: time.Now, interval: interval, logged: map[string]time.Time{}}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Run passes until ctx ends. A pass that fails is tried again: nothing is lost
// while the database cannot be reached.
func (s *Service) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		s.cycle(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// cycle does everything that is due: passes until there is no more to read, then
// the heartbeat and the removal of what is too old.
func (s *Service) cycle(ctx context.Context) {
	for ctx.Err() == nil {
		pass, err := s.store.NotifyPass(ctx, batch, notify.FromEvents)
		if err != nil {
			// No heartbeat either: it says that notifications are being stored.
			s.fault(ctx, "pass", "notifications not stored", "error", err)
			return
		}
		s.report(ctx, pass)
		// A full batch that was stored leaves more to read; one that was not
		// would be read again at once.
		if pass.Events < batch || len(pass.Failed) > 0 {
			break
		}
	}
	now := s.now()
	if now.Sub(s.beat) >= heartbeatInterval {
		status, err := s.store.SaveNotifierStatus(ctx)
		if err != nil {
			s.fault(ctx, "heartbeat", "heartbeat not stored", "error", err)
		} else {
			s.beat = now
			if status.Backlog > 0 {
				s.fault(ctx, "backlog", "deal events are waiting to be read", "backlog", status.Backlog)
			}
		}
	}
	if now.Sub(s.pruned) >= pruneInterval {
		removed, err := s.store.DeleteNotificationsBefore(ctx, now.AddDate(-keepYears, 0, 0))
		if err != nil {
			s.fault(ctx, "prune", "old notifications not removed", "error", err)
			return
		}
		s.pruned = now
		if removed > 0 {
			s.log.Info("old notifications removed", "count", removed)
		}
	}
}

// report logs what a pass did, with the longest time from something happening to
// its notification being stored.
func (s *Service) report(ctx context.Context, pass store.NotifyPass) {
	if len(pass.Stored) > 0 {
		now := s.now()
		var longest time.Duration
		for _, occurred := range pass.Stored {
			longest = max(longest, now.Sub(occurred))
		}
		s.log.Info("notifications stored", "count", len(pass.Stored), "events", pass.Events,
			"max_lag", longest.Round(time.Millisecond).String())
	}
	for _, err := range pass.Failed {
		s.fault(ctx, "store", "a notification could not be stored; its events stay unread", "error", err)
		break // one of them says enough
	}
}

// fault logs a fault that may last, at most once a minute for each kind. A stop
// is not a fault.
func (s *Service) fault(ctx context.Context, kind, message string, args ...any) {
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	if now.Sub(s.logged[kind]) < repeatInterval {
		return
	}
	s.logged[kind] = now
	s.log.Warn(message, args...)
}
