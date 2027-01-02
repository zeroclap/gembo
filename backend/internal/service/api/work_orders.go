package api

// Entry and exit by rules (issue #362). A deal armed with entry rules has a
// work order, which position-manager carries out: it enters in chunks while an
// entry rule holds, and exits by the exit rules. A position that is already
// open can be given exit rules.
//
// The API takes the terms, refuses the ones position-manager should never act
// on, and shows what an order has done and what its conditions read now. It
// decides nothing afterwards: an order is changed here only by an operator.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/dealevent"
	"github.com/zeroclap/gembo/internal/pkg/rulefigures"
	"github.com/zeroclap/gembo/internal/store"
)

const (
	codeInvalidRules     = "invalid_rules"
	codeNotWithRules     = "not_with_rules"
	codeInvalidChunk     = "invalid_chunk_size"
	codeInvalidConfirm   = "invalid_confirm_for"
	codeInvalidStopLoss  = "invalid_stop_loss"
	codeInvalidMaxHold   = "invalid_max_hold"
	codeWorkOrderActive  = "work_order_active"
	codeWorkOrderExists  = "work_order_exists"
	codeWorkOrderEnded   = "work_order_ended"
	codeChunkInFlight    = "chunk_in_flight"
	codeEntryOver        = "entry_over"
	codeNoExitRules      = "no_exit_rules"
	codeHasThresholds    = "position_has_thresholds"
	codeStopLossReached  = "stop_loss_reached"
	codeMaxHoldPassed    = "max_hold_passed"
	codeInvalidWorkSide  = "invalid_side"
	codeWorkNotAvailable = "positions_unavailable"
)

// The sides of a work order that a cancel names.
const (
	cancelEntry = "entry"
	cancelExit  = "exit"
	cancelAll   = "all"
)

// maxHoldLimit bounds a max hold, so that its milliseconds stay a number.
const maxHoldLimit = 10 * 365 * 24 * time.Hour

// WithWorkOrderStore sets where entry and exit orders are kept.
func WithWorkOrderStore(ws store.WorkOrderStore) HandlerOption {
	return func(h *Handler) { h.workStore = ws }
}

// entryRequest are the entry rules of a deal that waits for them.
type entryRequest struct {
	Rules []domain.Rule `json:"rules"`
	// ChunkSize is in the unit of requested_size; left out, the whole size is
	// sent as one chunk.
	ChunkSize string `json:"chunk_size,omitempty"`
	// ConfirmForMs is how long a rule must hold before a chunk; left out,
	// domain.DefaultConfirmFor.
	ConfirmForMs *int64 `json:"confirm_for_ms,omitempty"`
}

// exitRequest are exit rules, with what ends them.
type exitRequest struct {
	Rules []domain.Rule `json:"rules"`
	// ChunkSize is in SizeType's unit; left out, every rule closes all at once.
	ChunkSize    string `json:"chunk_size,omitempty"`
	SizeType     string `json:"size_type,omitempty"`
	ConfirmForMs *int64 `json:"confirm_for_ms,omitempty"`
	// StopLossSpreadPct closes all when the exit spread reaches it; left out,
	// there is none.
	StopLossSpreadPct string `json:"stop_loss_spread_pct,omitempty"`
	// MaxHoldDuration, in seconds, and AtMaxHold are both required: there is no
	// default for how long money stays in a position.
	MaxHoldDuration int64                `json:"max_hold_duration"`
	AtMaxHold       domain.MaxHoldAction `json:"at_max_hold"`
}

// termsError is a refusal of the terms of an order.
type termsError struct{ code, message string }

func (e *termsError) write(w http.ResponseWriter) {
	writeErr(w, http.StatusBadRequest, e.code, e.message)
}

func confirmForMs(ms *int64) (int64, *termsError) {
	if ms == nil {
		return domain.DefaultConfirmFor.Milliseconds(), nil
	}
	if *ms < 0 || *ms > domain.MaxConfirmFor.Milliseconds() {
		return 0, &termsError{codeInvalidConfirm, "confirm_for_ms must be from 0 to " +
			strconv.FormatInt(domain.MaxConfirmFor.Milliseconds(), 10)}
	}
	return *ms, nil
}

// chunkOf is the chunk size a request states, zero when it states none.
func chunkOf(s string) (decimal.Decimal, *termsError) {
	if s == "" {
		return decimal.Zero, nil
	}
	d, err := decimal.NewFromString(s)
	if err != nil || !d.IsPositive() {
		return decimal.Zero, &termsError{codeInvalidChunk, "chunk_size must be a positive number"}
	}
	return d, nil
}

// entryTerms are the terms of an entry request, without what the deal's request
// states: the expiry and the max impact.
func entryTerms(req entryRequest) (*domain.EntryTerms, *termsError) {
	if err := domain.ValidateRules(req.Rules, false); err != nil {
		return nil, &termsError{codeInvalidRules, "entry: " + err.Error()}
	}
	chunk, bad := chunkOf(req.ChunkSize)
	if bad != nil {
		return nil, bad
	}
	confirm, bad := confirmForMs(req.ConfirmForMs)
	if bad != nil {
		return nil, bad
	}
	return &domain.EntryTerms{Rules: req.Rules, ChunkSize: chunk, ConfirmForMs: confirm}, nil
}

