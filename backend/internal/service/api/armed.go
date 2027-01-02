package api

// Armed entry (issue #216): POST /v1/deals with enter "when" stores a deal that
// waits, with no position and nothing sent, for position-manager to find its
// conditions met and open it. The API evaluates nothing afterwards: it takes the
// request, and refuses one that position-manager should never act on.
//
// An armed deal states, besides the open:
//   - the least edge it waits for: min_net_apr of a funding position,
//     min_net_spread of a spread one;
//   - max_impact_pct, the most the average fill of an order may be from the
//     middle of its book, as the books are read before each order;
//   - expires_at, at most maxArmedFor from now;
//   - optionally min_top_usd and max_offer_age_ms.
//
// Its size is held to both venues' limits now, so that one no venue would take
// is not armed; everything else about the market is position-manager's to judge
// when it enters, and it judges the size again. A refusal to arm is not kept as
// a deal: nothing was refused of an open.

import (
	"context"
	"net/http"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
)

const (
	// maxArmedFor is the longest a deal may wait: nobody watches an automatic
	// open for longer than a day.
	maxArmedFor = 24 * time.Hour
	// maxArmedDealsPerUser bounds what position-manager evaluates.
	maxArmedDealsPerUser = 10
)

const (
	codeInvalidMaxImpact = "invalid_max_impact"
	codeInvalidExpiresAt = "invalid_expires_at"
	codeInvalidMinTop    = "invalid_min_top_usd"
	codeTooManyArmed     = "too_many_armed_deals"
)

// parseExpiry is the time an armed deal stops waiting. It answers the request
// itself when there is none that is taken.
func parseExpiry(w http.ResponseWriter, at *string) (time.Time, bool) {
	bad := func(message string) (time.Time, bool) {
		writeErr(w, http.StatusBadRequest, codeInvalidExpiresAt, message)
		return time.Time{}, false
	}
	if at == nil {
		return bad("expires_at is required: a deal does not wait forever")
	}
	expires, err := time.Parse(time.RFC3339Nano, *at)
	if err != nil {
		return bad("expires_at must be a time, like 2026-12-01T12:00:00Z")
	}
	expires = expires.UTC().Truncate(time.Microsecond) // as the database keeps it
	now := time.Now()
	switch {
	case !expires.After(now):
		return bad("expires_at is not in the future")
	case expires.After(now.Add(maxArmedFor)):
		return bad("expires_at is more than " + maxArmedFor.String() + " from now")
	}
	return expires, true
}

// armDeal stores an armed deal and replies with it.
func (h *Handler) armDeal(w http.ResponseWriter, r *http.Request, au authUser, req enterDealRequest) {
	bad := func(code, message string) { writeErr(w, http.StatusBadRequest, code, message) }
	if h.dealStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "positions_unavailable", "deals require a configured database")
		return
	}
	if h.refusePaused(w, r, au.ID) {
		return
	}
	// What a client showed hours before the entry says nothing of what is acted
	// on, so none is taken.
	if req.Offer != nil {
		bad(codeInvalidOffer, "an armed deal takes no offer: it acts on the one position-manager reads when its conditions are met")
		return
	}
	expires, ok := parseExpiry(w, req.ExpiresAt)
	if !ok {
		return
	}
	var minTop *decimal.Decimal
	if req.MinTopUSD != nil {
		d, err := decimal.NewFromString(*req.MinTopUSD)
		if err != nil || !d.IsPositive() {
			bad(codeInvalidMinTop, "min_top_usd must be a positive number")
			return
		}
		minTop = &d
	}

	p, bounds, ok := h.parseOpen(w, r, au, req.createPositionRequest)
	if !ok {
		return
	}
	bounds.top = minTop
	if bounds.edge == nil {
		name, field := edgeBound(p.ArbitrageType)
		bad(codeInvalidMinEdge, field+" is required: an armed deal waits for the "+name+" to reach it")
		return
	}
	if p.MaxImpactPct.IsZero() {
		bad(codeInvalidMaxImpact, "max_impact_pct is required: an armed deal is opened with nobody watching")
		return
	}

	sizing, err := h.sizeOpen(r.Context(), p.Symbol, p.LongExchangeID, p.ShortExchangeID,
		p.SizeType, p.RequestedSize, p.PortionSize, max(p.StepsTotal, 1))
	if err != nil {
		bad(codeMarketDataUnavailable, "order size cannot be checked: "+err.Error())
		return
	}
	if len(sizing.Violations) > 0 {
		writeOrderSizeRejected(w, sizing.Violations)
		return
	}

	// What the offer is now, for the record; it refuses nothing.
	record, _ := h.offerSnapshot(r.Context(), p, nil, offerBounds{})
	actor := operatorActor(r, au)
	deal, err := newDeal(p, record, bounds, actor)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	deal.ExpiresAt = &expires
	armed := dealevent.OfDeal(deal, domain.EventArmed, actor, domain.ArmedEvent{
		ExpiresAt: expires, Bounds: bounds.dealBounds(p.ArbitrageType), MaxImpactPct: p.MaxImpactPct,
		OfferVersion: record.Version, Absent: record.Absent,
	})
	// A caller that goes away does not leave it unknown whether it was armed for
	// longer than the write takes.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), eventWriteTimeout)
	defer cancel()
	stored, err := h.dealStore.CreateArmedDeal(ctx, deal, armed, maxArmedDealsPerUser)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "create_failed", err.Error())
		return
	}
	if !stored {
		writeErr(w, http.StatusConflict, codeTooManyArmed,
			"the most deals that may wait at once are armed already: cancel one, or wait for one to enter or expire")
		return
	}
	writeJSON(w, http.StatusCreated, response{Data: deal, TS: nowTS()})
}
