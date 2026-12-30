package api

// Deals and their timeline (issue #210). The api records what an operator asks
// for, on the deal of the position, and serves the deals (issue #211) and the
// report over them (issue #212). POST /v1/deals opens a position as a deal, a
// deal that has not entered is cancelled here (issue #214), and a refused one is
// kept (issue #215, refused.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/dealreport"
	"github.com/zeroclap/gembo/internal/pkg/dealtrace"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	// exitReadTimeout bounds what an operator's close reads for its exit
	// snapshot, after position-manager has been asked.
	exitReadTimeout = 100 * time.Millisecond
	// eventWriteTimeout bounds recording an event after a request was passed
	// on, so that a slow database does not hold the reply.
	eventWriteTimeout = 2 * time.Second
)

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// WithDealStore sets the store behind the deal endpoint.
func WithDealStore(ds store.DealStore) HandlerOption {
	return func(h *Handler) { h.dealStore = ds }
}

const (
	codeInvalidEnter    = "invalid_enter"
	codeDealHasPosition = "deal_has_position"
)

// enterDealRequest is the JSON body for POST /v1/deals: how to enter, the open
// itself, and, for an armed deal (enter "when"), until when it waits.
type enterDealRequest struct {
	Enter string `json:"enter"` // domain.EnterNow or domain.EnterWhen
	createPositionRequest
	// Of enter "when" only (issue #216); see armDeal.
	ExpiresAt *string `json:"expires_at"` // RFC 3339; required
	MinTopUSD *string `json:"min_top_usd"`
	// Entry and Exit arm the deal with rules that position-manager enters and
	// exits it by (issue #362); see armWithRules.
	Entry *entryRequest `json:"entry"`
	Exit  *exitRequest  `json:"exit"`
}

// handleEnterDeal enters a deal, at once or once its conditions are met.
//
// With enter "now" (issue #214) it is POST /v1/positions under the name of the
// deal it makes: the same checks, answers and reply, which is the position, with
// its deal_id. A refusal of it is also kept as a deal (issue #215).
//
// With enter "when" (issue #216) it arms a deal; see armDeal.
func (h *Handler) handleEnterDeal(w http.ResponseWriter, r *http.Request) {
	var req enterDealRequest
	au, ok := h.readOpen(w, r, &req)
	if !ok {
		return
	}
	switch req.Enter {
	case domain.EnterNow:
		if req.ExpiresAt != nil {
			writeErr(w, http.StatusBadRequest, codeInvalidExpiresAt, "expires_at is of an armed deal, enter \"when\"")
			return
		}
		if req.MinTopUSD != nil {
			writeErr(w, http.StatusBadRequest, codeInvalidMinTop, "min_top_usd is of an armed deal, enter \"when\"")
			return
		}
		if req.Entry != nil || req.Exit != nil {
			writeErr(w, http.StatusBadRequest, codeInvalidRules,
				"entry and exit rules are of a deal that waits, enter \"when\"; to give a position exit rules, use POST /v1/work-orders")
			return
		}
		h.createPosition(w, r, au, req.createPositionRequest, true)
	case domain.EnterWhen:
		if req.Entry != nil || req.Exit != nil {
			h.armWithRules(w, r, au, req)
			return
		}
		h.armDeal(w, r, au, req)
	default:
		writeErr(w, http.StatusBadRequest, codeInvalidEnter,
			fmt.Sprintf("enter must be %q or %q", domain.EnterNow, domain.EnterWhen))
	}
}

// cancelRefusal is why a deal cannot be cancelled, or "" when it can. A deal
// that has a position is ended through the position.
func cancelRefusal(d domain.Deal) (code, message string) {
	switch {
	case d.State.Waiting():
		return "", ""
	case d.PositionID != "" && !dealtrace.Ended(d.State):
		return codeDealHasPosition, fmt.Sprintf("the deal is %s and has position %s: end it through the position "+
			"(close it, or delete it while it is pending)", d.State, d.PositionID)
	}
	return "invalid_status", fmt.Sprintf("only a proposed or armed deal can be cancelled, and this one is %s", d.State)
}

