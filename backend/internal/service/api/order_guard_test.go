package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// These tests are for issue #66: the api sends no order or margin call itself,
// and it shows the order guard. Halting and resuming are the admin API's.

// fakeSignaler records what is published, to as many listeners as it says.
type fakeSignaler struct {
	listeners int64
	err       error
	published map[string]string     // channel -> payload
	during    func(context.Context) // what happens as a request is published
}

func (f *fakeSignaler) Publish(ctx context.Context, channel string, message interface{}) *goredis.IntCmd {
	if f.published == nil {
		f.published = map[string]string{}
	}
	f.published[channel] = string(message.([]byte))
	if f.during != nil {
		f.during(ctx)
	}
	return goredis.NewIntResult(f.listeners, f.err)
}

// PubSubNumSub counts listeners on position-manager's listening channel only, so
// that asking about any other channel shows.
func (f *fakeSignaler) PubSubNumSub(ctx context.Context, channels ...string) *goredis.MapStringIntCmd {
	cmd := goredis.NewMapStringIntCmd(ctx)
	if f.err != nil {
		cmd.SetErr(f.err)
		return cmd
	}
	counts := map[string]int64{}
	for _, c := range channels {
		if c == rediskey.PositionManagerListening() {
			counts[c] = f.listeners
		}
	}
	cmd.SetVal(counts)
	return cmd
}

// unheard is every way a request does not get to position-manager.
func unheard() map[string]signaler {
	return map[string]signaler{
		"nobody listening": &fakeSignaler{},
		"redis down":       &fakeSignaler{err: errors.New("connection refused")},
		"no redis":         nil,
	}
}

func postMargin(h *Handler, body string) *httptest.ResponseRecorder {
	req := newAuthRequest("POST", "/v1/positions/p1/margin", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSizeAndMarginChangesAreSignalledToPositionManager(t *testing.T) {
	tests := []struct {
		name, channel, want string
		post                func(t *testing.T, h *Handler) *httptest.ResponseRecorder
	}{
		{
			name:    "size",
			channel: rediskey.UserPositionResize("test-user-id"),
			want:    `{"position_id":"p1","action":"increase","delta_base_qty":"0.011"}`,
			post: func(t *testing.T, h *Handler) *httptest.ResponseRecorder {
				return postAdjust(t, h, "increase", "0.011")
			},
		},
		{
			name:    "margin",
			channel: rediskey.UserPositionMargin("test-user-id"),
			want:    `{"position_id":"p1","transfer_id":"transfer-1"}`,
			post: func(_ *testing.T, h *Handler) *httptest.ResponseRecorder {
				return postMargin(h, `{"leg":"short","amount":"12.5"}`)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
			p := openPositionFor(ps)
			signals := &fakeSignaler{listeners: 1}
			h.signals = signals

			rec := tt.post(t, h)

			if rec.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
			}
			if got := signals.published[tt.channel]; got != tt.want {
				t.Errorf("published %q on %s, want %q (all: %v)", got, tt.channel, tt.want, signals.published)
			}
			// Nothing is changed until position-manager has acted.
			if !p.RequestedBaseQty.Equal(dec("0.5")) {
				t.Errorf("requested base qty = %s, want it unchanged", p.RequestedBaseQty)
			}
		})

		for why, signals := range unheard() {
			t.Run(tt.name+" with "+why, func(t *testing.T) {
				h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
				openPositionFor(ps)
				h.signals = signals

				rec := tt.post(t, h)

				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
				}
				if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "position_manager_unavailable" {
					t.Errorf("error = %+v, want position_manager_unavailable", resp.Error)
				}
			})
		}
	}
}

type fakeGuardStore struct {
	kill     domain.KillSwitch
	pnl      decimal.Decimal
	settings json.RawMessage
	at       time.Time
	// waiting is what waits of each user, and waitingErr fails their count.
	waiting    map[string]domain.WaitingOpens
	waitingErr error
	// halt is the record of the halt that holds, when a test states one, and
	// record reads the one the admin API served beside this keeps.
	halt   *domain.PlatformHalt
	record func(context.Context) (*domain.PlatformHalt, error)
}

