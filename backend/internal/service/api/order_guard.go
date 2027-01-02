package api

// The api sends no orders: it validates a request and signals position-manager,
// the one process that does, and it shows the order guard's state (issue #66).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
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

// orderGuardState is what any signed-in user is told of the order guard. It
// holds nothing counted over all users, no note of a halt and nothing of who
// halted: those are staff's, through the admin API (issue #398). What it counts
// is the asking user's own.
type orderGuardState struct {
	// Settings is what position-manager enforces; null until it has started once.
	Settings   *orderguard.Settings `json:"settings"`
	SettingsAt *time.Time           `json:"settings_at"`
	// MissingCaps lists the caps that are not set; while any is, nothing that
	// opens or increases exposure is approved.
	MissingCaps []orderguard.Rule `json:"missing_caps,omitempty"`
	KillSwitch  domain.KillSwitch `json:"kill_switch"`
	// Halt is what users are told of the platform's halt, null while trading is
	// on.
	Halt *domain.HaltNotice `json:"halt"`
	// What the user asking has while the platform is halted, each null while it
	// is not and when it cannot be counted (issue #406). OpenPositions are their
	// positions that hold contracts, which a halt leaves open. WaitingTrades are
	// their armed deals that have not expired, and WaitingEntries their entries
	// by rules that have not ended or expired, which a halt holds.
	OpenPositions  *int `json:"open_positions"`
	WaitingTrades  *int `json:"waiting_trades"`
	WaitingEntries *int `json:"waiting_entries"`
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
	return true
}

func (h *Handler) orderGuardState(ctx context.Context, userID string) (orderGuardState, error) {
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
	halt, err := h.guardStore.CurrentHalt(ctx)
	if err != nil {
		return state, err
	}
	if halt != nil {
		notice := halt.Notice()
		state.Halt = &notice
	}
	if state.KillSwitch.Halted {
		h.countUnderHalt(ctx, userID, &state)
	}
	return state, nil
}

// countUnderHalt fills in what the user has while the platform is halted. A
// count that cannot be made is left null and fails nothing, since this read is
// how a user learns of the halt.
func (h *Handler) countUnderHalt(ctx context.Context, userID string, state *orderGuardState) {
	state.OpenPositions = h.openPositions(ctx, userID)
	waiting, err := h.guardStore.WaitingOpens(ctx, userID)
	if err != nil {
		slog.Warn("count waiting opens", "user_id", userID, "error", err)
		return
	}
	state.WaitingTrades, state.WaitingEntries = &waiting.Trades, &waiting.Entries
}

// openPositions counts the user's positions that hold contracts, or nil when
// that cannot be told. It says nothing about what may be opened or closed.
func (h *Handler) openPositions(ctx context.Context, userID string) *int {
	if h.positionStore == nil {
		return nil
	}
	held, err := h.positionStore.ListPositions(ctx, domain.PositionFilter{
		UserID: userID,
		Status: []domain.PositionStatus{domain.PositionStatusOpen, domain.PositionStatusPartiallyOpen},
	})
	if err != nil {
		slog.Warn("count open positions", "user_id", userID, "error", err)
		return nil
	}
	n := len(held)
	return &n
}

// handleGetOrderGuard shows the mode and the caps and the platform's halt, with
// what the user has while it holds.
func (h *Handler) handleGetOrderGuard(w http.ResponseWriter, r *http.Request) {
	if !h.requireOrderGuard(w) {
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}
	state, err := h.orderGuardState(r.Context(), au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, state)
}

// Halting and resuming the whole platform are staff's, through the admin API
// (issue #398). This API still serves both routes, to refuse them and say whose
// they are.
const (
	codeStaffOnly  = "staff_only"
	msgHaltMoved   = "only staff halt the platform, through the admin API, with gembo-admin halt"
	msgResumeMoved = "only staff resume the platform, through the admin API, with gembo-admin resume"
)

func (h *Handler) handleHaltOrderGuard(w http.ResponseWriter, _ *http.Request) {
	writeErr(w, http.StatusForbidden, codeStaffOnly, msgHaltMoved)
}

func (h *Handler) handleResumeOrderGuard(w http.ResponseWriter, _ *http.Request) {
	writeErr(w, http.StatusForbidden, codeStaffOnly, msgResumeMoved)
}
