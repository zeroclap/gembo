package api

// The market routes are served by internal/pkg/marketapi, which a public API is
// to mount too (issue #393). What is private about them from outside is added
// here: the token of each request (routes.go), the session check of an open
// socket, and the books, which are read under this API's own budget.

import (
	"context"
	"net/http"

	"github.com/gorilla/websocket"

	"github.com/zeroclap/gembo/internal/pkg/marketapi"
)

// market makes the market handlers from what this handler holds. They keep
// nothing between two requests, so they are made for each.
func (h *Handler) market() *marketapi.Handlers {
	var venues []string
	if h.registry != nil {
		venues = h.registry.IDs()
	}
	return marketapi.New(venues, h.store,
		marketapi.WithQuality(h.quality),
		marketapi.WithBooks(h.books()),
		marketapi.WithFundingHistory(h.paidHistory),
		marketapi.WithFeed(marketapi.Feed{Updates: h.redis, CheckOrigin: h.checkSocketOrigin, Watch: h.watchSocket}),
	)
}

// onMarket serves a route with one of the market handlers.
func (h *Handler) onMarket(serve func(*marketapi.Handlers, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { serve(h.market(), w, r) }
}

// watchSocket ends an open feed when the session it was opened with ends, and
// not when the next request is made, since there is none.
func (h *Handler) watchSocket(ctx context.Context, conn *websocket.Conn, end context.CancelFunc) {
	if au, ok := userFromContext(ctx); ok {
		h.watchSession(ctx, conn, au, end)
	}
}
