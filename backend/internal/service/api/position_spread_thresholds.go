package api

import (
	"fmt"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// checkSpreadThresholds refuses a spread position whose target or stop-loss is
// already met, by the rule the spread monitor applies: it would be closed as soon
// as it opened, paying the fees and both bid-ask widths for nothing (issue #61).
// Without usable quotes that cannot be told, so that is refused too. It writes
// the refusal and returns false.
func (h *Handler) checkSpreadThresholds(w http.ResponseWriter, r *http.Request, p *domain.Position) bool {
	if !p.HasSpreadThresholds() {
		return true
	}

	long, err := h.store.GetTicker(r.Context(), p.LongExchangeID, p.Symbol)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return false
	}
	short, err := h.store.GetTicker(r.Context(), p.ShortExchangeID, p.Symbol)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return false
	}
	exitSpread, err := domain.ExitSpreadPct(long, short, time.Now(), h.quality)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "spread_quotes_unusable",
			"target and stop-loss cannot be checked: "+err.Error())
		return false
	}

	reason, met := p.SpreadCloseReason(exitSpread)
	if !met {
		return true
	}
	field, value := "target_spread_pct", p.TargetSpreadPct
	if reason == domain.CloseReasonStopLoss {
		field, value = "stop_loss_spread_pct", p.StopLossSpreadPct
	}
	writeErr(w, http.StatusBadRequest, "spread_threshold_met", fmt.Sprintf(
		"%s %s is already met, so the position would be closed as soon as it opened: "+
			"the spread it can be closed at is %s%% now (short ask - long bid, "+
			"which includes both bid-ask widths)",
		field, value, exitSpread.StringFixed(4)))
	return false
}
