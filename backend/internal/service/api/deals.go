package api

// Deals and their timeline (issue #210). The api records what an operator asks
// for, on the deal of the position, and serves one deal with its events.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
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
		b := domain.DealBounds{MaxOfferAgeMs: bounds.age.Milliseconds()}
		if p.ArbitrageType == domain.ArbitrageTypeSpread {
			b.MinNetSpread = bounds.edge
		} else {
			b.MinNetAPR = bounds.edge
		}
		if d.Bounds, err = json.Marshal(b); err != nil {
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

// handleGetDeal returns one deal and its events. The id is the deal's or its
// position's.
func (h *Handler) handleGetDeal(w http.ResponseWriter, r *http.Request) {
	if h.dealStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "positions_unavailable", "deals require a configured database")
		return
	}
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		writeErr(w, http.StatusNotFound, "not_found", "deal not found")
		return
	}
	d, err := h.dealStore.GetDeal(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if d == nil {
		writeErr(w, http.StatusNotFound, "not_found", "deal not found")
		return
	}
	events, err := h.dealStore.ListDealEvents(r.Context(), au.ID, d.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeOK(w, domain.DealDetail{Deal: *d, Events: events})
}
