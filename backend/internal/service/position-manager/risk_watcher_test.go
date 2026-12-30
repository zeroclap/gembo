package positionmanager

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// fakeRiskStore keeps what the watcher told, and drops a notification with a key
// its user has, as the database does.
type fakeRiskStore struct {
	watches map[[2]string]domain.LegWatch
	levels  map[string]domain.LiquidationLevels
	told    []domain.Notification
	keys    map[string]bool
	fail    error
	saves   int
}

func newFakeRiskStore() *fakeRiskStore {
	return &fakeRiskStore{
		watches: map[[2]string]domain.LegWatch{}, levels: map[string]domain.LiquidationLevels{}, keys: map[string]bool{},
	}
}

func (f *fakeRiskStore) ListLegWatches(_ context.Context, ids []string) ([]domain.LegWatch, error) {
	var out []domain.LegWatch
	for _, id := range ids {
		for _, side := range []string{"long", "short"} {
			if w, ok := f.watches[[2]string{id, side}]; ok {
				out = append(out, w)
			}
		}
	}
	return out, nil
}

func (f *fakeRiskStore) ListLiquidationLevels(_ context.Context, users []string) (map[string]domain.LiquidationLevels, error) {
	out := map[string]domain.LiquidationLevels{}
	for _, u := range users {
		if l, ok := f.levels[u]; ok {
			out[u] = l
		}
	}
	return out, nil
}

func (f *fakeRiskStore) SaveLegWatch(_ context.Context, w domain.LegWatch, ns ...domain.Notification) error {
	if f.fail != nil {
		return f.fail
	}
	f.saves++
	f.watches[[2]string{w.PositionID, w.Leg}] = w
	for _, n := range ns {
		if key := n.UserID + " " + n.DedupeKey; !f.keys[key] {
			f.keys[key] = true
			f.told = append(f.told, n)
		}
	}
	return nil
}

// topics is the topic and venue of each thing told, in order.
func (f *fakeRiskStore) topics() []string {
	out := []string{}
	for _, n := range f.told {
		out = append(out, string(n.Topic)+" "+n.Venue)
	}
	return out
}

// risky is a watcher over the fakes, with a clock that a test moves. The
// position it starts with is long on bybit and short on okx, far from
// liquidation on both.
type risky struct {
	t      *testing.T
	ps     *mockPositionStore
	quotes *mockMarketStore
	store  *fakeRiskStore
	w      *riskWatcher
	p      *domain.Position
	clock  time.Time
}

func newRisky(t *testing.T) *risky {
	t.Helper()
	r := &risky{
		t: t, ps: newMockPositionStore(), quotes: newMockMarketStore(), store: newFakeRiskStore(),
		clock: time.Now(),
	}
	r.w = r.watcher()
	r.p = heldPosition(domain.PositionStatusOpen)
	r.p.Leverage, r.p.DealID = 1, "deal-1"
	// Long liquidates at 50, short at 200: 50% and 100% from a price of 100.
	r.p.LongLiquidationPrice, r.p.ShortLiquidationPrice = dec("50"), dec("200")
	r.p.LongMarkPrice, r.p.ShortMarkPrice = dec("100"), dec("100")
	r.read(r.p)
	r.ps.positions[r.p.ID] = r.p
	return r
}

// watcher is one over the same stores, as after a restart.
func (r *risky) watcher() *riskWatcher {
	tr := newTestTrader(r.ps)
	tr.marketStore, tr.risk = r.quotes, r.store
	w := newRiskWatcher(tr)
	w.logger = slog.New(slog.DiscardHandler)
	w.now = func() time.Time { return r.clock }
	return w
}

// read states that the figures of both legs were read now.
func (r *risky) read(p *domain.Position) {
	at := r.clock
	p.LongMarginReadAt, p.ShortMarginReadAt = &at, &at
}

// after moves the clock on, with the figures read again, and checks.
func (r *risky) after(d time.Duration) {
	r.clock = r.clock.Add(d)
	for _, p := range r.ps.positions {
		r.read(p)
	}
	r.w.check(context.Background())
}

