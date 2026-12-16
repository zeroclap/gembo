package positionmanager

// How position-manager meets a position feed that is not current (issue #68).
//
// account-data-collector keeps each credential's positions from the venue's
// stream and a REST read, and publishes how recent they are (internal/pkg/
// positionfeed). position-manager's automatic orders are decided from what that
// feed says: the reactor closes or rebalances a leg because an event says the
// other one changed, and the spread monitor closes a position it believes both
// of whose legs are held. When the feed has stopped, nothing arrives and nothing
// is done. When it comes back, or when an event that sat in a queue is handled
// late, what it says may be old. So an automatic order is started only when
// every leg of the position has a feed that is current, and the event that
// triggered it is recent. Anything else is held, and said so in a warning that
// names the venue and the credential and nothing of the account.
//
// What is never held back:
//   - what an operator asks for (the "operator" order path): a manually
//     requested close is how a stale feed is dealt with;
//   - what reconciliation does (the "reconcile" path), which reads the venue
//     itself over REST and has no use for the feed;
//   - the guard's own rules, which are decided there, after this, and never
//     weaker for it.
//
// What a hold costs: a leg whose partner was closed is not auto-closed while its
// own feed, or its partner's, is stale. It stays open and is warned about until
// the feed is back or an operator closes it. The collector repeats a closure for
// a while after it finds it (positionfeed.Config.ClosedFor), so that the
// reaction that was held is made once the feed is current again.

import (
	"context"
	"log/slog"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/positionfeed"
)

const (
	// maxFeedAge is how old a credential's positions, and an event that says
	// what they are, may be for an automatic order to be started on them. The
	// collector reads them over REST every positionfeed.DefaultFloorInterval
	// (15 s), so this lets five reads in a row fail.
	maxFeedAge = 90 * time.Second
	// feedWarnEvery is how often a credential's stale feed is warned about again.
	feedWarnEvery = time.Minute
)

// feedSource says how recent a credential's positions are. ok is false when
// nothing reports for the credential, which is a feed that is not current.
type feedSource interface {
	Heartbeat(ctx context.Context, userID, credentialID string) (h positionfeed.Heartbeat, ok bool, err error)
}

// redisFeed reads the heartbeats that account-data-collector publishes.
type redisFeed struct{ rc goredis.Cmdable }

func (r redisFeed) Heartbeat(ctx context.Context, userID, credentialID string) (positionfeed.Heartbeat, bool, error) {
	return positionfeed.Load(ctx, r.rc, userID, credentialID)
}

// feedGate decides whether an automatic order may be started on a position.
type feedGate struct {
	source feedSource
	maxAge time.Duration
	now    func() time.Time
	logger *slog.Logger

	mu     sync.Mutex
	warned map[string]time.Time // by credential
}

func newFeedGate(source feedSource, maxAge time.Duration, logger *slog.Logger) *feedGate {
	return &feedGate{
		source: source,
		maxAge: maxAge,
		now:    time.Now,
		logger: logger,
		warned: make(map[string]time.Time),
	}
}

// recent reports whether event is recent enough to act on. An event that carries
// no time is of unknown age, and is left to ready: only the collector's own
// events are acted on, and they all carry one. A nil gate cannot tell how old an
// event that carries a time is, and holds it.
func (g *feedGate) recent(event *domain.ExchangePositionEvent) bool {
	if event.Source == domain.PositionEventSourceReconcile || event.Timestamp.IsZero() {
		return true
	}
	if g == nil {
		return false
	}
	age := g.now().Sub(event.Timestamp)
	if age <= g.maxAge {
		return true
	}
	g.warn(event.ExchangeID, event.CredentialID, "event older than "+g.maxAge.String(), "event_age", age.Round(time.Second))
	return false
}

// staleLeg is a leg whose feed is not current. ageMs is how old the feed's
// positions are, null when nothing says.
type staleLeg struct {
	exchangeID, credentialID string
	ageMs                    *int64
}

// ready reports whether every leg of p has a feed that is current.
func (g *feedGate) ready(ctx context.Context, p *domain.Position, path orderguard.Path) bool {
	return len(g.check(ctx, p, path)) == 0
}

// check returns the legs of p whose feed is not current, and warns for each
// credential whose feed is not that the automatic order named by path is held.
// A nil gate holds everything.
func (g *feedGate) check(ctx context.Context, p *domain.Position, path orderguard.Path) []staleLeg {
	legs := []staleLeg{
		{exchangeID: p.LongExchangeID, credentialID: p.LongCredentialID},
		{exchangeID: p.ShortExchangeID, credentialID: p.ShortCredentialID},
	}
	if g == nil {
		return legs
	}
	var stale []staleLeg
	for _, leg := range legs {
		if reason, attrs, age := g.stale(ctx, p.UserID, leg.credentialID); reason != "" {
			g.warn(leg.exchangeID, leg.credentialID, reason, append(attrs, "held", string(path))...)
			leg.ageMs = age
			stale = append(stale, leg)
		}
	}
	return stale
}

// stale says why a credential's feed is not current, and "" when it is, with
// how old its positions are when they are too old.
func (g *feedGate) stale(ctx context.Context, userID, credentialID string) (string, []any, *int64) {
	if credentialID == "" {
		return "the position names no credential, so no feed can be checked", nil, nil
	}
	h, ok, err := g.source.Heartbeat(ctx, userID, credentialID)
	switch {
	case err != nil:
		return "the feed's heartbeat could not be read", []any{"error", err}, nil
	case !ok:
		return "nothing is reporting the feed", nil, nil
	}
	age, read := h.Age(g.now())
	switch {
	case !read:
		return "the feed has read no positions yet", nil, nil
	case age > g.maxAge:
		ms := age.Milliseconds()
		return "the feed's positions are older than " + g.maxAge.String(), []any{"feed_age", age.Round(time.Second)}, &ms
	}
	return "", nil, nil
}

// warn says that an automatic order is held. It names the venue and the
// credential, and why; nothing of the account. A credential is warned about at
// most once per feedWarnEvery: the spread monitor asks every 2 seconds.
func (g *feedGate) warn(exchangeID, credentialID, reason string, attrs ...any) {
	g.mu.Lock()
	last, seen := g.warned[credentialID]
	now := g.now()
	if seen && now.Sub(last) < feedWarnEvery {
		g.mu.Unlock()
		return
	}
	g.warned[credentialID] = now
	g.mu.Unlock()

	g.logger.Warn("position feed is not current: automatic orders are held until it is",
		append([]any{"exchange", exchangeID, "credential_id", credentialID, "reason", reason}, attrs...)...)
}
