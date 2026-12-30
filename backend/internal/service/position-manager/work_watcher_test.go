package positionmanager

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func decNull(s string) decimal.NullDecimal { return decimal.NewNullDecimal(dec(s)) }

// fakeWatchStore is the store of the rule watcher: a state read back is what
// the database would give, and a dedupe key is stored once.
type fakeWatchStore struct {
	watches   map[string][]byte
	distances map[string]domain.RuleWarningDistances
	told      []domain.Notification
	keys      map[string]bool
	fail      error
}

func newFakeWatchStore() *fakeWatchStore {
	return &fakeWatchStore{watches: map[string][]byte{}, distances: map[string]domain.RuleWarningDistances{},
		keys: map[string]bool{}}
}

func (f *fakeWatchStore) ListWorkWatches(_ context.Context, ids []string) ([]domain.WorkWatch, error) {
	var out []domain.WorkWatch
	for _, id := range ids {
		if raw, ok := f.watches[id]; ok {
			var w domain.WorkWatch
			if err := json.Unmarshal(raw, &w); err != nil {
				return nil, err
			}
			out = append(out, w)
		}
	}
	return out, nil
}

func (f *fakeWatchStore) ListRuleWarningDistances(_ context.Context, users []string) (map[string]domain.RuleWarningDistances, error) {
	out := map[string]domain.RuleWarningDistances{}
	for _, u := range users {
		if d, ok := f.distances[u]; ok {
			out[u] = d
		}
	}
	return out, nil
}

func (f *fakeWatchStore) SaveWorkWatch(_ context.Context, w domain.WorkWatch, ns ...domain.Notification) error {
	if f.fail != nil {
		return f.fail
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	f.watches[w.WorkOrderID] = raw
	for _, n := range ns {
		if key := n.UserID + "/" + n.DedupeKey; !f.keys[key] {
			f.keys[key] = true
			f.told = append(f.told, n)
		}
	}
	return nil
}

// watched is a work test with a rule watcher beside it, on a clock of its own.
type watched struct {
	*workTest
	store   *fakeWatchStore
	watcher *ruleWatcher
	quote   func()
}

func newWatched(t *testing.T, edit ...func(*domain.EntryTerms, *domain.ExitTerms)) *watched {
	t.Helper()
	w := &watched{workTest: newWorkTest(t, edit...), store: newFakeWatchStore()}
	w.clock = time.Now()
	w.tr.work.now = func() time.Time { return w.clock }
	w.tr.ruleWatch = w.store
	w.watcher = newRuleWatcher(w.tr)
	w.quote = w.wide
	return w
}

// after lets d pass, with a quote and an evaluation every half a minute as
// there would be, and checks at the end.
func (w *watched) after(d time.Duration) {
	for d > 0 {
		step := min(d, 30*time.Second)
		w.clock, d = w.clock.Add(step), d-step
		w.quote()
		w.tick()
	}
	w.check()
}

func (w *watched) check() { w.watcher.check(context.Background()) }

// told fails the test unless the inbox holds n messages, and returns the last.
func (w *watched) told(n int) domain.Notification {
	w.t.Helper()
	if len(w.store.told) != n {
		w.t.Fatalf("told %d messages, want %d: %+v", len(w.store.told), n, w.store.told)
	}
	if n == 0 {
		return domain.Notification{}
	}
	return w.store.told[n-1]
}

// nearly is quotes at which the entry spread, 0.08 %, is short of the 0.1 % the
// rule waits for.
func (w *watched) nearly() { w.quotes("49999", "50001", "50041", "50043") }

func TestTheWatcherTellsARuleThatIsCloseOnce(t *testing.T) {
	w := newWatched(t)
	w.quote = w.nearly
	w.quote()
	w.check()
	w.told(0) // no distance is set

	w.store.distances[w.work.UserID] = domain.RuleWarningDistances{SpreadPct: decNull("0.05")}
	w.check()
	n := w.told(1)
	if n.Topic != domain.TopicDealRuleClose || n.DealID != w.work.DealID || n.DedupeKey != "work:work-1:entry:close:1:1" ||
		!strings.Contains(n.Body, "spread > 0.1 (now 0.08") {
		t.Errorf("told %+v", n)
	}
	w.after(10 * time.Minute)
	w.told(1)
	if got := w.v.received(); len(got) != 0 {
		t.Errorf("sent %v", got)
	}
}

func TestTheWatcherTellsAHoldThatLasts(t *testing.T) {
	w := newWatched(t)
	state := setGuard(w.tr, openSettings())
	if err := state.SetKillSwitch(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	w.wide()
	w.tick()
	w.check()
	w.told(0)
	w.after(30 * time.Second)
	w.told(0)
	w.after(30 * time.Second)
	n := w.told(1)
	if n.Topic != domain.TopicDealStuck || n.Severity != domain.SeverityWarning ||
		!strings.Contains(n.Body, "kill switch is on") {
		t.Errorf("told %+v", n)
	}
	w.after(20 * time.Minute)
	w.told(1)
	if p := w.position(); p != nil {
		t.Errorf("opened %+v", p)
	}
}

func TestAStaleFeedIsAHoldOfAnEntryByRules(t *testing.T) {
	w := newWatched(t)
	w.tr.feeds = staleFeeds(w.tr.logger)
	w.wide()
	w.tick()
	if w.work.HoldReason != "feed_stale" {
		t.Fatalf("held by %q %s", w.work.HoldReason, w.work.HoldDetail)
	}
	w.after(time.Minute)
	if n := w.told(1); !strings.Contains(n.Body, "position feed is not current") {
		t.Errorf("told %+v", n)
	}
	if got := w.v.received(); len(got) != 0 {
		t.Errorf("sent %v", got)
	}
}

func TestTheWatcherTellsAStopLossThatHasNotClosed(t *testing.T) {
	w := newWatched(t, exitBy("", func(x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "-5")}
		x.StopLossSpreadPct = dec("0.5")
	}))
	w.entered()
	off := openSettings()
	off.Automatic.ExitOrder = false
	setGuard(w.tr, off)
	// Buying the short back now costs 0.8 % more than the long sells for.
	w.quote = func() { w.quotes("49999", "50001", "50399", "50401") }
	w.quote()
	w.tick()
	w.check()
	w.told(0)
	w.after(time.Minute)
	n := w.told(1)
	if n.Topic != domain.TopicDealStuck || n.Severity != domain.SeverityCritical ||
		!strings.HasPrefix(n.Title, "Stop-loss not closed") || !strings.Contains(n.Body, "switch for it is off") ||
		n.PositionID != w.position().ID {
		t.Errorf("told %+v", n)
	}
	w.after(10 * time.Minute)
	w.told(1)
	if p := w.position(); p.Status != domain.PositionStatusOpen {
		t.Errorf("position %s", p.Status)
	}
}