// exitTerms are the terms of an exit request. sizeType is the unit of the chunk
// when the request names none.
func exitTerms(req exitRequest, sizeType domain.SizeType) (*domain.ExitTerms, *termsError) {
	if err := domain.ValidateRules(req.Rules, true); err != nil {
		return nil, &termsError{codeInvalidRules, "exit: " + err.Error()}
	}
	terms := &domain.ExitTerms{Rules: req.Rules, SizeType: sizeType, AtMaxHold: req.AtMaxHold}
	var bad *termsError
	if terms.ChunkSize, bad = chunkOf(req.ChunkSize); bad != nil {
		return nil, bad
	}
	switch domain.SizeType(req.SizeType) {
	case "":
	case domain.SizeTypePrice, domain.SizeTypeQuantity:
		terms.SizeType = domain.SizeType(req.SizeType)
	default:
		return nil, &termsError{codeInvalidChunk, "size_type must be 'price' or 'quantity'"}
	}
	if terms.ConfirmForMs, bad = confirmForMs(req.ConfirmForMs); bad != nil {
		return nil, bad
	}
	if req.StopLossSpreadPct != "" {
		d, err := decimal.NewFromString(req.StopLossSpreadPct)
		if err != nil || !d.IsPositive() {
			return nil, &termsError{codeInvalidStopLoss, "stop_loss_spread_pct must be a positive number"}
		}
		terms.StopLossSpreadPct = d
	}
	switch {
	case req.MaxHoldDuration <= 0 || req.MaxHoldDuration > int64(maxHoldLimit/time.Second):
		return nil, &termsError{codeInvalidMaxHold, "max_hold_duration, in seconds, is required with exit rules"}
	case req.AtMaxHold != domain.AtMaxHoldClose && req.AtMaxHold != domain.AtMaxHoldKeep:
		return nil, &termsError{codeInvalidMaxHold,
			fmt.Sprintf("at_max_hold is required with exit rules: %q or %q", domain.AtMaxHoldClose, domain.AtMaxHoldKeep)}
	}
	terms.MaxHoldMs = req.MaxHoldDuration * 1000
	return terms, nil
}

// checkOrderSize holds one order of the pair to both venues' limits. what names
// it in the refusal. It answers the request itself when the order does not fit.
func (h *Handler) checkOrderSize(w http.ResponseWriter, r *http.Request, what, symbol, longID, shortID string,
	sizeType domain.SizeType, size decimal.Decimal) (*openSizing, bool) {
	sizing, err := h.sizeOpen(r.Context(), symbol, longID, shortID, sizeType, size, decimal.Zero, 1)
	if err != nil {
		writeErr(w, http.StatusBadRequest, codeMarketDataUnavailable, "order size cannot be checked: "+err.Error())
		return nil, false
	}
	if len(sizing.Violations) > 0 {
		refused := orderSizeRefusal(sizing.Violations)
		refused.message = what + ": " + refused.message
		refused.write(w)
		return nil, false
	}
	return sizing, true
}

// armedRulesView is the reply to arming a deal with rules: the deal, its work
// order and what the operator should know about the terms.
type armedRulesView struct {
	*domain.Deal
	WorkOrder workOrderView `json:"work_order"`
	Warnings  []string      `json:"warnings"`
}