func (f *fakeGuardStore) CurrentHalt(ctx context.Context) (*domain.PlatformHalt, error) {
	if !f.kill.Halted {
		return nil, nil
	}
	if f.record != nil {
		if h, err := f.record(ctx); h != nil || err != nil {
			return h, err
		}
	}
	if f.halt != nil {
		return f.halt, nil
	}
	return &domain.PlatformHalt{
		Kind: domain.HaltIncident, Message: f.kill.Reason, StartedAt: f.kill.Since, UpdatedAt: f.kill.Since,
	}, nil
}

func (f *fakeGuardStore) WaitingOpens(_ context.Context, userID string) (domain.WaitingOpens, error) {
	if f.waitingErr != nil {
		return domain.WaitingOpens{}, f.waitingErr
	}
	return f.waiting[userID], nil
}

func (f *fakeGuardStore) KillSwitch(context.Context) (domain.KillSwitch, error) { return f.kill, nil }

func (f *fakeGuardStore) HaltByGuard(_ context.Context, detail string) error {
	f.kill = domain.KillSwitch{Halted: true, Reason: detail, Since: time.Now()}
	return nil
}

func (f *fakeGuardStore) AddRealizedPnL(context.Context, domain.RealizedPnL) error { return nil }

func (f *fakeGuardStore) RealizedPnLSince(context.Context, time.Time) (decimal.Decimal, error) {
	return f.pnl, nil
}

func (f *fakeGuardStore) SaveOrderGuardSettings(_ context.Context, s json.RawMessage) error {
	f.settings, f.at = s, time.Now()
	return nil
}

func (f *fakeGuardStore) OrderGuardSettings(context.Context) (json.RawMessage, time.Time, error) {
	return f.settings, f.at, nil
}

