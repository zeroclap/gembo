package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// These tests are for issue #95: an open or close request that position-manager
// did not get is an error, and leaves no position waiting for it.

func postClose(h *Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest("POST", "/v1/positions/p1/close", nil))
	return rec
}

// wantUnavailable checks for the 503 and returns its message.
func wantUnavailable(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	resp := decodeResponse(t, rec)
	if resp.Error == nil || resp.Error.Code != "position_manager_unavailable" {
		t.Fatalf("error = %+v, want position_manager_unavailable", resp.Error)
	}
	return resp.Error.Message
}

// breakableStore fails to change or remove a position once broken is set.
type breakableStore struct {
	*mockPositionStore
	broken bool
}

func (s *breakableStore) UpdatePosition(ctx context.Context, p *domain.Position, events ...domain.DealEvent) error {
	if s.broken {
		return errors.New("database down")
	}
	return s.mockPositionStore.UpdatePosition(ctx, p, events...)
}

func (s *breakableStore) ChangePosition(ctx context.Context, userID, id string, change store.PositionChange) (*domain.Position, error) {
	if s.broken {
		return nil, errors.New("database down")
	}
	return s.mockPositionStore.ChangePosition(ctx, userID, id, change)
}

func (s *breakableStore) DeletePosition(ctx context.Context, userID, id string, events ...domain.DealEvent) error {
	if s.broken {
		return errors.New("database down")
	}
	return s.mockPositionStore.DeletePosition(ctx, userID, id, events...)
}

func TestCreatePositionAsksPositionManager(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	signals := &fakeSignaler{listeners: 1}
	h.signals = signals

	rec := postCreate(t, h, qty("0.5"))

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", rec.Code, rec.Body.String())
	}
	id := "pos-" + sizedBTC
	if got := signals.published[rediskey.UserPositionPending("test-user-id")]; got != id {
		t.Errorf("published %q, want %q (all: %v)", got, id, signals.published)
	}
	if p := ps.positions[id]; p == nil || p.Status != domain.PositionStatusPending {
		t.Errorf("stored position = %+v, want pending", p)
	}
}

func TestCreatePositionThatIsNotAskedFor(t *testing.T) {
	for why, signals := range unheard() {
		t.Run(why, func(t *testing.T) {
			h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
			h.signals = signals

			message := wantUnavailable(t, postCreate(t, h, qty("0.5")))

			// With Redis failing the request may have arrived, and removing the
			// position would leave its orders without one.
			if why == "redis down" {
				id := "pos-" + sizedBTC
				if p := ps.positions[id]; p == nil || p.Status != domain.PositionStatusPending {
					t.Fatalf("stored position = %+v, want it kept pending", p)
				}
				if !strings.Contains(message, id) || !strings.Contains(message, "may still be opened") {
					t.Errorf("message %q does not say which position may still be opened", message)
				}
				return
			}
			if n := storedPositions(ps); n != 0 {
				t.Errorf("stored positions = %d, want 0", n)
			}
		})
	}
}

// position-manager closes only a position that is closing, and may read it as
// soon as it is asked.
func TestClosePositionMarksItBeforeAsking(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	p := openPositionFor(ps)
	var whenAsked domain.PositionStatus
	signals := &fakeSignaler{listeners: 1, during: func(context.Context) { whenAsked = p.Status }}
	h.signals = signals

	rec := postClose(h)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := signals.published[rediskey.UserPositionClosing("test-user-id")]; got != "p1" {
		t.Errorf("published %q, want p1 (all: %v)", got, signals.published)
	}
	if whenAsked != domain.PositionStatusClosing || p.Status != domain.PositionStatusClosing {
		t.Errorf("status when asked = %s, after = %s, want closing both times", whenAsked, p.Status)
	}
}

func TestClosePositionThatIsNotAskedForStaysAsItWas(t *testing.T) {
	for _, before := range []domain.PositionStatus{domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen} {
		for why, signals := range unheard() {
			t.Run(string(before)+" with "+why, func(t *testing.T) {
				h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
				openPositionFor(ps).Status = before
				h.signals = signals

				// Asked twice: the second is not told that it is already closing.
				for range 2 {
					message := wantUnavailable(t, postClose(h))
					if got := ps.positions["p1"].Status; got != before {
						t.Fatalf("status = %s, want %s", got, before)
					}
					if why == "redis down" && !strings.Contains(message, "check position p1") {
						t.Errorf("message %q does not say to check the position", message)
					}
				}

				h.signals = &fakeSignaler{listeners: 1}
				if rec := postClose(h); rec.Code != http.StatusOK {
					t.Fatalf("status once it listens = %d, want 200: %s", rec.Code, rec.Body.String())
				}
			})
		}
	}
}

// A position-manager that is starting up does not listen yet, but retries the
// positions that are closing. What it has done is not undone.
func TestClosePositionThatMovedOnIsLeftAlone(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	p := openPositionFor(ps)
	h.signals = &fakeSignaler{during: func(context.Context) { p.Status = domain.PositionStatusClosed }}

	wantUnavailable(t, postClose(h))

	if p.Status != domain.PositionStatusClosed {
		t.Errorf("status = %s, want closed", p.Status)
	}
}

func TestFailureToTakeARequestBackIsReported(t *testing.T) {
	tests := map[string]struct {
		post func(t *testing.T, h *Handler) *httptest.ResponseRecorder
		want string
	}{
		"open": {
			post: func(t *testing.T, h *Handler) *httptest.ResponseRecorder { return postCreate(t, h, qty("0.5")) },
			want: "could not be removed",
		},
		"close": {
			post: func(_ *testing.T, h *Handler) *httptest.ResponseRecorder { return postClose(h) },
			want: "could not be put back",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
			if name == "close" {
				openPositionFor(ps)
			}
			store := &breakableStore{mockPositionStore: ps}
			h.positionStore = store
			h.signals = &fakeSignaler{during: func(context.Context) { store.broken = true }}

			if message := wantUnavailable(t, tt.post(t, h)); !strings.Contains(message, tt.want) {
				t.Errorf("message %q does not contain %q", message, tt.want)
			}
		})
	}
}

// A caller that gives up must not cancel the request half way: that would leave
// a position marked closing with nothing asked to close it.
func TestClosePositionIsAskedForAfterTheCallerHasGone(t *testing.T) {
	h, ps := newSizedHandler("61000", bybitLimits, okxLimits)
	openPositionFor(ps)
	var published error
	h.signals = &fakeSignaler{listeners: 1, during: func(ctx context.Context) { published = ctx.Err() }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	h.ServeHTTP(httptest.NewRecorder(), newAuthRequest("POST", "/v1/positions/p1/close", nil).WithContext(ctx))

	if published != nil {
		t.Errorf("published with a context that is done: %v", published)
	}
}