// armWithRules stores an armed deal with its entry and exit rules.
func (h *Handler) armWithRules(w http.ResponseWriter, r *http.Request, au authUser, req enterDealRequest) {
	bad := func(code, message string) { writeErr(w, http.StatusBadRequest, code, message) }
	if h.dealStore == nil || h.workStore == nil {
		writeErr(w, http.StatusServiceUnavailable, codeWorkNotAvailable, "deals require a configured database")
		return
	}
	if h.refusePaused(w, r, au.ID) {
		return
	}
	if req.Entry == nil {
		bad(codeInvalidRules, "exit rules go with entry rules; to give an open position exit rules, use POST /v1/work-orders")
		return
	}
	for name, given := range map[string]bool{
		"offer": req.Offer != nil, "min_net_apr": req.MinNetAPR != nil, "min_net_spread": req.MinNetSpread != nil,
		"max_offer_age_ms": req.MaxOfferAgeMs != nil, "min_top_usd": req.MinTopUSD != nil,
		"portion_size": req.PortionSize != "", "price_min": req.PriceMin != "", "price_max": req.PriceMax != "",
		"target_spread_pct": req.TargetSpreadPct != "", "stop_loss_spread_pct": req.StopLossSpreadPct != "",
		"max_hold_duration": req.MaxHoldDuration != 0,
	} {
		if given {
			bad(codeNotWithRules, name+" is not taken with entry rules: state it as a rule, or in the exit block")
			return
		}
	}
	expires, ok := parseExpiry(w, req.ExpiresAt)
	if !ok {
		return
	}
	entry, badTerms := entryTerms(*req.Entry)
	if badTerms != nil {
		badTerms.write(w)
		return
	}

	p, _, ok := h.parseOpen(w, r, au, req.createPositionRequest)
	if !ok {
		return
	}
	if p.MaxImpactPct.IsZero() {
		bad(codeInvalidMaxImpact, "max_impact_pct is required: an armed deal is opened with nobody watching")
		return
	}
	entry.MaxImpactPct, entry.ExpiresAt = p.MaxImpactPct, expires
	if entry.ChunkSize.GreaterThan(p.RequestedSize) {
		bad(codeInvalidChunk, "entry chunk_size must not exceed requested_size")
		return
	}
	var exit *domain.ExitTerms
	if req.Exit != nil {
		if exit, badTerms = exitTerms(*req.Exit, p.SizeType); badTerms != nil {
			badTerms.write(w)
			return
		}
		if err := domain.CheckRulesAgainstEachOther(entry.Rules, exit.Rules, exit.StopLossSpreadPct); err != nil {
			bad(codeInvalidRules, err.Error())
			return
		}
	}
	// A deal is of a funding position when its entry looks at funding, which is
	// what reports group it by.
	p.ArbitrageType = strategyOf(entry.Rules)

	// The whole size, and each chunk, must be one that both venues take.
	whole, ok := h.checkOrderSize(w, r, "the whole size", p.Symbol, p.LongExchangeID, p.ShortExchangeID,
		p.SizeType, p.RequestedSize)
	if !ok {
		return
	}
	if entry.ChunkSize.IsPositive() {
		if _, ok := h.checkOrderSize(w, r, "an entry chunk", p.Symbol, p.LongExchangeID, p.ShortExchangeID,
			p.SizeType, entry.ChunkSize); !ok {
			return
		}
	}
	if exit != nil && exit.ChunkSize.IsPositive() {
		if _, ok := h.checkOrderSize(w, r, "an exit chunk", p.Symbol, p.LongExchangeID, p.ShortExchangeID,
			exit.SizeType, exit.ChunkSize); !ok {
			return
		}
	}

	record, _ := h.offerSnapshot(r.Context(), p, nil, offerBounds{})
	actor := operatorActor(r, au)
	deal, err := newDeal(p, record, offerBounds{}, actor)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	deal.ExpiresAt = &expires
	order := &domain.WorkOrder{
		Symbol: p.Symbol, LongExchangeID: p.LongExchangeID, ShortExchangeID: p.ShortExchangeID,
		Strategy: p.ArbitrageType, Request: deal.Request,
		Phase: domain.WorkEntry, State: domain.WorkWaiting, Entry: entry, Exit: exit, CreatedBy: actor,
		Baseline: h.workBaseline(r.Context(), p.Symbol, p.LongExchangeID, p.ShortExchangeID, whole.BaseQtyTotal),
	}
	armed := dealevent.OfDeal(deal, domain.EventArmed, actor, domain.ArmedEvent{
		ExpiresAt: expires, MaxImpactPct: p.MaxImpactPct, OfferVersion: record.Version, Absent: record.Absent,
	})
	set := dealevent.OfDeal(deal, domain.EventWorkChanged, actor,
		domain.WorkChangedEvent{Action: "set", Entry: entry, Exit: exit})
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), eventWriteTimeout)
	defer cancel()
	stored, err := h.workStore.CreateArmedWorkDeal(ctx, deal, order, armed, maxArmedDealsPerUser)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "create_failed", err.Error())
		return
	}
	if !stored {
		writeErr(w, http.StatusConflict, codeTooManyArmed,
			"the most deals that may wait at once are armed already: cancel one, or wait for one to enter or expire")
		return
	}
	// The terms are on the order; the event is for the deal's timeline, and a
	// failure to add it undoes nothing.
	set.DealID = deal.ID
	if h.positionStore != nil {
		h.recordEvents(ctx, set)
	}
	writeJSON(w, http.StatusCreated, response{TS: nowTS(), Data: armedRulesView{
		Deal: deal, WorkOrder: h.workView(r.Context(), au.ID, order), Warnings: ruleWarnings(exit),
	}})
}

// strategyOf is funding when any rule looks at a funding figure.
func strategyOf(rules []domain.Rule) domain.ArbitrageType {
	for _, rule := range rules {
		for _, c := range rule.Conditions {
			if c.Figure != domain.FigureSpread {
				return domain.ArbitrageTypeFunding
			}
		}
	}
	return domain.ArbitrageTypeSpread
}

// ruleWarnings is what an operator should know about exit rules that are
// accepted.
func ruleWarnings(exit *domain.ExitTerms) []string {
	out := []string{}
	if exit == nil {
		return out
	}
	for i, rule := range exit.Rules {
		if strategyOf([]domain.Rule{rule}) == domain.ArbitrageTypeFunding && !looksAtSpread(rule) {
			out = append(out, fmt.Sprintf("exit rule %d (%s) looks at funding alone: it closes at whatever "+
				"the spread costs then; add a spread condition to limit that", i+1, rule))
		}
	}
	return out
}

func looksAtSpread(rule domain.Rule) bool {
	for _, c := range rule.Conditions {
		if c.Figure == domain.FigureSpread {
			return true
		}
	}
	return false
}