func TestTheWatcherTellsAMaxHoldThatHasNotClosed(t *testing.T) {
	w := newWatched(t, exitBy("", func(x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "-5")}
		x.MaxHoldMs, x.AtMaxHold = 60_000, domain.AtMaxHoldClose
	}))
	w.entered()
	off := openSettings()
	off.Automatic.ExitOrder = false
	setGuard(w.tr, off)
	w.after(2 * time.Minute)
	w.after(time.Minute)
	n := w.told(1)
	if n.Severity != domain.SeverityWarning || !strings.HasPrefix(n.Title, "Max hold not closed") {
		t.Errorf("told %+v", n)
	}
}

func TestTheWatcherTellsRulesThatCannotBeJudged(t *testing.T) {
	w := newWatched(t, func(e *domain.EntryTerms, _ *domain.ExitTerms) {
		e.Rules = []domain.Rule{rule(domain.FigureFundingAPR, domain.OpAbove, "5")}
	})
	w.check()
	w.after(90 * time.Second)
	w.told(0)
	w.after(30 * time.Second)
	n := w.told(1)
	if n.Topic != domain.TopicDealStuck || !strings.Contains(n.Body, "funding_apr is unknown") {
		t.Errorf("told %+v", n)
	}
}

// What was not stored is not taken as told.
func TestTheWatcherTellsAgainWhatItCouldNotStore(t *testing.T) {
	w := newWatched(t)
	w.quote = w.nearly
	w.quote()
	w.store.distances[w.work.UserID] = domain.RuleWarningDistances{SpreadPct: decNull("0.05")}
	w.store.fail = errors.New("down")
	w.check()
	w.told(0)
	w.store.fail = nil
	w.check()
	w.told(1)
}

// The messages of what happened are made from the events: they say what filled,
// of every chunk, and the end of an exit is said once, by the close.
func TestAnEndedEntryAndExitAreSummedUpOnTheTimeline(t *testing.T) {
	w := newWorkTest(t, exitBy("0.004", func(x *domain.ExitTerms) {
		x.Rules = []domain.Rule{rule(domain.FigureSpread, domain.OpAtMost, "0.05")}
	}))
	w.entered()
	w.converged()
	for range 3 {
		w.tick()
	}
	if p := w.position(); p.Status != domain.PositionStatusClosed {
		t.Fatalf("position %s", p.Status)
	}
	var entry, exit *domain.WorkSummary
	for _, e := range w.ps.events {
		switch e.Kind {
		case domain.EventWorkEnded:
			var p domain.WorkEndedEvent
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			if p.Phase != domain.WorkEntry {
				t.Errorf("the exit also says it ended: %s", e.Payload)
			}
			entry = p.Summary
		case domain.EventClosed:
			var p domain.ClosedEvent
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			exit = p.Work
		}
	}
	if entry == nil || !entry.BaseQty.Equal(dec("0.01")) || entry.Chunks != 1 || entry.Rule != 1 ||
		entry.RuleText != "spread > 0.1" || !entry.SpreadPct.Valid {
		t.Errorf("entry %+v", entry)
	}
	if exit == nil || !exit.BaseQty.Equal(dec("0.01")) || exit.Chunks != 3 || exit.Trigger != domain.ChunkByRule ||
		exit.RuleText != "spread <= 0.05" || !exit.SpreadPct.Valid {
		t.Errorf("exit %+v", exit)
	}
}
