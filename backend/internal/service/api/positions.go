package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// requirePositionStore returns true if the position store is available.
// If not, it writes a 503 error and returns false.
func (h *Handler) requirePositionStore(w http.ResponseWriter) bool {
	if h.positionStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "positions_unavailable",
			"position management requires a configured database")
		return false
	}
	return true
}

const codeMarketDataUnavailable = "market_data_unavailable"

// createPositionRequest is the JSON body for POST /v1/positions, and, with
// "enter": "now", for POST /v1/deals.
type createPositionRequest struct {
	Symbol            string `json:"symbol"`
	LongExchangeID    string `json:"long_exchange_id"`
	LongCredentialID  string `json:"long_credential_id"`
	ShortExchangeID   string `json:"short_exchange_id"`
	ShortCredentialID string `json:"short_credential_id"`
	SizeType          string `json:"size_type"`      // "price" or "quantity"
	RequestedSize     string `json:"requested_size"` // total position size
	PortionSize       string `json:"portion_size"`   // size per step (optional; 0 or empty = single-shot)
	PriceMin          string `json:"price_min"`      // min acceptable price (optional)
	PriceMax          string `json:"price_max"`      // max acceptable price (optional)
	// The most, in percent, that the average fill of each order may be from the
	// middle of its book, going in (issue #177); optional. slippage_pct is the
	// older name of the same limit; see parseMaxImpact.
	MaxImpactPct  string `json:"max_impact_pct"`
	SlippagePct   string `json:"slippage_pct"`
	Leverage      int    `json:"leverage"`       // per-position leverage (1, 2, 3, etc.)
	MarginCapital string `json:"margin_capital"` // declared available collateral in USD (optional)

	// Spread arbitrage parameters (optional; spread mode is inferred when target_spread_pct is set).
	// Both thresholds are of the spread the position can be closed at; see domain.ExitSpreadPct.
	TargetSpreadPct   string `json:"target_spread_pct"`    // target convergence spread %
	StopLossSpreadPct string `json:"stop_loss_spread_pct"` // stop-loss spread %
	MaxHoldDuration   int64  `json:"max_hold_duration"`    // max hold time in seconds; 0 = no limit

	// The offer the operator acted on, and the least they accept of it, all
	// optional (issue #209). The bounds are held against the API's own read of
	// the offer, never against the echo; see offerSnapshot. min_net_apr is for a
	// funding position and min_net_spread for a spread one, in percent, and
	// max_offer_age_ms is of the older quote behind the API's read.
	Offer         *offerEcho `json:"offer"`
	MinNetAPR     *string    `json:"min_net_apr"`
	MinNetSpread  *string    `json:"min_net_spread"`
	MaxOfferAgeMs *int64     `json:"max_offer_age_ms"`
}

// handleCreatePosition creates a new position and signals the trader.
func (h *Handler) handleCreatePosition(w http.ResponseWriter, r *http.Request) {
	var req createPositionRequest
	au, ok := h.readOpen(w, r, &req)
	if !ok {
		return
	}
	h.createPosition(w, r, au, req, false)
}

// readOpen is what every route that opens a position does first: it needs its
// stores and the signed-in user, and reads the body into into.
func (h *Handler) readOpen(w http.ResponseWriter, r *http.Request, into any) (authUser, bool) {
	if !h.requirePositionStore(w) {
		return authUser{}, false
	}
	if !h.requireUserStore(w) {
		return authUser{}, false
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return authUser{}, false
	}

	if err := json.NewDecoder(r.Body).Decode(into); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return authUser{}, false
	}
	return au, true
}