// workBaseline is what the market is as an order is accepted, to judge
// afterwards whether waiting paid. A figure that cannot be read is null: it
// refuses nothing.
func (h *Handler) workBaseline(ctx context.Context, symbol, longID, shortID string, baseQty decimal.Decimal) domain.WorkBaseline {
	var out domain.WorkBaseline
	reading := rulefigures.Read(ctx, h.store, h.quality, time.Now(), symbol, longID, shortID)
	if _, apr, why := reading.FundingAPR(); why == "" {
		out.FundingAPR = decimal.NewNullDecimal(apr)
	}
	if !baseQty.IsPositive() || h.store == nil {
		return out
	}
	books, _, err := h.readPairBooks(ctx, symbol, longID, shortID)
	if err != nil || books == nil {
		return out
	}
	walked, err := books.Walk(baseQty)
	if err != nil {
		return out
	}
	if long, short := walked.Long.In.AvgPrice, walked.Short.In.AvgPrice; long.Valid && short.Valid {
		out.EntrySpread = domain.SpreadInOf(long.Decimal, short.Decimal)
	}
	if long, short := walked.Long.Out.AvgPrice, walked.Short.Out.AvgPrice; long.Valid && short.Valid {
		out.ExitSpread = domain.ExitSpreadOf(long.Decimal, short.Decimal)
	}
	return out
}

// workConditionNow is one condition with what its figure reads now.
type workConditionNow struct {
	Figure domain.Figure       `json:"figure"`
	Op     domain.RuleOp       `json:"op"`
	Limit  decimal.Decimal     `json:"limit"`
	Value  decimal.NullDecimal `json:"value"`
	// Unknown is why there is no value; a condition with none is never met.
	Unknown string `json:"unknown,omitempty"`
	Met     bool   `json:"met"`
}

// workRuleNow is one rule of the phase an order is in, as the figures are now.
type workRuleNow struct {
	Rule       int                `json:"rule"` // from 1
	Met        bool               `json:"met"`
	AllAtOnce  bool               `json:"all_at_once"`
	Conditions []workConditionNow `json:"conditions"`
}

// workNow is what a running order's rules read now. The spread is at the best
// quotes: position-manager reads the books at a chunk's size before it sends
// one, which can only be worse.
type workNow struct {
	ReadAt time.Time     `json:"read_at"`
	Rules  []workRuleNow `json:"rules"`
	// StopLoss is the stop-loss against the exit spread now, when there is one
	// and the position is exiting or entering.
	StopLoss *workConditionNow `json:"stop_loss"`
	// EntryExpiresInMs is what is left of the entry, and MaxHoldInMs of the max
	// hold, which counts from the first fill; null when they do not apply.
	EntryExpiresInMs *int64 `json:"entry_expires_in_ms"`
	MaxHoldInMs      *int64 `json:"max_hold_in_ms"`
}

// workOrderView is a work order as it is served.
type workOrderView struct {
	domain.WorkOrder
	SizeType      domain.SizeType `json:"size_type"`
	RequestedSize decimal.Decimal `json:"requested_size"`
	// EntrySpread and ExitSpread are what the chunks filled at, null before any.
	EntrySpread decimal.NullDecimal `json:"entry_spread"`
	ExitSpread  decimal.NullDecimal `json:"exit_spread"`
	// Now is null for an order that has ended.
	Now *workNow `json:"now"`
}

func leftMs(until, now time.Time) *int64 {
	ms := max(until.Sub(now).Milliseconds(), 0)
	return &ms
}

// workView is the order as it is served. What cannot be read is left out.
func (h *Handler) workView(ctx context.Context, userID string, o *domain.WorkOrder) workOrderView {
	v := workOrderView{WorkOrder: *o, EntrySpread: o.Progress.EntrySpread(), ExitSpread: o.Progress.ExitSpread()}
	var req domain.DealRequest
	if err := json.Unmarshal(o.Request, &req); err == nil {
		v.SizeType, v.RequestedSize = req.SizeType, req.RequestedSize
	}
	if o.State == domain.WorkEnded {
		return v
	}
	now := time.Now().UTC()
	n := &workNow{ReadAt: now, Rules: []workRuleNow{}}
	reading := rulefigures.Read(ctx, h.store, h.quality, now, o.Symbol, o.LongExchangeID, o.ShortExchangeID)
	var rules []domain.Rule
	switch {
	case o.Phase == domain.WorkEntry && o.Entry != nil:
		rules = o.Entry.Rules
		n.EntryExpiresInMs = leftMs(o.Entry.ExpiresAt, now)
	case o.Phase == domain.WorkExit && o.Exit != nil:
		rules = o.Exit.Rules
	}
	figures := reading.AtBest(o.Phase)
	for i, rule := range rules {
		r := workRuleNow{Rule: i + 1, Met: rule.Met(figures), AllAtOnce: rule.AllAtOnce}
		for _, c := range rule.Conditions {
			r.Conditions = append(r.Conditions, conditionNow(c, figures))
		}
		n.Rules = append(n.Rules, r)
	}
	if o.Exit != nil {
		if !o.Exit.StopLossSpreadPct.IsZero() {
			stop := conditionNow(domain.Condition{Figure: domain.FigureSpread, Op: domain.OpAtLeast,
				Limit: o.Exit.StopLossSpreadPct}, reading.AtBest(domain.WorkExit))
			n.StopLoss = &stop
		}
		if start := h.holdStart(ctx, userID, o); start != nil && o.Exit.MaxHoldMs > 0 {
			n.MaxHoldInMs = leftMs(start.Add(time.Duration(o.Exit.MaxHoldMs)*time.Millisecond), now)
		}
	}
	v.Now = n
	return v
}

