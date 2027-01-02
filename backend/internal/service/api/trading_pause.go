package api

// A user's pause of their own trading (issue #398). While it lasts, nothing of
// theirs that opens or increases exposure is sent, which the order guard in
// position-manager enforces (orderguard.RuleTradingPaused). The API refuses such
// a request at once, so that nothing is made of it and the user is told why.
// Closing, reducing, stop-losses, exit rules and added margin go on. Pausing
// touches nobody else, and any signed-in user may do it.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	codeTradingPaused = "trading_paused"
	msgPauseUnread    = "whether your trading is paused cannot be read, so nothing was done"
)

func msgTradingPaused(since time.Time) string {
	return fmt.Sprintf("you paused your trading at %s: nothing that opens or adds to a position is accepted "+
		"until you resume it (gembo trading resume); closing still works", since.UTC().Format(time.RFC3339))
}

// pausedSince is when the user paused their trading, nil when they have not. A
// handler with no guard store, which has no database and so makes no position,
// has no pause to read.
func (h *Handler) pausedSince(ctx context.Context, userID string) (*time.Time, error) {
	if h.guardStore == nil {
		return nil, nil
	}
	at, err := h.guardStore.TradingPause(ctx, userID)
	if err != nil {
		slog.Error("read the trading pause", "user_id", userID, "error", err)
	}
	return at, err
}

// refusePaused answers a request that opens or adds to a position, and returns
// true, when its user has paused their trading or when that cannot be read.
// It is not a refusal of the trade, so no refused deal is kept of it.
func (h *Handler) refusePaused(w http.ResponseWriter, r *http.Request, userID string) bool {
	at, err := h.pausedSince(r.Context(), userID)
	switch {
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "internal", msgPauseUnread)
	case at != nil:
		writeErr(w, http.StatusConflict, codeTradingPaused, msgTradingPaused(*at))
	default:
		return false
	}
	return true
}

// tradingPauseView is a user's pause, and what can open by itself once it is
// over.
type tradingPauseView struct {
	// PausedAt is when the user paused their trading, null when they have not.
	PausedAt *time.Time `json:"paused_at"`
	// WaitingTrades are their armed deals that have not expired, and
	// WaitingEntries their entries by rules that have not ended or expired.
	WaitingTrades  int `json:"waiting_trades"`
	WaitingEntries int `json:"waiting_entries"`
	// OpenPositions are the positions of theirs that hold contracts, which a
	// pause leaves open; null when they cannot be counted.
	OpenPositions *int `json:"open_positions"`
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

func (h *Handler) handleGetTradingPause(w http.ResponseWriter, r *http.Request) {
	h.changeTradingPause(w, r, "read", nil)
}

// handlePauseTrading pauses the user's own trading. Again is safe, and keeps the
// time of the first.
func (h *Handler) handlePauseTrading(w http.ResponseWriter, r *http.Request) {
	h.changeTradingPause(w, r, "paused", func(ctx context.Context, userID string) error {
		return h.guardStore.PauseTrading(ctx, userID)
	})
}

// handleResumeTrading ends it. What was held can then open, which is why a
// browser session needs the browser order switch for it.
func (h *Handler) handleResumeTrading(w http.ResponseWriter, r *http.Request) {
	h.changeTradingPause(w, r, "resumed", func(ctx context.Context, userID string) error {
		return h.guardStore.ResumeTrading(ctx, userID)
	})
}

// changeTradingPause makes change, if there is one, and answers with the user's
// pause as it then is.
func (h *Handler) changeTradingPause(w http.ResponseWriter, r *http.Request, done string,
	change func(context.Context, string) error) {
	if h.guardStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "order_guard_unavailable",
			"the order guard requires a configured database")
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if change != nil {
		if err := change(ctx, au.ID); err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		slog.Warn("trading "+done+" by its user", "user_id", au.ID)
	}
	at, err := h.guardStore.TradingPause(ctx, au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	waiting, err := h.guardStore.WaitingOpens(ctx, au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, tradingPauseView{
		PausedAt: at, WaitingTrades: waiting.Trades, WaitingEntries: waiting.Entries,
		OpenPositions: h.openPositions(ctx, au.ID),
	})
}