// parseOpen checks what a request to open a position says, apart from what the
// market and the venues show, and returns the position it asks for and the
// bounds it sets on the offer. It answers the request itself when it is wrong.
// Opening and arming a deal both start here, so that they take the same requests.
func (h *Handler) parseOpen(w http.ResponseWriter, r *http.Request, au authUser, req createPositionRequest) (*domain.Position, offerBounds, bool) {
	fail := func() (*domain.Position, offerBounds, bool) { return nil, offerBounds{}, false }
	// Validate required fields.
	if req.Symbol == "" || req.LongExchangeID == "" || req.ShortExchangeID == "" || req.LongCredentialID == "" || req.ShortCredentialID == "" {
		writeErr(w, http.StatusBadRequest, "missing_field", "symbol, long_exchange_id, short_exchange_id, long_credential_id, and short_credential_id are required")
		return fail()
	}
	if req.SizeType != string(domain.SizeTypePrice) && req.SizeType != string(domain.SizeTypeQuantity) {
		writeErr(w, http.StatusBadRequest, "invalid_size_type", "size_type must be 'price' or 'quantity'")
		return fail()
	}
	size, err := decimal.NewFromString(req.RequestedSize)
	if err != nil || size.LessThanOrEqual(decimal.Zero) {
		writeErr(w, http.StatusBadRequest, "invalid_size", "requested_size must be a positive number")
		return fail()
	}
	if req.LongExchangeID == req.ShortExchangeID {
		writeErr(w, http.StatusBadRequest, "same_exchange", "long and short exchanges must differ")
		return fail()
	}
	if req.LongCredentialID == req.ShortCredentialID {
		writeErr(w, http.StatusBadRequest, "same_credential", "long and short credentials must differ")
		return fail()
	}

	longCredential, err := h.userStore.GetExchangeCredentialByID(r.Context(), au.ID, req.LongCredentialID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to resolve long credential")
		return fail()
	}
	if longCredential == nil {
		writeErr(w, http.StatusBadRequest, "invalid_credential", "long_credential_id was not found for this user")
		return fail()
	}
	if longCredential.ExchangeID != req.LongExchangeID {
		writeErr(w, http.StatusBadRequest, "invalid_credential_exchange", "long_credential_id exchange does not match long_exchange_id")
		return fail()
	}

	shortCredential, err := h.userStore.GetExchangeCredentialByID(r.Context(), au.ID, req.ShortCredentialID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to resolve short credential")
		return fail()
	}
	if shortCredential == nil {
		writeErr(w, http.StatusBadRequest, "invalid_credential", "short_credential_id was not found for this user")
		return fail()
	}
	if shortCredential.ExchangeID != req.ShortExchangeID {
		writeErr(w, http.StatusBadRequest, "invalid_credential_exchange", "short_credential_id exchange does not match short_exchange_id")
		return fail()
	}

	// Validate leverage. Zero means "use global config fallback".
	if req.Leverage < 0 {
		writeErr(w, http.StatusBadRequest, "invalid_leverage", "leverage must be >= 0 (0 = use global default)")
		return fail()
	}

	// Parse optional stepped execution parameters.
	var portionSize, priceMin, priceMax, marginCapital decimal.Decimal

	if req.PortionSize != "" {
		portionSize, err = decimal.NewFromString(req.PortionSize)
		if err != nil || portionSize.LessThan(decimal.Zero) {
			writeErr(w, http.StatusBadRequest, "invalid_portion_size", "portion_size must be a non-negative number")
			return fail()
		}
		if portionSize.GreaterThan(decimal.Zero) && portionSize.GreaterThan(size) {
			writeErr(w, http.StatusBadRequest, "invalid_portion_size", "portion_size must not exceed requested_size")
			return fail()
		}
	}

	if req.PriceMin != "" {
		priceMin, err = decimal.NewFromString(req.PriceMin)
		if err != nil || priceMin.LessThan(decimal.Zero) {
			writeErr(w, http.StatusBadRequest, "invalid_price_min", "price_min must be a non-negative number")
			return fail()
		}
	}
	if req.PriceMax != "" {
		priceMax, err = decimal.NewFromString(req.PriceMax)
		if err != nil || priceMax.LessThanOrEqual(decimal.Zero) {
			writeErr(w, http.StatusBadRequest, "invalid_price_max", "price_max must be a positive number")
			return fail()
		}
	}
	if !priceMin.IsZero() && !priceMax.IsZero() && priceMin.GreaterThanOrEqual(priceMax) {
		writeErr(w, http.StatusBadRequest, "invalid_price_range", "price_min must be less than price_max")
		return fail()
	}

	maxImpact, err := parseMaxImpact(req.MaxImpactPct, req.SlippagePct)
	if err != nil {
		writeErr(w, http.StatusBadRequest, codeInvalidMaxImpact, err.Error())
		return fail()
	}

	if req.MarginCapital != "" {
		marginCapital, err = decimal.NewFromString(req.MarginCapital)
		if err != nil || marginCapital.LessThan(decimal.Zero) {
			writeErr(w, http.StatusBadRequest, "invalid_margin_capital", "margin_capital must be a non-negative number")
			return fail()
		}
	}

	// A position is a spread one when it names a spread threshold.
	strategy := domain.ArbitrageTypeFunding
	if req.TargetSpreadPct != "" || req.StopLossSpreadPct != "" {
		strategy = domain.ArbitrageTypeSpread
	}
	bounds, refused := parseOfferBounds(req, strategy)
	if refused == nil {
		refused = checkOfferEcho(req.Offer, domain.OpportunityKey(strategy, req.Symbol, req.LongExchangeID, req.ShortExchangeID))
	}
	if refused != nil {
		refused.write(w)
		return fail()
	}

	// Compute steps total: ceil(requested_size / portion_size), the same figure
	// the preflight reports.
	var stepsTotal int
	if portionSize.GreaterThan(decimal.Zero) {
		stepsTotal = openSteps(size, portionSize)
	}

	p := &domain.Position{
		UserID:            au.ID,
		Symbol:            req.Symbol,
		Status:            domain.PositionStatusPending,
		SizeType:          domain.SizeType(req.SizeType),
		RequestedSize:     size,
		ArbitrageType:     strategy,
		PortionSize:       portionSize,
		PriceMin:          priceMin,
		PriceMax:          priceMax,
		MaxImpactPct:      maxImpact,
		Leverage:          req.Leverage,
		MarginCapital:     marginCapital,
		StepsTotal:        stepsTotal,
		LongExchangeID:    req.LongExchangeID,
		LongCredentialID:  req.LongCredentialID,
		ShortExchangeID:   req.ShortExchangeID,
		ShortCredentialID: req.ShortCredentialID,
	}

	if strategy == domain.ArbitrageTypeSpread {
		if req.TargetSpreadPct != "" {
			targetSpread, terr := decimal.NewFromString(req.TargetSpreadPct)
			if terr != nil {
				writeErr(w, http.StatusBadRequest, "invalid_target_spread_pct",
					"target_spread_pct must be a valid number")
				return fail()
			}
			p.TargetSpreadPct = targetSpread
		}
		if req.StopLossSpreadPct != "" {
			slSpread, serr := decimal.NewFromString(req.StopLossSpreadPct)
			if serr != nil {
				writeErr(w, http.StatusBadRequest, "invalid_stop_loss_spread_pct",
					"stop_loss_spread_pct must be a valid number")
				return fail()
			}
			p.StopLossSpreadPct = slSpread
		}
		p.MaxHoldDuration = req.MaxHoldDuration
	}
	return p, bounds, true
}