func conditionNow(c domain.Condition, f domain.Figures) workConditionNow {
	value, unknown, met := c.Judge(f)
	return workConditionNow{Figure: c.Figure, Op: c.Op, Limit: c.Limit, Value: value, Unknown: unknown, Met: met}
}

// holdStart is when the max hold of an order counts from: the first fill, or for
// rules put on an open position, when it was opened. Nil when there is neither
// yet.
func (h *Handler) holdStart(ctx context.Context, userID string, o *domain.WorkOrder) *time.Time {
	if o.Progress.FirstFillAt != nil || o.PositionID == "" || h.positionStore == nil {
		return o.Progress.FirstFillAt
	}
	p, err := h.positionStore.GetPosition(ctx, userID, o.PositionID)
	if err != nil || p == nil {
		return nil
	}
	return p.OpenedAt
}

// requireWorkStore is the user of a request of the work orders, which needs
// their store.
func (h *Handler) requireWorkStore(w http.ResponseWriter, r *http.Request) (authUser, bool) {
	if h.workStore == nil {
		writeErr(w, http.StatusServiceUnavailable, codeWorkNotAvailable, "work orders require a configured database")
		return authUser{}, false
	}
	return h.currentAuthUser(w, r)
}

// readWorkOrder is the user's order of the path's id. It answers the request
// itself when there is none.
func (h *Handler) readWorkOrder(w http.ResponseWriter, r *http.Request, userID string) (*domain.WorkOrder, bool) {
	id := r.PathValue("id")
	if !uuidPattern.MatchString(id) {
		writeErr(w, http.StatusNotFound, "not_found", "work order not found")
		return nil, false
	}
	o, err := h.workStore.GetWorkOrder(r.Context(), userID, id)
	switch {
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
	case o == nil:
		writeErr(w, http.StatusNotFound, "not_found", "work order not found")
	default:
		return o, true
	}
	return nil, false
}

// handleListWorkOrders lists the user's work orders that are running, or with
// all=true every one.
func (h *Handler) handleListWorkOrders(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireWorkStore(w, r)
	if !ok {
		return
	}
	all := r.URL.Query().Get("all") == "true"
	orders, err := h.workStore.ListWorkOrders(r.Context(), au.ID, all)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	views := make([]workOrderView, 0, len(orders))
	for i := range orders {
		views = append(views, h.workView(r.Context(), au.ID, &orders[i]))
	}
	writeOK(w, views)
}

// handleGetWorkOrder shows one work order: what it has filled, what each of its
// conditions reads now, what holds it and how long it has left.
func (h *Handler) handleGetWorkOrder(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireWorkStore(w, r)
	if !ok {
		return
	}
	o, ok := h.readWorkOrder(w, r, au.ID)
	if !ok {
		return
	}
	writeOK(w, h.workView(r.Context(), au.ID, o))
}

// workOrderReply is the reply to a change of an order: the order, and what the
// operator should know about its terms.
type workOrderReply struct {
	workOrderView
	Warnings []string `json:"warnings"`
}

// attachExitRequest gives an open position exit rules.
type attachExitRequest struct {
	PositionID string       `json:"position_id"`
	Exit       *exitRequest `json:"exit"`
}

// exitNow refuses exit terms that would close an open position as soon as they
// are stored, and says which rules already hold. It answers the request itself
// when it refuses.
func (h *Handler) exitNow(w http.ResponseWriter, r *http.Request, p *domain.Position, opened *time.Time,
	exit *domain.ExitTerms) ([]string, bool) {
	warnings := ruleWarnings(exit)
	if exit.AtMaxHold == domain.AtMaxHoldClose && opened != nil &&
		time.Since(*opened) >= time.Duration(exit.MaxHoldMs)*time.Millisecond {
		writeErr(w, http.StatusConflict, codeMaxHoldPassed,
			"the position has been held longer than the max hold, so it would be closed at once: close it, or state a longer one")
		return nil, false
	}
	now := time.Now().UTC()
	figures := rulefigures.Read(r.Context(), h.store, h.quality, now, p.Symbol, p.LongExchangeID, p.ShortExchangeID).
		AtBest(domain.WorkExit)
	if stop := exit.StopLossSpreadPct; !stop.IsZero() {
		at := domain.Condition{Figure: domain.FigureSpread, Op: domain.OpAtLeast, Limit: stop}
		if value, _, met := at.Judge(figures); met {
			writeErr(w, http.StatusConflict, codeStopLossReached, fmt.Sprintf(
				"the exit spread is %s%% now, at or past the stop-loss of %s%%, so the position would be closed at once: close it, or state a wider one",
				value.Decimal.Round(4), stop))
			return nil, false
		}
	}
	if i := domain.FirstMet(exit.Rules, figures); i >= 0 {
		warnings = append(warnings, fmt.Sprintf("exit rule %d (%s) holds now: the position is closed once it has held for %s",
			i+1, exit.Rules[i], time.Duration(exit.ConfirmForMs)*time.Millisecond))
	}
	return warnings, true
}

