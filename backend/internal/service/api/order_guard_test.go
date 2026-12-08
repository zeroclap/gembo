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
// and it shows, halts and resumes the order guard.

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
			want:    `{"position_id":"p1","leg":"short","amount":"12.5"}`,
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
}

func (f *fakeGuardStore) KillSwitch(context.Context) (domain.KillSwitch, error) { return f.kill, nil }

func (f *fakeGuardStore) SetKillSwitch(_ context.Context, halted bool, reason string) error {
	f.kill = domain.KillSwitch{Halted: halted, Reason: reason}
	if halted {
		f.kill.Since = time.Now()
	}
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
	// 0.5 BTC on each venue at 61000.
	if got.Usage.OpenPositions != 1 || !got.Usage.VenueGrossNotional["okx"].Equal(dec("30500")) ||
		!got.Usage.RealizedPnLToday.Equal(dec("-4")) {
		t.Errorf("usage %+v", got.Usage)
	}
}

func TestOrderGuardHaltAndResume(t *testing.T) {
	gs := &fakeGuardStore{}
	h, _ := newGuardHandler(gs)

	for body, reason := range map[string]string{
		"":                           "halted by an operator",
		`{}`:                         "halted by an operator",
		`{"reason":"  venue down "}`: "halted by an operator: venue down",
	} {
		ks := data[domain.KillSwitch](t, callGuard(h, "POST", "/v1/order-guard/halt", body))
		if !ks.Halted || ks.Reason != reason {
			t.Errorf("halt %q: %+v, want reason %q", body, ks, reason)
		}
		ks = data[domain.KillSwitch](t, callGuard(h, "POST", "/v1/order-guard/resume", ""))
		if ks.Halted || gs.kill.Halted {
			t.Errorf("resume: %+v", ks)
		}
	}

	if rec := callGuard(h, "POST", "/v1/order-guard/halt", "{"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad body: status %d, want 400", rec.Code)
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
		if rec := callGuard(without, c[0], c[1], ""); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s without a database: status %d, want 503", c[0], c[1], rec.Code)
		}
	}
}