// createPosition checks an open, stores the position with its deal and asks
// position-manager to open it. It is the one path of both routes that open a
// position, so that they cannot answer differently. keepRefused is the one thing
// they do not share: POST /v1/deals keeps a refused open (issue #215).
func (h *Handler) createPosition(w http.ResponseWriter, r *http.Request, au authUser, req createPositionRequest, keepRefused bool) {
	p, bounds, ok := h.parseOpen(w, r, au, req)
	if !ok {
		return
	}
	size, portionSize, maxImpact, stepsTotal, strategy := p.RequestedSize, p.PortionSize, p.MaxImpactPct, p.StepsTotal, p.ArbitrageType

	// refuse answers an open that is refused for what the market or the venues
	// showed. record is what was read of the offer, nil before it was read.
	refuse := func(refused *openRefusal, record *domain.OfferRecord) {
		if keepRefused {
			h.keepRefusal(r, au, p, req.Offer, bounds, refused, record)
		}
		refused.write(w)
	}

	// Refuse a size that either venue would not take, before a position is made
	// or any order is sent (issue #48). The preflight reports the same answer.
	sizing, err := h.sizeOpen(r.Context(), req.Symbol, req.LongExchangeID, req.ShortExchangeID,
		domain.SizeType(req.SizeType), size, portionSize, max(stepsTotal, 1))
	if err != nil {
		refuse(&openRefusal{status: http.StatusBadRequest, code: codeMarketDataUnavailable, rule: domain.RuleOrderLimits,
			message: "order size cannot be checked: " + err.Error()}, nil)
		return
	}
	if len(sizing.Violations) > 0 {
		refused := orderSizeRefusal(sizing.Violations)
		refused.rule = domain.RuleOrderLimits
		refuse(refused, nil)
		return
	}

	// With a max impact, refuse an order either book would fill beyond it, or one
	// that cannot be checked, before a position is made (issue #177).
	if !maxImpact.IsZero() {
		if refused := h.checkMaxImpact(r.Context(), req, maxImpact, sizing.Orders); refused != nil {
			refuse(refused, nil)
			return
		}
	}

	if strategy == domain.ArbitrageTypeSpread {
		if refused := h.checkSpreadThresholds(r.Context(), p); refused != nil {
			refuse(refused, nil)
			return
		}
	}

	// Keep the opportunity this position is opened on, read last so that what is
	// held against the operator's bounds is as fresh as it can be.
	record, refused := h.offerSnapshot(r.Context(), p, req.Offer, bounds)
	if refused != nil {
		refuse(refused, &record)
		return
	}

	// The deal is made with the position: what was accepted, and by whom.
	actor := operatorActor(r, au)
	deal, err := newDeal(p, record, bounds, actor)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	created := dealevent.New(p, domain.EventCreated, actor,
		domain.CreatedEvent{OfferVersion: record.Version, Absent: record.Absent})

	if err := h.positionStore.CreatePositionWithDeal(r.Context(), deal, p, created); err != nil {
		writeErr(w, http.StatusInternalServerError, "create_failed", err.Error())
		return
	}

	if h.store != nil {
		if lm, lerr := h.store.GetMarket(r.Context(), p.LongExchangeID, p.Symbol); lerr == nil && lm != nil {
			p.LongContractSize = lm.ContractSize
		}
		if sm, serr := h.store.GetMarket(r.Context(), p.ShortExchangeID, p.Symbol); serr == nil && sm != nil {
			p.ShortContractSize = sm.ContractSize
		}
		_ = h.positionStore.UpdatePosition(r.Context(), p)
	}

	// Ask position-manager to open it. A caller that goes away no longer stops
	// anything: what was stored is either asked for or taken back.
	ctx := context.WithoutCancel(r.Context())
	if err := h.askPositionManager(ctx, rediskey.UserPositionPending(au.ID), []byte(p.ID)); err != nil {
		writePositionManagerUnavailable(w, h.withdrawOpen(ctx, p, actor, err))
		return
	}

	writeJSON(w, http.StatusCreated, response{
		Data:  p,
		Error: nil,
		TS:    nowTS(),
	})
}

