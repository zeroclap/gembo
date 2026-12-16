package api

// A refused POST /v1/deals is kept (issue #215): a failed deal with no position,
// the offer as it was read at the time and a not_sent event that says which check
// refused it, so that "why didn't I enter" has an answer. POST /v1/positions
// keeps nothing, and neither route keeps a request that is wrong in itself: only
// a refusal for what the market or the venues showed, which openRefusal.rule
// marks.
//
// The volume is bounded. The same refusal is kept once a UTC day, and a user has
// at most maxRefusedDealsPerDay of them for a day. A funding one takes about
// 4 KB with its indexes, or 6 KB with another shown offer, so a year of days at
// the cap is about 100 MB, on top of the estimate of #205 for accepted deals.
// Keeping one never changes the answer: past the cap, or when the store fails,
// the refusal is only returned.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
)

const (
	// maxRefusedDealsPerDay is how many refused deals a user has for one UTC day.
	// It is the number of deals a day that the size estimate of #205 is for.
	maxRefusedDealsPerDay = 50
	// maxRefusedRequestBytes is far above the request of a real open. A refused
	// one is not checked as an accepted one is (a symbol nobody lists, say), so a
	// longer one is not kept.
	maxRefusedRequestBytes = 2048
)

// keepRefusal stores the refusal of the open of p as a deal. record is what was
// read of the offer, nil when the open was refused before it was read.
func (h *Handler) keepRefusal(r *http.Request, au authUser, p *domain.Position, echo *offerEcho,
	bounds offerBounds, refused *openRefusal, record *domain.OfferRecord) {
	if refused.rule == "" || h.dealStore == nil {
		return
	}
	// The caller going away does not lose it, and a slow store does not hold the
	// reply for long.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), eventWriteTimeout)
	defer cancel()

	if record == nil {
		// Without bounds the read refuses nothing.
		read, _ := h.offerSnapshot(ctx, p, echo, offerBounds{})
		record = &read
	}
	actor := operatorActor(r, au)
	deal, err := newDeal(p, *record, bounds, actor)
	if err != nil {
		slog.Error("keep a refused open", "symbol", p.Symbol, "error", err)
		return
	}
	if len(deal.Request) > maxRefusedRequestBytes {
		slog.Warn("a refused open is too large to keep", "bytes", len(deal.Request))
		return
	}
	notSent := dealevent.OfDeal(deal, domain.EventNotSent, actor,
		domain.NotSentEvent{What: "open", Rule: refused.rule, Code: refused.code, Detail: refused.message})
	key := refusalKey(notSent.At, deal, refused.code)
	if _, err := h.dealStore.CreateRefusedDeal(ctx, deal, notSent, key, maxRefusedDealsPerDay); err != nil {
		slog.Error("keep a refused open", "symbol", p.Symbol, "code", refused.code, "error", err)
	}
}

// refusalKey says which refusal a refused deal is. The same trade, check, request
// and bounds on one UTC day have one key, whatever the numbers of the message and
// the offer were.
func refusalKey(at time.Time, d *domain.Deal, code string) string {
	sum := sha256.New()
	for _, part := range []string{at.UTC().Format(time.DateOnly), d.OpportunityKey, code, string(d.Request), string(d.Bounds)} {
		sum.Write([]byte(part))
		sum.Write([]byte{0})
	}
	return hex.EncodeToString(sum.Sum(nil))
}
