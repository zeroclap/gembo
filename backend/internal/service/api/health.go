package api

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
)

// healthReadTimeout bounds the reads health makes, so that it answers when
// Redis does not.
const healthReadTimeout = 2 * time.Second

// FundingHistoryStatusReader reads what market-data-collector reports of the
// funding history it stores (issue #169). The Redis store implements it.
type FundingHistoryStatusReader interface {
	// FundingHistoryStatus returns nil when no collector has reported lately.
	FundingHistoryStatus(ctx context.Context, exchangeID string) (*domain.FundingHistoryStatus, error)
}

// WithFundingHistoryStatus has health report how far the funding history of
// each venue has come.
func WithFundingHistoryStatus(r FundingHistoryStatusReader) HandlerOption {
	return func(h *Handler) { h.fundingHistory = r }
}

// healthView is what health serves. Status says that the API answers, and
// nothing about the rest, which never changes it.
type healthView struct {
	Status string `json:"status"`
	// Environment is the GEMBO_ENV this API runs in (issue #275), so that a
	// client says where it is and never infers it from an address. It is no
	// secret: the same word is on the API's logs and on every session.
	Environment config.Env `json:"environment"`
	// FundingHistory has a row for each venue whose funding history is read.
	FundingHistory      []fundingHistoryView `json:"funding_history,omitempty"`
	FundingHistoryError string               `json:"funding_history_error,omitempty"`
}

// fundingHistoryView is one venue's funding history.
type fundingHistoryView struct {
	domain.FundingHistoryStatus
	// Reported is false when no collector has said anything of the venue
	// lately: the counts are then not known.
	Reported bool `json:"reported"`
	// NewestSettlementAgeSeconds is null when no settlement is stored.
	NewestSettlementAgeSeconds *int64 `json:"newest_settlement_age_seconds"`
}

// handleHealth answers that the API is up, and says what the collector reports
// of the funding history.
func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	view := healthView{Status: "ok", Environment: h.environment}
	if h.fundingHistory != nil {
		var err error
		if view.FundingHistory, err = h.fundingHistoryViews(r.Context(), time.Now()); err != nil {
			// Not the error itself: this route needs no sign-in.
			view.FundingHistoryError = "unavailable"
		}
	}
	writeOK(w, view)
}

func (h *Handler) fundingHistoryViews(ctx context.Context, now time.Time) ([]fundingHistoryView, error) {
	ctx, cancel := context.WithTimeout(ctx, healthReadTimeout)
	defer cancel()

	ids := h.registry.IDs()
	slices.Sort(ids)
	var views []fundingHistoryView
	for _, id := range ids {
		exchange, err := h.registry.Get(id)
		if _, reads := exchange.(base.FundingHistoryReader); err != nil || !reads {
			continue
		}
		status, err := h.fundingHistory.FundingHistoryStatus(ctx, id)
		if err != nil {
			return nil, err
		}
		view := fundingHistoryView{FundingHistoryStatus: domain.FundingHistoryStatus{ExchangeID: id}}
		if status != nil {
			view.FundingHistoryStatus, view.Reported = *status, true
			if !status.NewestSettlementAt.IsZero() {
				age := int64(now.Sub(status.NewestSettlementAt) / time.Second)
				view.NewestSettlementAgeSeconds = &age
			}
		}
		views = append(views, view)
	}
	return views, nil
}