// handleCreateWorkOrder gives an open position exit rules.
func (h *Handler) handleCreateWorkOrder(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireWorkStore(w, r)
	if !ok || !h.requirePositionStore(w) {
		return
	}
	var req attachExitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	if req.PositionID == "" || req.Exit == nil {
		writeErr(w, http.StatusBadRequest, "missing_field", "position_id and exit are required")
		return
	}
	if !uuidPattern.MatchString(req.PositionID) {
		writeErr(w, http.StatusNotFound, "not_found", "position not found")
		return
	}
	p, err := h.positionStore.GetPosition(r.Context(), au.ID, req.PositionID)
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
			"only an open or partially open position takes exit rules, and this one is "+string(p.Status))
		return
	}
	if p.HasSpreadThresholds() || p.MaxHoldDuration > 0 {
		writeErr(w, http.StatusConflict, codeHasThresholds,
			"the position has a spread target, stop-loss or max hold of its own, which would close it beside the rules")
		return
	}
	exit, badTerms := exitTerms(*req.Exit, p.SizeType)
	if badTerms != nil {
		badTerms.write(w)
		return
	}
	if exit.ChunkSize.IsPositive() {
		if _, ok := h.checkOrderSize(w, r, "an exit chunk", p.Symbol, p.LongExchangeID, p.ShortExchangeID,
			exit.SizeType, exit.ChunkSize); !ok {
			return
		}
	}
	warnings, ok := h.exitNow(w, r, p, p.OpenedAt, exit)
	if !ok {
		return
	}

	held := decimal.Min(heldBaseQty(p.LongFilledBaseQty, p.LongFilledQty, p.LongContractSize),
		heldBaseQty(p.ShortFilledBaseQty, p.ShortFilledQty, p.ShortContractSize))
	actor := operatorActor(r, au)
	request, err := json.Marshal(domain.DealRequest{Symbol: p.Symbol, SizeType: p.SizeType, RequestedSize: p.RequestedSize,
		LongExchangeID: p.LongExchangeID, LongCredentialID: p.LongCredentialID,
		ShortExchangeID: p.ShortExchangeID, ShortCredentialID: p.ShortCredentialID})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	o := &domain.WorkOrder{
		UserID: au.ID, PositionID: p.ID, DealID: p.DealID, Symbol: p.Symbol, LongExchangeID: p.LongExchangeID,
		ShortExchangeID: p.ShortExchangeID, Strategy: p.ArbitrageType, Request: request,
		Phase: domain.WorkExit, State: domain.WorkWaiting, Exit: exit, CreatedBy: actor,
		Baseline: h.workBaseline(r.Context(), p.Symbol, p.LongExchangeID, p.ShortExchangeID, held),
	}
	set := dealevent.New(p, domain.EventWorkChanged, actor, domain.WorkChangedEvent{Action: "set", Exit: exit})
	stored, err := h.workStore.CreateWorkOrder(context.WithoutCancel(r.Context()), o, set)
	switch {
	case errors.Is(err, store.ErrWorkOrderExists):
		writeErr(w, http.StatusConflict, codeWorkOrderExists,
			"the position has a work order already: change it, or cancel it first")
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "create_failed", err.Error())
	case !stored:
		writeErr(w, http.StatusConflict, "invalid_status", "the position is no longer open")
	default:
		writeJSON(w, http.StatusCreated, response{TS: nowTS(),
			Data: workOrderReply{workOrderView: h.workView(r.Context(), au.ID, o), Warnings: warnings}})
	}
}

// heldBaseQty is what a leg holds in base units.
func heldBaseQty(base, contracts, contractSize decimal.Decimal) decimal.Decimal {
	if base.IsPositive() {
		return base
	}
	return contracts.Mul(contractSize)
}

// changeWorkRequest replaces the terms of an order's entry, of its exit, or
// both. What is left out stays.
type changeWorkRequest struct {
	Entry *entryRequest `json:"entry"`
	Exit  *exitRequest  `json:"exit"`
}

// workConflict is why an order as it is cannot take a change.
type workConflict struct{ code, message string }

func (e *workConflict) Error() string { return e.message }

var (
	errOrderEnded = &workConflict{codeWorkOrderEnded, "the work order has ended"}
	errEntryOver  = &workConflict{codeEntryOver, "the entry has ended, so its rules cannot be changed"}
	errNoExit     = &workConflict{codeNoExitRules, "the work order has no exit rules"}
)

