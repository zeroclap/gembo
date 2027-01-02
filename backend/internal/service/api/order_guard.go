package api

// The api sends no orders: it validates a request and signals position-manager,
// the one process that does, and it shows and sets the order guard's state
// (issue #66).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// signaler is the part of a Redis client that requests are published with, and
// that says who is there to take them.
type signaler interface {
	Publish(ctx context.Context, channel string, message interface{}) *goredis.IntCmd
	PubSubNumSub(ctx context.Context, channels ...string) *goredis.MapStringIntCmd
}

// notDelivered is a request that certainly reached nobody. Any other error from
// askPositionManager leaves open whether the request arrived.
type notDelivered string

func (e notDelivered) Error() string { return string(e) }

// askPositionManager publishes a request. Redis keeps nothing for a subscriber
// that is not there, so with nobody listening the request is lost, and that is
// an error.
func (h *Handler) askPositionManager(ctx context.Context, channel string, payload []byte) error {
	if h.signals == nil {
		return notDelivered("Redis is not configured, so position-manager cannot be asked")
	}
	listeners, err := h.signals.Publish(ctx, channel, payload).Result()
	if err != nil {
		return fmt.Errorf("could not ask position-manager: %w", err)
	}
	if listeners == 0 {
		return notDelivered("position-manager is not running, so nothing was done")
	}
	return nil
}

func writePositionManagerUnavailable(w http.ResponseWriter, message string) {
	writeErr(w, http.StatusServiceUnavailable, "position_manager_unavailable", message)
}

// signalPositionManager asks for a change and answers 202 with the position,
// which is unchanged until position-manager has acted: the result, or the
// refusal, is then on the position and its orders. requested is recorded on the
// deal once the request is passed on; it carries the time it was made.
func (h *Handler) signalPositionManager(w http.ResponseWriter, r *http.Request, channel string, signal any,
	p *domain.Position, requested domain.DealEvent) {
	payload, err := json.Marshal(signal)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if err := h.askPositionManager(r.Context(), channel, payload); err != nil {
		writePositionManagerUnavailable(w, err.Error())
		return
	}
	h.recordEvents(r.Context(), requested)
	writeAccepted(w, p)
}

type orderGuardState struct {
	// Settings is what position-manager enforces; null until it has started once.
	Settings   *orderguard.Settings `json:"settings"`
	SettingsAt *time.Time           `json:"settings_at"`
	// MissingCaps lists the caps that are not set; while any is, nothing that
	// opens or increases exposure is approved.
	MissingCaps []orderguard.Rule `json:"missing_caps,omitempty"`
	KillSwitch  domain.KillSwitch `json:"kill_switch"`
	Usage       orderguard.Usage  `json:"usage"`
	// PositionManagerListening is whether position-manager takes requests now,
	// which SettingsAt, the time it started, does not say. Null when Redis
	// cannot tell.
	PositionManagerListening *bool `json:"position_manager_listening"`
}

// positionManagerListening says whether position-manager is subscribed for
// requests, or nil when that cannot be told.
func (h *Handler) positionManagerListening(ctx context.Context) *bool {
	if h.signals == nil {
		return nil
	}
	channel := rediskey.PositionManagerListening()
	subscribers, err := h.signals.PubSubNumSub(ctx, channel).Result()
	if err != nil {
		slog.Warn("count position-manager subscribers", "error", err)
		return nil
	}
	listening := subscribers[channel] > 0
	return &listening
}

func (h *Handler) requireOrderGuard(w http.ResponseWriter) bool {
	if h.guardStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "order_guard_unavailable",
			"the order guard requires a configured database")
		return false
	}
	return h.requirePositionStore(w)
}

func (h *Handler) orderGuardState(ctx context.Context) (orderGuardState, error) {
	state := orderGuardState{PositionManagerListening: h.positionManagerListening(ctx)}
	raw, at, err := h.guardStore.OrderGuardSettings(ctx)
	if err != nil {
		return state, err
	}
	if !at.IsZero() {
		if err := json.Unmarshal(raw, &state.Settings); err != nil {
			return state, err
		}
		state.SettingsAt = &at
		state.MissingCaps = orderguard.MissingCaps(state.Settings.Caps)
	}
	if state.KillSwitch, err = h.guardStore.KillSwitch(ctx); err != nil {
		return state, err
	}
	state.Usage, err = orderguard.CurrentUsage(ctx, h.guardStore, h.positionStore, h.store, time.Now())
	return state, err
}

// handleGetOrderGuard shows the mode, the kill switch, the caps and how much of
// them is in use.
func (h *Handler) handleGetOrderGuard(w http.ResponseWriter, r *http.Request) {
	if !h.requireOrderGuard(w) {
		return
	}
	state, err := h.orderGuardState(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, state)
}

type haltRequest struct {
	Reason string `json:"reason"`
}

// handleHaltOrderGuard sets the kill switch. The body is optional, so that
// halting needs nothing but the call.
func (h *Handler) handleHaltOrderGuard(w http.ResponseWriter, r *http.Request) {
	var req haltRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	reason := "halted by an operator"
	if text := strings.TrimSpace(req.Reason); text != "" {
		reason += ": " + text
	}
	h.setKillSwitch(w, r, true, reason)
}

const (
	codeResumeNotAllowed = "resume_not_allowed"
	msgResumeNotAllowed  = "your user may not clear the kill switch; the switch is as it was"
)

// handleResumeOrderGuard clears the kill switch. Any user may set it; clearing
// it takes the right to. That is read now and not from the token, so that taking
// the right away holds at once.
func (h *Handler) handleResumeOrderGuard(w http.ResponseWriter, r *http.Request) {
	if !h.requireUserStore(w) {
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}
	u, err := h.userStore.GetUserByID(r.Context(), au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to read the user")
		return
	}
	if u == nil || !u.CanResume {
		slog.Warn("order guard: resume refused", "user_id", au.ID)
		writeErr(w, http.StatusForbidden, codeResumeNotAllowed, msgResumeNotAllowed)
		return
	}
	h.setKillSwitch(w, r, false, "")
}

func (h *Handler) setKillSwitch(w http.ResponseWriter, r *http.Request, halted bool, reason string) {
	if !h.requireOrderGuard(w) {
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}
	if err := h.guardStore.SetKillSwitch(r.Context(), halted, reason); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	slog.Warn("order guard kill switch set", "halted", halted, "reason", reason, "user_id", au.ID)
	ks, err := h.guardStore.KillSwitch(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, ks)
}