// checkMaxImpact reads both books and returns why an open with this max impact
// must not be created, nil when it may be.
func (h *Handler) checkMaxImpact(ctx context.Context, req createPositionRequest, limit decimal.Decimal, orders []decimal.Decimal) *openRefusal {
	books, issues, err := h.readPairBooks(ctx, req.Symbol, req.LongExchangeID, req.ShortExchangeID)
	var budget *depthRefused
	if errors.As(err, &budget) {
		return &openRefusal{budget: budget} // a refusal of the request, not of the trade
	}
	var items []openPreflightItem
	if err == nil {
		items, err = preflightDepth{books: books, issues: issues}.limitRefusals(limit, orders)
	}
	if err != nil {
		return &openRefusal{status: http.StatusInternalServerError, code: "internal", message: err.Error()}
	}
	if len(items) == 0 {
		return nil
	}
	code, messages := codeDepthLimit, make([]string, len(items))
	for i, item := range items {
		messages[i] = item.Message
		if item.Code == codeDepthUnavailable {
			code = codeDepthUnavailable
		}
	}
	return &openRefusal{status: http.StatusBadRequest, code: code, rule: domain.RuleDepth, details: items,
		message: "the open is refused for its max impact, no position was created: " + strings.Join(messages, "; ")}
}

// withdrawOpen deals with a stored position whose open request failed, and
// returns what to tell the caller. It is removed only when the request certainly
// reached nobody: removing one that position-manager has would leave its orders
// without a position.
func (h *Handler) withdrawOpen(ctx context.Context, p *domain.Position, actor domain.Actor, cause error) string {
	var lost notDelivered
	if !errors.As(cause, &lost) {
		return fmt.Sprintf("%v; whether it arrived is unknown, so position %s is kept and may still be opened", cause, p.ID)
	}
	cancelled := dealevent.New(p, domain.EventCancelled, actor,
		domain.CancelledEvent{Reason: domain.CancelledNotDelivered})
	if err := h.positionStore.DeletePosition(ctx, p.UserID, p.ID, cancelled); err != nil {
		slog.Error("remove a position that was not asked for", "position_id", p.ID, "error", err)
		return fmt.Sprintf("%v; position %s could not be removed and is still pending", cause, p.ID)
	}
	return cause.Error()
}