func (r *risky) told(want ...string) {
	r.t.Helper()
	if got := r.store.topics(); strings.Join(got, "; ") != strings.Join(want, "; ") {
		r.t.Fatalf("told %q, want %q", got, want)
	}
}

func TestALegNearLiquidationIsToldOnce(t *testing.T) {
	r := newRisky(t)
	r.after(0)
	r.told()
	if r.store.saves != 0 {
		t.Fatalf("%d writes for legs that are far away", r.store.saves)
	}
	r.p.LongMarkPrice = dec("65") // 23.1% from 50
	r.after(time.Second)
	r.told("position.liquidation_near bybit")

	n := r.store.told[0]
	if n.UserID != "test-user-id" || n.PositionID != "pos-1" || n.DealID != "deal-1" || n.Symbol != "BTC/USDT:USDT" ||
		n.Severity != domain.SeverityWarning {
		t.Errorf("notification %+v", n)
	}
	for _, want := range []string{"long leg of BTC/USDT:USDT", "23.1%", "30.0%", "price is 65", "liquidation price 50",
		"gembo positions add-margin pos-1 -leg long -to-distance 35"} {
		if !strings.Contains(n.Title+" "+n.Body, want) {
			t.Errorf("%q is not in %q / %q", want, n.Title, n.Body)
		}
	}
	if !strings.Contains(string(n.Data), `"distance_pct":"23.08"`) || !strings.Contains(string(n.Data), `"level":1`) {
		t.Errorf("data %s", n.Data)
	}

	// Checked again, and after a restart, nothing more is said.
	r.after(time.Second)
	r.w = r.watcher()
	r.after(time.Second)
	r.told("position.liquidation_near bybit")
}

func TestALegThatGetsWorseIsToldAgain(t *testing.T) {
	r := newRisky(t)
	r.p.ShortMarkPrice = dec("160") // 25% to 200
	r.after(0)
	r.p.ShortMarkPrice = dec("180") // 11.1%
	r.after(time.Second)
	r.p.ShortMarkPrice = dec("192") // 4.2%
	r.after(time.Second)
	r.told("position.liquidation_near okx", "position.liquidation_near okx", "position.liquidation_near okx")
	if r.store.told[1].Severity != domain.SeverityCritical || r.store.told[2].Severity != domain.SeverityCritical {
		t.Errorf("severities %s and %s", r.store.told[1].Severity, r.store.told[2].Severity)
	}
}

func TestTheWorseOfTheMarkAndTheQuoteIsJudged(t *testing.T) {
	r := newRisky(t)
	// The mark is far, the ask a short leg would close at is near.
	r.quotes.setTicker("okx", r.p.Symbol, dec("159"), dec("160"))
	r.after(0)
	r.told("position.liquidation_near okx")
}

func TestADangerThatPassedIsSaid(t *testing.T) {
	r := newRisky(t)
	r.p.LongMarkPrice = dec("65")
	r.after(0)
	r.p.LongMarkPrice = dec("100")
	r.after(time.Second)
	r.after(time.Minute)
	r.told("position.liquidation_near bybit")
	r.after(5 * time.Minute)
	r.told("position.liquidation_near bybit", "position.liquidation_clear bybit")
}

func TestEachUserHearsOfTheirOwnAtTheirOwnLevels(t *testing.T) {
	r := newRisky(t)
	other := heldPosition(domain.PositionStatusOpen)
	other.ID, other.UserID, other.Leverage = "pos-2", "other-user", 1
	other.LongLiquidationPrice, other.ShortLiquidationPrice = dec("50"), dec("200")
	other.LongMarkPrice, other.ShortMarkPrice = dec("65"), dec("100")
	r.ps.positions[other.ID] = other
	r.p.LongMarkPrice = dec("65")
	r.store.levels["other-user"] = domain.LiquidationLevels{WarnPct: dec("10"), UrgentPct: dec("5")}
	r.after(0)
	r.told("position.liquidation_near bybit")
	if n := r.store.told[0]; n.UserID != "test-user-id" || n.PositionID != "pos-1" {
		t.Errorf("told %+v", n)
	}
	other.LongMarkPrice = dec("54") // 7.4%
	r.after(time.Second)
	if n := r.store.told[1]; n.UserID != "other-user" || n.PositionID != "pos-2" || !strings.Contains(n.Body, "10.0%") {
		t.Errorf("told %+v", n)
	}
}

