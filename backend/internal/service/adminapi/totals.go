package adminapi

// What the order guard's caps are held against, over all users (issue #398). A
// user is never shown these, by the trading API or in a refusal.

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/pkg/envelope"
	"github.com/zeroclap/gembo/internal/pkg/guardusage"
)

// GuardRecords is what the order guard keeps that the totals are read from: the
// day's realized P&L, and the settings position-manager published.
type GuardRecords interface {
	guardusage.Realized
	OrderGuardSettings(ctx context.Context) (json.RawMessage, time.Time, error)
}

// Totals is where the order guard's totals are read.
type Totals struct {
	Records   GuardRecords
	Positions guardusage.Positions
	Prices    guardusage.Prices
}

// GuardView is the order guard's totals over all users, beside what they are
// held against.
type GuardView struct {
	// Settings is what position-manager enforces, as it published it; null until
	// it has started once. It is passed on as stored: this program holds no code
	// of the order guard.
	Settings   json.RawMessage  `json:"settings"`
	SettingsAt *time.Time       `json:"settings_at"`
	Usage      guardusage.Usage `json:"usage"`
}

func (h *Handler) handleGetTotals(w http.ResponseWriter, r *http.Request) {
	usage, err := guardusage.Current(r.Context(), h.totals.Records, h.totals.Positions, h.totals.Prices, h.now())
	if err != nil {
		failed(w, "counting what is in use", err)
		return
	}
	raw, at, err := h.totals.Records.OrderGuardSettings(r.Context())
	if err != nil {
		failed(w, "reading the order guard's settings", err)
		return
	}
	view := GuardView{Usage: usage}
	if !at.IsZero() {
		view.Settings, view.SettingsAt = raw, &at
	}
	envelope.OK(w, view)
}