// handleListPositions returns positions matching optional status and symbol filters.
func (h *Handler) handleListPositions(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) {
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	f := domain.PositionFilter{
		UserID: au.ID,
		Symbol: r.URL.Query().Get("symbol"),
	}
	if statusParam := r.URL.Query().Get("status"); statusParam != "" {
		for _, s := range strings.Split(statusParam, ",") {
			s = strings.TrimSpace(s)
			if s != "" {
				f.Status = append(f.Status, domain.PositionStatus(s))
			}
		}
	}

	positions, err := h.positionStore.ListPositions(r.Context(), f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	writeOK(w, positions)
}

// handleGetPosition returns a single position by ID, enriched with live data.
func (h *Handler) handleGetPosition(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "position id is required")
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	p, err := h.positionStore.GetPosition(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if p == nil {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return
	}

	writeOK(w, p)
}

// handleClosePosition marks a position for closing and signals the trader. A
// position is left closing only if the signal was delivered.
func (h *Handler) handleClosePosition(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "position id is required")
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	p, err := h.positionStore.GetPosition(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if p == nil {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return
	}

	// Only open or partially_open positions can be closed.
	if p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen {
		writeErr(w, http.StatusConflict, "invalid_status",
			"position must be 'open' or 'partially_open' to close, current: "+string(p.Status))
		return
	}

	// Marked before position-manager is asked: it closes only a position that is
	// closing, and may read it at once. From here a caller that goes away no
	// longer stops anything, so that none is left closing without being asked.
	ctx := context.WithoutCancel(r.Context())
	before := p.Status
	p.Status = domain.PositionStatusClosing
	actor := operatorActor(r, au)
	requested := dealevent.New(p, domain.EventCloseRequested, actor,
		domain.CloseRequestedEvent{Reason: domain.CloseReasonNormal})
	if err := h.positionStore.UpdatePosition(ctx, p, requested); err != nil {
		writeErr(w, http.StatusInternalServerError, "update_failed", err.Error())
		return
	}

	if err := h.askPositionManager(ctx, rediskey.UserPositionClosing(au.ID), []byte(p.ID)); err != nil {
		writePositionManagerUnavailable(w, h.withdrawClose(ctx, au.ID, p.ID, before, actor, err))
		return
	}

	// Read after the close was asked for, so that nothing waits on it.
	h.recordEvents(ctx, dealevent.New(p, domain.EventExitSnapshot, actor, h.exitSnapshot(ctx, p)))

	writeOK(w, p)
}

// withdrawClose puts a position back after a close request that failed, and
// returns what to tell the caller. position-manager skips a close of a position
// that is not closing, so this is safe even when whether the request arrived is
// unknown.
func (h *Handler) withdrawClose(ctx context.Context, userID, id string, before domain.PositionStatus,
	actor domain.Actor, cause error) string {
	// Read again: a position-manager that is starting up retries closing
	// positions before it listens. One it has moved on is left alone.
	p, err := h.positionStore.GetPosition(ctx, userID, id)
	if err == nil && p != nil && p.Status == domain.PositionStatusClosing {
		p.Status = before
		err = h.positionStore.UpdatePosition(ctx, p, dealevent.New(p, domain.EventCloseNotSent, actor,
			domain.ErrorEvent{Error: cause.Error()}))
	}
	if err != nil {
		slog.Error("put back a position after a failed close request", "position_id", id, "error", err)
		return fmt.Sprintf("%v; position %s could not be put back and may still be marked closing", cause, id)
	}
	var lost notDelivered
	if !errors.As(cause, &lost) {
		return fmt.Sprintf("%v; whether it arrived is unknown, so check position %s", cause, id)
	}
	return cause.Error()
}

// handleDeletePosition deletes a pending position.
func (h *Handler) handleDeletePosition(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "position id is required")
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	p, err := h.positionStore.GetPosition(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if p == nil {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return
	}

	if p.Status != domain.PositionStatusPending {
		writeErr(w, http.StatusConflict, "invalid_status",
			"only pending positions can be deleted, current: "+string(p.Status))
		return
	}

	cancelled := dealevent.New(p, domain.EventCancelled, operatorActor(r, au), domain.CancelledEvent{})
	if err := h.positionStore.DeletePosition(r.Context(), au.ID, id, cancelled); err != nil {
		writeErr(w, http.StatusInternalServerError, "delete_failed", err.Error())
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleListPositionOrders returns all orders for a position.
func (h *Handler) handleListPositionOrders(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "position id is required")
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	orders, err := h.positionStore.ListOrdersByPosition(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	writeOK(w, orders)
}

// handleListPositionFunding returns all funding payments for a position.
func (h *Handler) handleListPositionFunding(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "position id is required")
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	payments, err := h.positionStore.ListFundingPayments(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	writeOK(w, payments)
}

// transferMarginRequest is the JSON body for POST /v1/positions/{id}/margin.
type transferMarginRequest struct {
	Leg    string `json:"leg"`    // "long" or "short"
	Amount string `json:"amount"` // decimal string; positive = add, negative = remove
}

type adjustPositionSizeRequest struct {
	Action       string `json:"action"`         // "increase" or "reduce"
	DeltaBaseQty string `json:"delta_base_qty"` // positive decimal in base asset units
}

// handleAdjustPositionSize increases or reduces an open position by base quantity.
func (h *Handler) handleAdjustPositionSize(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) {
		return
	}
	if !h.requireUserStore(w) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "position id is required")
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	p, err := h.positionStore.GetPosition(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if p == nil {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return
	}

	if p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen {
		writeErr(w, http.StatusConflict, "invalid_status",
			"position must be 'open' or 'partially_open' to adjust size, current: "+string(p.Status))
		return
	}

	var req adjustPositionSizeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	if req.Action != "increase" && req.Action != "reduce" {
		writeErr(w, http.StatusBadRequest, "invalid_action", "action must be 'increase' or 'reduce'")
		return
	}

	deltaBaseQty, err := decimal.NewFromString(req.DeltaBaseQty)
	if err != nil || deltaBaseQty.LessThanOrEqual(decimal.Zero) {
		writeErr(w, http.StatusBadRequest, "invalid_delta_base_qty", "delta_base_qty must be a positive decimal number")
		return
	}

	if p.LongContractSize.LessThanOrEqual(decimal.Zero) || p.ShortContractSize.LessThanOrEqual(decimal.Zero) {
		writeErr(w, http.StatusConflict, "invalid_contract_size", "position contract size is not available for one or both legs")
		return
	}

	if req.Action == "reduce" {
		maxReducible := p.LongFilledBaseQty
		if p.ShortFilledBaseQty.LessThan(maxReducible) {
			maxReducible = p.ShortFilledBaseQty
		}
		if deltaBaseQty.GreaterThan(maxReducible) {
			writeErr(w, http.StatusBadRequest, "reduce_exceeds_position", "delta_base_qty exceeds current open base quantity")
			return
		}
	}

	// An increase and a reduction are orders like any other: refuse one that
	// either venue would not take, before the first leg is sent (issue #48).
	violations, err := h.adjustSizeViolations(r.Context(), p, deltaBaseQty)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "market_data_unavailable", "order size cannot be checked: "+err.Error())
		return
	}
	if len(violations) > 0 {
		writeOrderSizeRejected(w, violations)
		return
	}

	longCred, err := h.userStore.GetExchangeCredentialByID(r.Context(), au.ID, p.LongCredentialID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to resolve long credential")
		return
	}
	if longCred == nil {
		writeErr(w, http.StatusBadRequest, "invalid_credential", "long credential not found for this user")
		return
	}
	if longCred.ExchangeID != p.LongExchangeID {
		writeErr(w, http.StatusBadRequest, "invalid_credential_exchange", "long credential exchange does not match long leg exchange")
		return
	}

	shortCred, err := h.userStore.GetExchangeCredentialByID(r.Context(), au.ID, p.ShortCredentialID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to resolve short credential")
		return
	}
	if shortCred == nil {
		writeErr(w, http.StatusBadRequest, "invalid_credential", "short credential not found for this user")
		return
	}
	if shortCred.ExchangeID != p.ShortExchangeID {
		writeErr(w, http.StatusBadRequest, "invalid_credential_exchange", "short credential exchange does not match short leg exchange")
		return
	}

	// position-manager, the one process that sends orders, makes the change.
	requested := dealevent.New(p, domain.EventSizeRequested, operatorActor(r, au),
		domain.SizeEvent{Action: req.Action, BaseQty: deltaBaseQty})
	h.signalPositionManager(w, r, rediskey.UserPositionResize(au.ID), domain.PositionSizeSignal{
		PositionID:   p.ID,
		Action:       req.Action,
		DeltaBaseQty: deltaBaseQty,
	}, p, requested)
}