// handleCancelDeal ends a proposed or armed deal (issue #214). It sends no order
// and signals nobody: the deal never had a position.
func (h *Handler) handleCancelDeal(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireDealStore(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		writeErr(w, http.StatusNotFound, "not_found", "deal not found")
		return
	}
	// read answers the request itself when there is no deal to go on with.
	read := func() (domain.Deal, bool) {
		rec, err := h.dealStore.ReadDeal(r.Context(), au.ID, id)
		switch {
		case err != nil:
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		case rec == nil:
			writeErr(w, http.StatusNotFound, "not_found", "deal not found")
		default:
			return rec.Deal, true
		}
		return domain.Deal{}, false
	}
	d, ok := read()
	if !ok {
		return
	}
	if code, message := cancelRefusal(d); code != "" {
		writeErr(w, http.StatusConflict, code, message)
		return
	}

	cancelled := dealevent.OfDeal(&d, domain.EventCancelled, operatorActor(r, au),
		domain.CancelledEvent{Reason: domain.CancelledBeforeEntry})
	cancelled.At = cancelled.At.Truncate(time.Microsecond) // as the database keeps it
	done, err := h.dealStore.CancelDeal(r.Context(), au.ID, d.ID, cancelled)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if !done {
		// It entered or ended between the read and the cancel.
		if d, ok = read(); !ok {
			return
		}
		code, message := cancelRefusal(d)
		if code == "" {
			code, message = "invalid_status", "the deal changed while it was being cancelled: try again"
		}
		writeErr(w, http.StatusConflict, code, message)
		return
	}
	d.State, d.EndedAt, d.EndReason = domain.DealStateCancelled, &cancelled.At, string(domain.DealStateCancelled)
	writeOK(w, d)
}

// operatorActor is who sent the request. The token's id names the sign-in; the
// token itself is kept nowhere.
func operatorActor(r *http.Request, au authUser) domain.Actor {
	return dealevent.Actor(domain.Actor{
		Kind: domain.ActorOperator, UserID: au.ID, TokenID: au.TokenID, Client: r.UserAgent(),
	})
}

// newDeal is the deal of a position that is about to be stored: what the API
// read of the offer, what the client showed, and the request that accepted it.
func newDeal(p *domain.Position, record domain.OfferRecord, bounds offerBounds, actor domain.Actor) (*domain.Deal, error) {
	request, err := json.Marshal(domain.DealRequest{
		Symbol:         p.Symbol,
		LongExchangeID: p.LongExchangeID, LongCredentialID: p.LongCredentialID,
		ShortExchangeID: p.ShortExchangeID, ShortCredentialID: p.ShortCredentialID,
		SizeType: p.SizeType, RequestedSize: p.RequestedSize, PortionSize: p.PortionSize,
		PriceMin: p.PriceMin, PriceMax: p.PriceMax, MaxImpactPct: p.MaxImpactPct,
		Leverage: p.Leverage, MarginCapital: p.MarginCapital,
		TargetSpreadPct: p.TargetSpreadPct, StopLossSpreadPct: p.StopLossSpreadPct,
		MaxHoldDuration: p.MaxHoldDuration,
	})
	if err != nil {
		return nil, fmt.Errorf("encode the request: %w", err)
	}
	d := &domain.Deal{
		UserID:         p.UserID,
		OpportunityKey: record.Key,
		Strategy:       p.ArbitrageType,
		Origin:         domain.DealOriginOperator,
		OfferAtCreate:  record.Offer,
		OfferShown:     record.Shown,
		OfferDrift:     record.Drift,
		Request:        request,
		CreatedBy:      actor,
	}
	if bounds.given() {
		if d.Bounds, err = json.Marshal(bounds.dealBounds(p.ArbitrageType)); err != nil {
			return nil, fmt.Errorf("encode the bounds: %w", err)
		}
	}
	return d, nil
}

// recordEvents appends events of a request that was passed on. A failure to
// record one does not fail the request: what it asked for has been asked.
func (h *Handler) recordEvents(ctx context.Context, events ...domain.DealEvent) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventWriteTimeout)
	defer cancel()
	if err := h.positionStore.AppendDealEvents(ctx, events...); err != nil {
		slog.Error("record deal events", "position_id", events[0].PositionID, "kind", events[0].Kind, "error", err)
	}
}

// exitSnapshot is what the market showed just after an operator asked for a
// close: the pair's offer and both legs' tickers, by three keyed reads. It
// reads no book, and whatever cannot be read is said to be missing.
func (h *Handler) exitSnapshot(ctx context.Context, p *domain.Position) domain.ExitSnapshot {
	now := time.Now().UTC()
	snap := domain.ExitSnapshot{TakenAt: now, Source: domain.ExitRedisAfterSignal}
	if h.store == nil {
		snap.Source, snap.Unavailable = domain.ExitUnavailable, "no market data store"
		return snap
	}
	ctx, cancel := context.WithTimeout(ctx, exitReadTimeout)
	defer cancel()

	offer := &domain.Offer{
		Schema: domain.OfferSchemaV1,
		Key:    domain.OpportunityKey(p.ArbitrageType, p.Symbol, p.LongExchangeID, p.ShortExchangeID),
		ReadAt: now,
	}
	arb, err := h.arbitrageFor(ctx, p.ArbitrageType, p.Symbol, p.LongExchangeID, p.ShortExchangeID)
	switch {
	case err != nil:
		offer.Absent = domain.OfferLookupFailed
	case arb == nil:
		offer.Absent = domain.OfferGone
	default:
		offer.Arbitrage, offer.Version = arb, arb.Version
	}
	snap.Offer = offer

	var tickers [2]*domain.Ticker
	for i, exchangeID := range []string{p.LongExchangeID, p.ShortExchangeID} {
		ticker, err := h.store.GetTicker(ctx, exchangeID, p.Symbol)
		if err != nil || ticker == nil {
			snap.Unavailable = "no ticker of " + exchangeID
			continue
		}
		tickers[i] = ticker
		if snap.Quotes == nil {
			snap.Quotes = map[string]domain.QuoteTimes{}
		}
		snap.Quotes[exchangeID] = domain.QuoteTimesOf(*ticker)
	}
	if tickers[0] != nil && tickers[1] != nil {
		spread, err := domain.ExitSpreadPct(tickers[0], tickers[1], now, h.quality)
		if err != nil {
			snap.Unavailable = "no exit spread: " + err.Error()
		} else {
			snap.ExitSpreadPct = decimal.NewNullDecimal(spread)
		}
	}
	if snap.Quotes == nil && offer.Arbitrage == nil {
		snap.Source = domain.ExitUnavailable
	}
	return snap
}

