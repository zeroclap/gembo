package adminapi

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/zeroclap/gembo/internal/pkg/envelope"
)

// MarketData is the market data Gembo keeps in Redis, which staff may delete.
// It is everybody's: the collectors write it again.
type MarketData interface {
	// FlushAll deletes it and says how many keys went. It keeps the ended tokens
	// and what is each user's own.
	FlushAll(ctx context.Context) (int64, error)
}

// FlushReply is the answer of a flush.
type FlushReply struct {
	DeletedKeys int64 `json:"deleted_keys"`
}

// handleFlush deletes the stored market data (issue #401). It was a route of the
// private API, where any signed-in user could ask it.
func (h *Handler) handleFlush(w http.ResponseWriter, r *http.Request) {
	au := staffFrom(r.Context())
	// Logged before it is done: a flush that fails may have deleted a part.
	slog.Warn("admin api: deleting the market data", "user_id", au.ID)
	deleted, err := h.market.FlushAll(r.Context())
	if err != nil {
		failed(w, "deleting the market data", err)
		return
	}
	slog.Warn("admin api: market data deleted", "user_id", au.ID, "keys", deleted)
	envelope.OK(w, FlushReply{DeletedKeys: deleted})
}