// handleChangeWorkOrder replaces the rules of a running order. What its chunks
// have filled stands.
func (h *Handler) handleChangeWorkOrder(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireWorkStore(w, r)
	if !ok {
		return
	}
	o, ok := h.readWorkOrder(w, r, au.ID)
	if !ok {
		return
	}
	var req changeWorkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	conflict := func(e *workConflict) { writeErr(w, http.StatusConflict, e.code, e.message) }
	switch {
	case req.Entry == nil && req.Exit == nil:
		writeErr(w, http.StatusBadRequest, "missing_field", "entry or exit is required")
		return
	case o.State == domain.WorkEnded:
		conflict(errOrderEnded)
		return
	case req.Entry != nil && (o.Phase != domain.WorkEntry || o.Entry == nil):
		conflict(errEntryOver)
		return
	}
	var request domain.DealRequest
	if err := json.Unmarshal(o.Request, &request); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	entry, exit := o.Entry, o.Exit
	warnings := []string{}
	if req.Entry != nil {
		terms, bad := entryTerms(*req.Entry)
		if bad != nil {
			bad.write(w)
			return
		}
		terms.MaxImpactPct, terms.ExpiresAt = o.Entry.MaxImpactPct, o.Entry.ExpiresAt
		if terms.ChunkSize.GreaterThan(request.RequestedSize) {
			writeErr(w, http.StatusBadRequest, codeInvalidChunk, "entry chunk_size must not exceed requested_size")
			return
		}
		if terms.ChunkSize.IsPositive() {
			if _, ok := h.checkOrderSize(w, r, "an entry chunk", o.Symbol, o.LongExchangeID, o.ShortExchangeID,
				request.SizeType, terms.ChunkSize); !ok {
				return
			}
		}
		entry = terms
	}
	if req.Exit != nil {
		terms, bad := exitTerms(*req.Exit, request.SizeType)
		if bad != nil {
			bad.write(w)
			return
		}
		if terms.ChunkSize.IsPositive() {
			if _, ok := h.checkOrderSize(w, r, "an exit chunk", o.Symbol, o.LongExchangeID, o.ShortExchangeID,
				terms.SizeType, terms.ChunkSize); !ok {
				return
			}
		}
		exit, warnings = terms, ruleWarnings(terms)
		if o.Phase == domain.WorkExit {
			p := &domain.Position{Symbol: o.Symbol, LongExchangeID: o.LongExchangeID, ShortExchangeID: o.ShortExchangeID}
			if warnings, ok = h.exitNow(w, r, p, h.holdStart(r.Context(), au.ID, o), terms); !ok {
				return
			}
		}
	}
	if o.Phase == domain.WorkEntry && entry != nil && exit != nil {
		if err := domain.CheckRulesAgainstEachOther(entry.Rules, exit.Rules, exit.StopLossSpreadPct); err != nil {
			writeErr(w, http.StatusBadRequest, codeInvalidRules, err.Error())
			return
		}
	}

	actor := operatorActor(r, au)
	changed, err := h.workStore.ChangeWorkOrder(context.WithoutCancel(r.Context()), o.ID,
		func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
			switch {
			case row.State == domain.WorkEnded:
				return nil, errOrderEnded
			case row.Phase != o.Phase:
				return nil, errEntryOver
			}
			event := domain.WorkChangedEvent{Action: "changed"}
			if req.Entry != nil {
				row.Entry, event.Entry = entry, entry
			}
			if req.Exit != nil {
				row.Exit, event.Exit = exit, exit
			}
			// What was held was held of the old rules.
			row.HoldReason, row.HoldDetail = "", ""
			return []domain.DealEvent{dealevent.OfDeal(&domain.Deal{ID: row.DealID, UserID: row.UserID},
				domain.EventWorkChanged, actor, event)}, nil
		})
	if !h.workChanged(w, changed, err) {
		return
	}
	writeOK(w, workOrderReply{workOrderView: h.workView(r.Context(), au.ID, changed), Warnings: warnings})
}

// workChanged answers a change that was not made, and reports whether it was.
func (h *Handler) workChanged(w http.ResponseWriter, changed *domain.WorkOrder, err error) bool {
	var conflict *workConflict
	switch {
	case errors.As(err, &conflict):
		writeErr(w, http.StatusConflict, conflict.code, conflict.message)
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
	case changed == nil:
		writeErr(w, http.StatusNotFound, "not_found", "work order not found")
	default:
		return true
	}
	return false
}