// requireDealStore is the store and the user of a read of deals.
func (h *Handler) requireDealStore(w http.ResponseWriter, r *http.Request) (authUser, bool) {
	if h.dealStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "positions_unavailable", "deals require a configured database")
		return authUser{}, false
	}
	return h.currentAuthUser(w, r)
}

// handleGetDeal returns one deal assembled into its phases, with its events
// (issue #211). The id is the deal's or its position's.
func (h *Handler) handleGetDeal(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireDealStore(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		writeErr(w, http.StatusNotFound, "not_found", "deal not found")
		return
	}
	rec, err := h.dealStore.ReadDeal(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if rec == nil {
		writeErr(w, http.StatusNotFound, "not_found", "deal not found")
		return
	}
	writeOK(w, dealtrace.Assemble(*rec))
}

var dealStates = []domain.DealState{
	domain.DealStateProposed, domain.DealStateArmed, domain.DealStateEntering,
	domain.DealStateHeld, domain.DealStateExiting, domain.DealStateClosed,
	domain.DealStateCancelled, domain.DealStateExpired, domain.DealStateFailed,
}

// dealStrategy reads the strategy a list or a report is limited to; "" is both.
func dealStrategy(w http.ResponseWriter, r *http.Request) (domain.ArbitrageType, bool) {
	switch s := domain.ArbitrageType(r.URL.Query().Get("strategy")); s {
	case "", domain.ArbitrageTypeFunding, domain.ArbitrageTypeSpread:
		return s, true
	}
	writeErr(w, http.StatusBadRequest, "invalid_strategy", "strategy must be funding or spread")
	return "", false
}

// handleListDeals lists deals, newest first (issue #211). state (one or more,
// repeated or separated by commas), strategy, and from and to, the UTC days they
// were created in, are optional.
func (h *Handler) handleListDeals(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireDealStore(w, r)
	if !ok {
		return
	}
	days, ok := readDays(w, r)
	if !ok {
		return
	}
	strategy, ok := dealStrategy(w, r)
	if !ok {
		return
	}
	// A not_sent event says why an open was refused.
	filter := domain.DealFilter{Strategy: strategy, From: days.start, Before: days.end,
		EventKinds: []domain.DealEventKind{domain.EventNotSent}}
	for _, value := range r.URL.Query()["state"] {
		for _, name := range strings.Split(value, ",") {
			state := domain.DealState(name)
			if !slices.Contains(dealStates, state) {
				writeErr(w, http.StatusBadRequest, "invalid_state", fmt.Sprintf("state %q is not one of %v", name, dealStates))
				return
			}
			filter.States = append(filter.States, state)
		}
	}
	records, err := h.dealStore.ReadDeals(r.Context(), au.ID, filter)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	deals := make([]domain.DealSummary, len(records))
	for i, rec := range records {
		deals[i] = dealtrace.Summarize(rec)
	}
	writeOK(w, deals)
}

// handleDealReport adds up the deals created in the days from and to, grouped by
// by (issue #212). It reads the stored P&L and computes none.
func (h *Handler) handleDealReport(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireDealStore(w, r)
	if !ok {
		return
	}
	days, ok := readDays(w, r)
	if !ok {
		return
	}
	strategy, ok := dealStrategy(w, r)
	if !ok {
		return
	}
	by := domain.DealReportBy(r.URL.Query().Get("by"))
	if by == "" {
		by = domain.DealsByStrategy
	}
	if !slices.Contains(domain.DealReportDimensions, by) {
		writeErr(w, http.StatusBadRequest, "invalid_by", fmt.Sprintf("by must be one of %v", domain.DealReportDimensions))
		return
	}
	records, err := h.dealStore.ReadDeals(r.Context(), au.ID, domain.DealFilter{
		Strategy: strategy, From: days.start, Before: days.end, EventKinds: dealtrace.EventKinds,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, dealreport.Build(records, dealreport.Options{From: days.from, To: days.to, By: by, Strategy: strategy}))
}