// writeOrderSizeRejected answers a size that a venue would not take, and says
// which limit failed on which venue.
func writeOrderSizeRejected(w http.ResponseWriter, violations []ordersize.Violation) {
	orderSizeRefusal(violations).write(w)
}

// orderSizeRefusal is the answer to a size that a venue's limits do not allow.
func orderSizeRefusal(violations []ordersize.Violation) *openRefusal {
	return &openRefusal{status: http.StatusBadRequest, code: "order_size_rejected",
		message: "order size rejected, no order was sent: " + ordersize.Describe(violations), details: violationItems(violations)}
}

// adjustSizeViolations checks an increase or a reduction of an open position
// against both venues' limits. The order is converted to contracts with the
// position's contract sizes, so it is checked with them. A venue's price is only
// needed where it states a minimum cost or notional.
func (h *Handler) adjustSizeViolations(ctx context.Context, p *domain.Position, deltaBaseQty decimal.Decimal) ([]ordersize.Violation, error) {
	if h.store == nil {
		return nil, errors.New("market data store is not configured")
	}
	load := func(exchangeID string, contractSize decimal.Decimal) (ordersize.Leg, error) {
		m, err := h.store.GetMarket(ctx, exchangeID, p.Symbol)
		if err != nil {
			return ordersize.Leg{}, fmt.Errorf("load market %s/%s: %w", exchangeID, p.Symbol, err)
		}
		if m == nil {
			return ordersize.Leg{}, fmt.Errorf("market %s/%s not found", exchangeID, p.Symbol)
		}
		t, err := h.store.GetTicker(ctx, exchangeID, p.Symbol)
		if err != nil {
			return ordersize.Leg{}, fmt.Errorf("load ticker %s/%s: %w", exchangeID, p.Symbol, err)
		}
		m.ContractSize = contractSize
		return ordersize.NewLeg(*m, t), nil
	}

	long, err := load(p.LongExchangeID, p.LongContractSize)
	if err != nil {
		return nil, err
	}
	short, err := load(p.ShortExchangeID, p.ShortContractSize)
	if err != nil {
		return nil, err
	}
	return ordersize.Check(deltaBaseQty, long, short), nil
}