func callGuard(h *Handler, method, path, body string) *httptest.ResponseRecorder {
	req := newAuthRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func data[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data T `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	return body.Data
}

func newGuardHandler(gs *fakeGuardStore) (*Handler, *mockPositionStore) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	h.guardStore = gs
	return h, ps
}

func TestOrderGuardState(t *testing.T) {
	gs := &fakeGuardStore{pnl: dec("-4")}
	h, ps := newGuardHandler(gs)
	openPositionFor(ps)

	// Before position-manager has started there are no settings to show.
	got := data[orderGuardState](t, callGuard(h, "GET", "/v1/order-guard", ""))
	if got.Settings != nil || got.SettingsAt != nil {
		t.Errorf("settings %+v at %v, want none", got.Settings, got.SettingsAt)
	}

	settings := orderguard.Settings{Env: "ci", Mode: orderguard.ModeDryRun}
	settings.Caps.MaxLeverage, settings.Caps.MaxOrderNotional = 2, dec("20")
	raw, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := gs.SaveOrderGuardSettings(context.Background(), raw); err != nil {
		t.Fatal(err)
	}

	got = data[orderGuardState](t, callGuard(h, "GET", "/v1/order-guard", ""))
	if got.Settings == nil || got.Settings.Mode != orderguard.ModeDryRun || got.Settings.Caps.MaxLeverage != 2 ||
		!got.Settings.Caps.MaxOrderNotional.Equal(dec("20")) || got.SettingsAt == nil {
		t.Errorf("settings %+v", got.Settings)
	}
	if len(got.MissingCaps) != 4 {
		t.Errorf("missing caps %v, want the four not set", got.MissingCaps)
	}
	if got.Halt != nil {
		t.Errorf("halt %+v, want none", got.Halt)
	}
}

// heldByAll gives the fake world positions and waiting opens of two users. The
// one asking holds two positions that have contracts and has 2 waiting trades
// and 1 entry by rules.
func heldByAll(gs *fakeGuardStore, ps *mockPositionStore) {
	openPositionFor(ps)
	for id, p := range map[string]domain.Position{
		"partly":  {UserID: "test-user-id", Status: domain.PositionStatusPartiallyOpen},
		"closed":  {UserID: "test-user-id", Status: domain.PositionStatusClosed},
		"pending": {UserID: "test-user-id", Status: domain.PositionStatusPending},
		"other-1": {UserID: "someone-else", Status: domain.PositionStatusOpen},
		"other-2": {UserID: "someone-else", Status: domain.PositionStatusOpen},
		"other-3": {UserID: "someone-else", Status: domain.PositionStatusPartiallyOpen},
	} {
		p.ID = id
		ps.positions[id] = &p
	}
	gs.waiting = map[string]domain.WaitingOpens{
		"test-user-id": {Trades: 2, Entries: 1},
		"someone-else": {Trades: 7, Entries: 9},
	}
}

// counts is the part of the reply that holds what the user has under a halt, as
// it is written.
func counts(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	got := data[map[string]json.RawMessage](t, rec)
	out := make([]string, 0, 3)
	for _, field := range []string{"open_positions", "waiting_trades", "waiting_entries"} {
		v, ok := got[field]
		if !ok {
			t.Fatalf("the reply has no %s: %s", field, rec.Body.String())
		}
		out = append(out, string(v))
	}
	return strings.Join(out, " ")
}

// Issue #398: a user is told the halt's kind, message and times, and no note,
// nobody's name, no loss figure and nothing counted over all users. With it,
// they are told what of their own the halt leaves open and keeps waiting (issue
// #406), and nothing of another user's.
func TestOrderGuardTellsAUserTheHaltAndWhatTheyHaveAlone(t *testing.T) {
	since := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	back := since.Add(2 * time.Hour)
	gs := &fakeGuardStore{
		pnl:  dec("-4.321"),
		kill: domain.KillSwitch{Halted: true, Reason: "Back soon.", Since: since},
		halt: &domain.PlatformHalt{
			ID: "halt-1", Kind: domain.HaltMaintenance, Source: domain.HaltByStaff, Message: "Back soon.",
			Note: "the database is moving", ExpectedBack: &back, StartedAt: since, StartedBy: "boss@example.test",
			UpdatedAt: since, UpdatedBy: "boss@example.test",
		},
	}
	h, ps := newGuardHandler(gs)
	heldByAll(gs, ps)

	rec := callGuard(h, "GET", "/v1/order-guard", "")
	got := data[orderGuardState](t, rec)
	want := domain.HaltNotice{Kind: domain.HaltMaintenance, Message: "Back soon.", Since: since, ExpectedBack: &back}
	if got.Halt == nil || got.Halt.Kind != want.Kind || got.Halt.Message != want.Message || !got.Halt.Since.Equal(since) ||
		got.Halt.ExpectedBack == nil || !got.Halt.ExpectedBack.Equal(back) {
		t.Errorf("halt = %+v, want %+v", got.Halt, want)
	}
	if c := counts(t, rec); c != "2 2 1" {
		t.Errorf("open positions, waiting trades, waiting entries = %s, want the user's own 2 2 1", c)
	}
	for _, hidden := range []string{"the database is moving", "boss@example.test", "4.321", "30500", "usage", "realized", "started_by", "note"} {
		if strings.Contains(rec.Body.String(), hidden) {
			t.Errorf("the reply holds %q: %s", hidden, rec.Body.String())
		}
	}
}

// Issue #406: what a user has is counted only while the platform is halted.
func TestOrderGuardCountsNothingWithoutAHalt(t *testing.T) {
	gs := &fakeGuardStore{}
	h, ps := newGuardHandler(gs)
	heldByAll(gs, ps)

	if c := counts(t, callGuard(h, "GET", "/v1/order-guard", "")); c != "null null null" {
		t.Errorf("without a halt = %s, want null null null", c)
	}
}

// failingList is a position store whose list cannot be read.
type failingList struct{ *mockPositionStore }

func (failingList) ListPositions(context.Context, domain.PositionFilter) ([]domain.Position, error) {
	return nil, errors.New("the database is away")
}

// Issue #406: the guard's read is how a user learns of a halt, so a count that
// cannot be made is null and fails nothing.
func TestOrderGuardSaysTheHaltWhenItCannotCount(t *testing.T) {
	for name, tt := range map[string]struct {
		spoil func(*Handler, *fakeGuardStore, *mockPositionStore)
		want  string
	}{
		"nothing waiting can be read": {func(_ *Handler, gs *fakeGuardStore, _ *mockPositionStore) {
			gs.waitingErr = errors.New("the database is away")
		}, "2 null null"},
		"the positions cannot be read": {func(h *Handler, _ *fakeGuardStore, ps *mockPositionStore) {
			h.positionStore = failingList{ps}
		}, "null 2 1"},
		"there is no position store": {func(h *Handler, _ *fakeGuardStore, _ *mockPositionStore) {
			h.positionStore = nil
		}, "null 2 1"},
	} {
		t.Run(name, func(t *testing.T) {
			gs := &fakeGuardStore{kill: domain.KillSwitch{Halted: true, Reason: "Back soon.", Since: time.Now()}}
			h, ps := newGuardHandler(gs)
			heldByAll(gs, ps)
			tt.spoil(h, gs, ps)

			rec := callGuard(h, "GET", "/v1/order-guard", "")
			if got := data[orderGuardState](t, rec); got.Halt == nil || got.Halt.Message != "Back soon." {
				t.Errorf("halt = %+v, want it said all the same", got.Halt)
			}
			if c := counts(t, rec); c != tt.want {
				t.Errorf("counts = %s, want %s", c, tt.want)
			}
		})
	}
}

func TestOrderGuardSaysWhetherPositionManagerListens(t *testing.T) {
	yes, no := true, false
	for name, tt := range map[string]struct {
		signals signaler
		want    *bool
	}{
		"listening":     {&fakeSignaler{listeners: 1}, &yes},
		"not listening": {&fakeSignaler{}, &no},
		"redis down":    {&fakeSignaler{err: errors.New("connection refused")}, nil},
		"no redis":      {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newGuardHandler(&fakeGuardStore{})
			h.signals = tt.signals
			got := data[orderGuardState](t, callGuard(h, "GET", "/v1/order-guard", "")).PositionManagerListening
			switch {
			case tt.want == nil && got != nil:
				t.Errorf("listening = %v, want unknown", *got)
			case tt.want != nil && (got == nil || *got != *tt.want):
				t.Errorf("listening = %v, want %v", got, *tt.want)
			}
		})
	}
}

// Halting and resuming the platform, and deleting the market data, are staff's,
// through the admin API (issues #398, #401): this API does none of it for anyone,
// staff included, from a token or from a browser session, and says what to do
// instead.
func TestThePrivateAPIHaltsResumesAndFlushesForNobody(t *testing.T) {
	f := newSessionFixture(t)
	cookie, token := f.signIn(t), f.login(t)
	instead := map[string]struct{ method, command string }{
		"/v1/order-guard/halt":   {http.MethodPost, "gembo-admin halt"},
		"/v1/order-guard/resume": {http.MethodPost, "gembo-admin resume"},
		"/v1/flush":              {http.MethodDelete, "gembo-admin flush"},
	}
	for _, staff := range []bool{false, true} {
		f.users.usersByID["operator-1"].IsStaff = staff
		for _, halted := range []bool{false, true} {
			f.guard.kill = domain.KillSwitch{Halted: halted}
			for path, want := range instead {
				command := want.command
				for from, rec := range map[string]*httptest.ResponseRecorder{
					"a token":           f.do(want.method, path, token, `{"reason":"x"}`),
					"a browser session": f.request(want.method, path, cookie, appOrigin, `{"reason":"x"}`),
				} {
					if rec.Code != http.StatusForbidden || errorCode(t, rec) != "staff_only" ||
						!strings.Contains(rec.Body.String(), command) {
						t.Errorf("staff %v, %s from %s: status = %d: %s, want 403 staff_only naming %q",
							staff, path, from, rec.Code, rec.Body.String(), command)
					}
				}
				if f.guard.kill.Halted != halted {
					t.Errorf("staff %v, %s: the kill switch changed to %v", staff, path, f.guard.kill.Halted)
				}
			}
		}
	}
}

func TestOrderGuardEndpointsNeedASignedInUserAndADatabase(t *testing.T) {
	calls := [][2]string{
		{"GET", "/v1/order-guard"},
		{"POST", "/v1/order-guard/halt"},
		{"POST", "/v1/order-guard/resume"},
	}
	withStore, _ := newGuardHandler(&fakeGuardStore{})
	without, _ := newSizedHandler("61000", bybitLimits, okxLimits)
	for _, c := range calls {
		rec := httptest.NewRecorder()
		withStore.ServeHTTP(rec, httptest.NewRequest(c[0], c[1], nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: status %d, want 401", c[0], c[1], rec.Code)
		}
		// A refusal to halt or resume needs no database.
		want := http.StatusServiceUnavailable
		if c[0] == http.MethodPost {
			want = http.StatusForbidden
		}
		if rec := callGuard(without, c[0], c[1], ""); rec.Code != want {
			t.Errorf("%s %s without a database: status %d, want %d", c[0], c[1], rec.Code, want)
		}
	}
}
