package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// checkSpreadThresholds refuses a spread position whose target or stop-loss is
// already met, by the rule the spread monitor applies: it would be closed as soon
// as it opened, paying the fees and both bid-ask widths for nothing (issue #61).
// Without usable quotes that cannot be told, so that is refused too. It returns
// nil when the position may be created.
func (h *Handler) checkSpreadThresholds(ctx context.Context, p *domain.Position) *openRefusal {
	if !p.HasSpreadThresholds() {
		return nil
	}
	internal := func(err error) *openRefusal {
		return &openRefusal{status: http.StatusInternalServerError, code: "internal", message: err.Error()}
	}
	refuse := func(code, message string) *openRefusal {
		return &openRefusal{status: http.StatusBadRequest, code: code, message: message, rule: domain.RuleSpreadThreshold}
	}

	long, err := h.store.GetTicker(ctx, p.LongExchangeID, p.Symbol)
	if err != nil {
		return internal(err)
	}
	short, err := h.store.GetTicker(ctx, p.ShortExchangeID, p.Symbol)
	if err != nil {
		return internal(err)
	}
	exitSpread, err := domain.ExitSpreadPct(long, short, time.Now(), h.quality)
	if err != nil {
		return refuse("spread_quotes_unusable", "target and stop-loss cannot be checked: "+err.Error())
	}

	reason, met := p.SpreadCloseReason(exitSpread)
	if !met {
		return nil
	}
	field, value := "target_spread_pct", p.TargetSpreadPct
	if reason == domain.CloseReasonStopLoss {
		field, value = "stop_loss_spread_pct", p.StopLossSpreadPct
	}
	return refuse("spread_threshold_met", fmt.Sprintf(
		"%s %s is already met, so the position would be closed as soon as it opened: "+
			"the spread it can be closed at is %s%% now (short ask - long bid, "+
			"which includes both bid-ask widths)",
		field, value, exitSpread.StringFixed(4)))
}