// handleTransferMargin adjusts the isolated margin on one leg of an open position.
func (h *Handler) handleTransferMargin(w http.ResponseWriter, r *http.Request) {
	if !h.requirePositionStore(w) {
		return
	}
	if !h.requireUserStore(w) {
		return
	}

	id := r.PathValue("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "missing_id", "position id is required")
		return
	}

	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}

	p, err := h.positionStore.GetPosition(r.Context(), au.ID, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if p == nil {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return
	}

	// Only open or partially-open positions can have margin adjusted.
	if p.Status != domain.PositionStatusOpen && p.Status != domain.PositionStatusPartiallyOpen {
		writeErr(w, http.StatusConflict, "invalid_status",
			"position must be 'open' or 'partially_open' to adjust margin, current: "+string(p.Status))
		return
	}

	var req transferMarginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	if req.Leg != "long" && req.Leg != "short" {
		writeErr(w, http.StatusBadRequest, "invalid_leg", "leg must be 'long' or 'short'")
		return
	}
	amount, err := decimal.NewFromString(req.Amount)
	if err != nil || amount.IsZero() {
		writeErr(w, http.StatusBadRequest, "invalid_amount", "amount must be a non-zero decimal number")
		return
	}

	// Resolve the credential and exchange for the chosen leg.
	var exchangeID, credentialID string
	if req.Leg == "long" {
		exchangeID = p.LongExchangeID
		credentialID = p.LongCredentialID
	} else {
		exchangeID = p.ShortExchangeID
		credentialID = p.ShortCredentialID
	}

	cred, err := h.userStore.GetExchangeCredentialByID(r.Context(), au.ID, credentialID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "failed to resolve credential")
		return
	}
	if cred == nil {
		writeErr(w, http.StatusBadRequest, "invalid_credential", "credential not found for this user")
		return
	}
	if cred.ExchangeID != exchangeID {
		writeErr(w, http.StatusBadRequest, "invalid_credential_exchange", "credential exchange does not match position leg exchange")
		return
	}

	requested := dealevent.New(p, domain.EventMarginRequest, operatorActor(r, au),
		domain.MarginEvent{Leg: req.Leg, Amount: amount})
	h.signalPositionManager(w, r, rediskey.UserPositionMargin(au.ID), domain.PositionMarginSignal{
		PositionID: p.ID,
		Leg:        req.Leg,
		Amount:     amount,
	}, p, requested)
}