// handleCancelWorkOrder cancels the entry, the exit rules or all of a work order.
// It sends no order: what is held stays held. An order whose deal has not entered
// is cancelled with its deal.
func (h *Handler) handleCancelWorkOrder(w http.ResponseWriter, r *http.Request) {
	au, ok := h.requireWorkStore(w, r)
	if !ok {
		return
	}
	side := r.URL.Query().Get("side")
	if side == "" {
		side = cancelAll
	}
	if side != cancelEntry && side != cancelExit && side != cancelAll {
		writeErr(w, http.StatusBadRequest, codeInvalidWorkSide,
			fmt.Sprintf("side must be %q, %q or %q", cancelEntry, cancelExit, cancelAll))
		return
	}
	o, ok := h.readWorkOrder(w, r, au.ID)
	if !ok {
		return
	}
	if o.State == domain.WorkEnded {
		writeErr(w, http.StatusConflict, errOrderEnded.code, errOrderEnded.message)
		return
	}
	actor := operatorActor(r, au)

	// Nothing was sent: the deal is cancelled, which ends the order with it.
	if o.PositionID == "" && side != cancelExit {
		if h.dealStore == nil {
			writeErr(w, http.StatusServiceUnavailable, codeWorkNotAvailable, "deals require a configured database")
			return
		}
		cancelled := dealevent.OfDeal(&domain.Deal{ID: o.DealID, UserID: au.ID}, domain.EventCancelled, actor,
			domain.CancelledEvent{Reason: domain.CancelledBeforeEntry})
		cancelled.At = cancelled.At.Truncate(time.Microsecond)
		done, err := h.dealStore.CancelDeal(context.WithoutCancel(r.Context()), au.ID, o.DealID, cancelled)
		switch {
		case err != nil:
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		case !done:
			writeErr(w, http.StatusConflict, codeChunkInFlight, "the order changed while it was being cancelled: try again")
		default:
			h.writeCancelledWork(w, r, au.ID, o.ID)
		}
		return
	}

	// A position that has taken contracts goes on to its exit rules when the
	// entry is cancelled.
	held := false
	if o.PositionID != "" && h.positionStore != nil {
		p, err := h.positionStore.GetPosition(r.Context(), au.ID, o.PositionID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		held = p != nil && (p.Status == domain.PositionStatusOpen || p.Status == domain.PositionStatusPartiallyOpen)
	}

	changed, err := h.workStore.ChangeWorkOrder(context.WithoutCancel(r.Context()), o.ID,
		func(row *domain.WorkOrder) ([]domain.DealEvent, error) {
			switch {
			case row.State == domain.WorkEnded:
				return nil, errOrderEnded
			case row.State == domain.WorkSending:
				return nil, &workConflict{codeChunkInFlight, "a chunk is being sent: ask again in a moment"}
			case side == cancelExit && row.Exit == nil:
				return nil, errNoExit
			case side == cancelEntry && row.Phase != domain.WorkEntry:
				return nil, errEntryOver
			}
			of := func(kind domain.DealEventKind, payload any) domain.DealEvent {
				return dealevent.OfDeal(&domain.Deal{ID: row.DealID, UserID: row.UserID}, kind, actor, payload)
			}
			events := []domain.DealEvent{of(domain.EventWorkChanged, domain.WorkChangedEvent{Action: "cancelled"})}
			phase := row.Phase
			end := func(reason string) {
				row.State, row.EndReason = domain.WorkEnded, reason
			}
			ended := func(reason string) {
				events = append(events, of(domain.EventWorkEnded, domain.WorkEndedEvent{
					Phase: phase, Reason: reason, Exit: row.State != domain.WorkEnded,
					Summary: domain.SummarizeWork(row, phase)}))
			}
			row.HoldReason, row.HoldDetail = "", ""
			switch {
			case phase == domain.WorkExit:
				end(domain.WorkCancelled)
				ended(domain.WorkCancelled)
			case side == cancelExit:
				row.Exit = nil
			default:
				at := time.Now().UTC()
				row.EntryEndReason = domain.WorkCancelled
				row.Progress.EntryEndedAt = &at
				if side == cancelAll {
					row.Exit = nil
				}
				if row.Exit != nil && held {
					row.Phase, row.State = domain.WorkExit, domain.WorkWaiting
				} else {
					end(domain.WorkCancelled)
				}
				ended(domain.WorkCancelled)
			}
			return events, nil
		})
	if !h.workChanged(w, changed, err) {
		return
	}
	writeOK(w, workOrderReply{workOrderView: h.workView(r.Context(), au.ID, changed), Warnings: []string{}})
}

// writeCancelledWork answers with an order that its deal's cancel ended.
func (h *Handler) writeCancelledWork(w http.ResponseWriter, r *http.Request, userID, id string) {
	o, err := h.workStore.GetWorkOrder(r.Context(), userID, id)
	if err != nil || o == nil {
		writeErr(w, http.StatusInternalServerError, "internal", "the order was cancelled, but it could not be read back")
		return
	}
	writeOK(w, workOrderReply{workOrderView: h.workView(r.Context(), userID, o), Warnings: []string{}})
}

// activeWorkOrder is the running work order of a position, or nil.
func (h *Handler) activeWorkOrder(ctx context.Context, userID, positionID string) (*domain.WorkOrder, error) {
	if h.workStore == nil {
		return nil, nil
	}
	orders, err := h.workStore.ListWorkOrders(ctx, userID, false)
	if err != nil {
		return nil, err
	}
	for i := range orders {
		if orders[i].PositionID == positionID && orders[i].State != domain.WorkEnded {
			return &orders[i], nil
		}
	}
	return nil, nil
}

// refuseSizeChange answers a size change of a position whose work order is
// running, which counts what it filled: the order is cancelled first.
func (h *Handler) refuseSizeChange(w http.ResponseWriter, r *http.Request, userID, positionID string) bool {
	o, err := h.activeWorkOrder(r.Context(), userID, positionID)
	switch {
	case err != nil:
		slog.Error("read the work order of a position", "position_id", positionID, "error", err)
		writeErr(w, http.StatusInternalServerError, "internal", "failed to read the position's work order")
		return true
	case o != nil:
		writeErr(w, http.StatusConflict, codeWorkOrderActive, fmt.Sprintf(
			"the position has a running work order (%s): cancel it before changing the size", o.ID))
		return true
	}
	return false
}