func TestAStaleFeedIsToldAfterAGrace(t *testing.T) {
	r := newRisky(t)
	r.after(0)
	old := r.clock
	r.p.LongMarginReadAt = &old
	// The figures stay as they were while the clock moves.
	for range 3 {
		r.clock = r.clock.Add(time.Minute)
		at := r.clock
		r.p.ShortMarginReadAt = &at
		r.w.check(context.Background())
	}
	r.told()
	r.clock = r.clock.Add(time.Minute)
	at := r.clock
	r.p.ShortMarginReadAt = &at
	r.w.check(context.Background())
	r.told("position.risk_unknown bybit")
	if body := r.store.told[0].Body; !strings.Contains(body, "over a minute old") || !strings.Contains(body, "Do not take it for safe") {
		t.Errorf("body %q", body)
	}
	r.after(time.Second)
	r.after(5 * time.Minute)
	r.told("position.risk_unknown bybit", "position.risk_known bybit")
}

func TestALongLegAt1xWithNoLiquidationPriceIsNotTold(t *testing.T) {
	r := newRisky(t)
	r.p.LongLiquidationPrice = decimal.Zero
	r.after(0)
	r.after(time.Hour)
	r.told()

	// A short leg always has one, and so has a long one above 1x.
	r.p.ShortLiquidationPrice = decimal.Zero
	r.p.Leverage = 2
	r.after(0)
	r.after(3 * time.Minute)
	r.told("position.risk_unknown bybit", "position.risk_unknown okx")
}

func TestALegThatHoldsNothingAndOtherPositionsAreNotJudged(t *testing.T) {
	r := newRisky(t)
	r.p.LongMarkPrice, r.p.ShortMarkPrice = dec("51"), dec("199")
	r.p.LongFilledBaseQty = decimal.Zero
	for i, status := range []domain.PositionStatus{
		domain.PositionStatusPending, domain.PositionStatusOpening, domain.PositionStatusClosing,
		domain.PositionStatusClosed, domain.PositionStatusFailed,
	} {
		p := *r.p
		p.ID, p.Status = "other-"+string(rune('a'+i)), status
		p.LongFilledBaseQty = dec("0.1")
		r.ps.positions[p.ID] = &p
	}
	r.after(0)
	r.told("position.liquidation_near okx")

	r.ps.positions["pos-1"].Status = domain.PositionStatusPartiallyOpen
	r.p.ShortMarkPrice = dec("199.5")
	r.after(time.Second)
	r.told("position.liquidation_near okx")
}

func TestACrossLegIsNotToldToAddMargin(t *testing.T) {
	r := newRisky(t)
	r.p.Leverage, r.p.ShortMarginMode = 10, "cross"
	r.p.ShortMarkPrice = dec("160") // 25%: a cross leg keeps the levels
	r.after(0)
	r.told("position.liquidation_near okx")
	body := r.store.told[0].Body
	if strings.Contains(body, "add-margin") || !strings.Contains(body, "gembo positions close pos-1") {
		t.Errorf("body %q", body)
	}
}

func TestALeveragedLegIsToldCloserToLiquidation(t *testing.T) {
	r := newRisky(t)
	r.p.Leverage = 5
	r.p.LongMarkPrice = dec("62") // 19.4%, about where a 5x leg starts
	r.after(0)
	r.told()
	r.p.LongMarkPrice = dec("56") // 10.7%, under 12%
	r.after(time.Second)
	r.told("position.liquidation_near bybit")
	if body := r.store.told[0].Body; !strings.Contains(body, "12.0%") || !strings.Contains(body, "-to-distance 16") {
		t.Errorf("body %q", body)
	}
}

func TestAWarningThatCannotBeStoredIsToldLater(t *testing.T) {
	r := newRisky(t)
	r.p.LongMarkPrice = dec("65")
	r.store.fail = errors.New("the database is down")
	r.after(0)
	r.told()
	r.store.fail = nil
	r.after(time.Second)
	r.told("position.liquidation_near bybit")
}
