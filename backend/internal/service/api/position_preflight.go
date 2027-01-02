package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/pkg/fundingtiming"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
	"github.com/zeroclap/gembo/internal/pkg/ordersize"
	"github.com/zeroclap/gembo/internal/pkg/rulefigures"
)

const defaultMinContracts = 1

type preflightOpenRequest struct {
	Symbol          string `json:"symbol"`
	LongExchangeID  string `json:"long_exchange_id"`
	ShortExchangeID string `json:"short_exchange_id"`
	SizeType        string `json:"size_type"`
	RequestedSize   string `json:"requested_size"`
	PortionSize     string `json:"portion_size"`
	Leverage        int    `json:"leverage"`
	MarginCapital   string `json:"margin_capital"`
	MarginMode      string `json:"margin_mode"` // "cross" or "isolated"

	// The max impact the open would be created with, under either name; see
	// parseMaxImpact. With one, a leg over it is an error and not a warning.
	MaxImpactPct string `json:"max_impact_pct"`
	SlippagePct  string `json:"slippage_pct"`
}

type openPreflightResponse struct {
	Symbol          string              `json:"symbol"`
	LongExchangeID  string              `json:"long_exchange_id"`
	ShortExchangeID string              `json:"short_exchange_id"`
	SizeType        domain.SizeType     `json:"size_type"`
	RequestedSize   decimal.Decimal     `json:"requested_size"`
	PortionSize     decimal.Decimal     `json:"portion_size"`
	Steps           int                 `json:"steps"`
	BaseQtyTotal    decimal.Decimal     `json:"base_qty_total"`
	BaseQtyStep     decimal.Decimal     `json:"base_qty_step"`
	RequiredBaseQty decimal.Decimal     `json:"required_base_qty"`
	Long            legOpenPreflight    `json:"long"`
	Short           legOpenPreflight    `json:"short"`
	RulesVersion    string              `json:"rules_version"`
	Errors          []openPreflightItem `json:"errors"`
	Warnings        []openPreflightItem `json:"warnings"`
	CanOpen         bool                `json:"can_open"`

	// OrderBaseQtys is the base quantity of each order the server would send for
	// this request, in order, and so what can_open was decided on. A size in
	// money is floored to a whole number of steps on both venues (issue #48).
	OrderBaseQtys []decimal.Decimal `json:"order_base_qtys"`

	// What both venues' books say of the open (issue #176): of the whole size,
	// base_qty_total, and of one portion, base_qty_step, when it goes in several
	// orders. Null when the books could not be used, which depth_issues says.
	// A thin book warns and changes can_open only when the request names a max
	// impact that the largest order is over, or that cannot be checked (issue
	// #177).
	Depth        *domain.PairDepth   `json:"depth"`
	PortionDepth *domain.PairDepth   `json:"portion_depth"`
	DepthIssues  []domain.DepthIssue `json:"depth_issues"`
}

type legOpenPreflight struct {
	ExchangeID string          `json:"exchange_id"`
	Price      decimal.Decimal `json:"price"`

	ContractSize decimal.Decimal `json:"contract_size"`
	MinContracts decimal.Decimal `json:"min_contracts"`
	AmountStep   decimal.Decimal `json:"amount_step"` // in contracts; 0 = not reported
	MinCost      decimal.Decimal `json:"min_cost"`
	MinNotional  decimal.Decimal `json:"min_notional"`

	ContractsTotal decimal.Decimal `json:"contracts_total"`
	ContractsStep  decimal.Decimal `json:"contracts_step"`
	NotionalTotal  decimal.Decimal `json:"notional_total"`
	NotionalStep   decimal.Decimal `json:"notional_step"`

	RequiredContracts decimal.Decimal `json:"required_contracts"`
	RequiredBaseQty   decimal.Decimal `json:"required_base_qty"`
	RequiredNotional  decimal.Decimal `json:"required_notional"`
}

type openPreflightItem struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Exchange string `json:"exchange,omitempty"`
	Field    string `json:"field,omitempty"`
	// What was read and what the request requires of it, for a refused offer.
	Have string `json:"have,omitempty"`
	Want string `json:"want,omitempty"`
}

func (h *Handler) handlePreflightOpenPosition(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok {
		return
	}
	var req preflightOpenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}

	out, err := h.buildOpenPreflight(r.Context(), req)
	var refused *marketapi.Busy
	if errors.As(err, &refused) {
		marketapi.WriteBusy(w, refused)
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "preflight_input", err.Error())
		return
	}

	// The same answer as the open: a user who paused their trading cannot.
	paused, err := h.pausedSince(r.Context(), au.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", msgPauseUnread)
		return
	}
	if paused != nil {
		out.Errors = append(out.Errors, openPreflightItem{Code: codeTradingPaused, Message: msgTradingPaused(*paused)})
		out.CanOpen = false
	}

	writeOK(w, out)
}

func (h *Handler) buildOpenPreflight(ctx context.Context, req preflightOpenRequest) (*openPreflightResponse, error) {

	sizeType := domain.SizeType(req.SizeType)
	if sizeType != domain.SizeTypePrice && sizeType != domain.SizeTypeQuantity {
		return nil, fmt.Errorf("size_type must be 'price' or 'quantity'")
	}

	requestedSize, err := decimal.NewFromString(req.RequestedSize)
	if err != nil || requestedSize.LessThanOrEqual(decimal.Zero) {
		return nil, fmt.Errorf("requested_size must be a positive number")
	}

	portionSize := decimal.Zero
	if req.PortionSize != "" {
		portionSize, err = decimal.NewFromString(req.PortionSize)
		if err != nil || portionSize.LessThan(decimal.Zero) {
			return nil, fmt.Errorf("portion_size must be a non-negative number")
		}
		if portionSize.GreaterThan(decimal.Zero) && portionSize.GreaterThan(requestedSize) {
			return nil, fmt.Errorf("portion_size must not exceed requested_size")
		}
	}

	if req.Symbol == "" || req.LongExchangeID == "" || req.ShortExchangeID == "" {
		return nil, fmt.Errorf("symbol, long_exchange_id, and short_exchange_id are required")
	}

	maxImpact, err := parseMaxImpact(req.MaxImpactPct, req.SlippagePct)
	if err != nil {
		return nil, err
	}

	steps := 1
	if portionSize.GreaterThan(decimal.Zero) {
		steps = openSteps(requestedSize, portionSize)
	}

	sizing, err := h.sizeOpen(ctx, req.Symbol, req.LongExchangeID, req.ShortExchangeID, sizeType, requestedSize, portionSize, steps)
	if err != nil {
		return nil, err
	}
	longLeg := newLegPreflight(sizing.Long, sizing.BaseQtyTotal, sizing.BaseQtyStep)
	shortLeg := newLegPreflight(sizing.Short, sizing.BaseQtyTotal, sizing.BaseQtyStep)

	errs := validateInstrumentIdentity(h.identity, req.Symbol, sizing.Long.Market, sizing.Short.Market)
	errs = append(errs, violationItems(sizing.Violations)...)
	warns := warnMarginConfig(req)
	warns = append(warns, h.warnFundingCharge(ctx, req, time.Now().UTC())...)

	portionQty := decimal.Zero
	if steps > 1 {
		portionQty = sizing.BaseQtyStep
	}
	books, err := h.openDepth(ctx, req.Symbol, req.LongExchangeID, req.ShortExchangeID, sizing.BaseQtyTotal, portionQty)
	if err != nil {
		return nil, err
	}
	warns = append(warns, books.warnings(h.depthWarnImpact)...)
	if !maxImpact.IsZero() {
		refusals, err := books.limitRefusals(maxImpact, sizing.Orders)
		if err != nil {
			return nil, err
		}
		errs = append(errs, refusals...)
	}

	res := &openPreflightResponse{
		Symbol:          req.Symbol,
		LongExchangeID:  req.LongExchangeID,
		ShortExchangeID: req.ShortExchangeID,
		SizeType:        sizeType,
		RequestedSize:   requestedSize,
		PortionSize:     portionSize,
		Steps:           steps,
		BaseQtyTotal:    sizing.BaseQtyTotal,
		BaseQtyStep:     sizing.BaseQtyStep,
		OrderBaseQtys:   sizing.Orders,
		RequiredBaseQty: commonOrderQty(longLeg, shortLeg),
		Long:            *longLeg,
		Short:           *shortLeg,
		RulesVersion:    "market-metadata-v4",
		Errors:          errs,
		Warnings:        warns,
		CanOpen:         len(errs) == 0,
		Depth:           books.whole,
		PortionDepth:    books.portion,
		DepthIssues:     books.issues,
	}

	return res, nil
}

func (h *Handler) preflightBaseQuantities(
	ctx context.Context,
	symbol, longExchangeID, shortExchangeID string,
	sizeType domain.SizeType,
	requestedSize, portionSize decimal.Decimal,
) (decimal.Decimal, decimal.Decimal, error) {
	if sizeType == domain.SizeTypeQuantity {
		stepQty := requestedSize
		if portionSize.GreaterThan(decimal.Zero) {
			stepQty = portionSize
		}
		return requestedSize, stepQty, nil
	}

	longTicker, err := h.store.GetTicker(ctx, longExchangeID, symbol)
	if err != nil {
		return decimal.Zero, decimal.Zero, fmt.Errorf("load long ticker: %w", err)
	}
	shortTicker, err := h.store.GetTicker(ctx, shortExchangeID, symbol)
	if err != nil {
		return decimal.Zero, decimal.Zero, fmt.Errorf("load short ticker: %w", err)
	}
	if longTicker == nil && shortTicker == nil {
		return decimal.Zero, decimal.Zero, fmt.Errorf("ticker not found for %s on both exchanges", symbol)
	}

	refPrice := referencePriceFromTickers(longTicker, shortTicker)
	if refPrice.LessThanOrEqual(decimal.Zero) {
		return decimal.Zero, decimal.Zero, fmt.Errorf("reference price must be positive")
	}

	totalBaseQty := requestedSize.Div(refPrice)
	stepQuote := requestedSize
	if portionSize.GreaterThan(decimal.Zero) {
		stepQuote = portionSize
	}
	stepBaseQty := stepQuote.Div(refPrice)

	return totalBaseQty, stepBaseQty, nil
}

func referencePriceFromTickers(longTicker, shortTicker *domain.Ticker) decimal.Decimal {
	longPrice := bestTickerPrice(longTicker)
	shortPrice := bestTickerPrice(shortTicker)

	switch {
	case longPrice.GreaterThan(decimal.Zero) && shortPrice.GreaterThan(decimal.Zero):
		return longPrice.Add(shortPrice).Div(decimal.NewFromInt(2))
	case longPrice.GreaterThan(decimal.Zero):
		return longPrice
	default:
		return shortPrice
	}
}

func bestTickerPrice(t *domain.Ticker) decimal.Decimal { return ordersize.PriceOf(t) }

// openSizing is what the server knows about sending an open to two venues: each
// leg's market and price, the base quantity of every order it would send, and the
// limits those orders break.
type openSizing struct {
	Long, Short  ordersize.Leg
	BaseQtyTotal decimal.Decimal // the request in base units, before any flooring
	BaseQtyStep  decimal.Decimal // one portion of it, or all of it without portions
	Orders       []decimal.Decimal
	Violations   []ordersize.Violation
}

// sizeOpen decides what an open of this size would send and whether both venues
// take it (issue #48). The preflight reports the answer and position creation
// enforces it, so that the two cannot disagree. position-manager checks again
// before each order, against the market as it is then.
func (h *Handler) sizeOpen(
	ctx context.Context,
	symbol, longExchangeID, shortExchangeID string,
	sizeType domain.SizeType,
	requestedSize, portionSize decimal.Decimal,
	steps int,
) (*openSizing, error) {
	if h.store == nil {
		return nil, fmt.Errorf("market data store is not configured")
	}
	baseQtyTotal, baseQtyStep, err := h.preflightBaseQuantities(ctx, symbol, longExchangeID, shortExchangeID, sizeType, requestedSize, portionSize)
	if err != nil {
		return nil, err
	}
	long, err := h.loadOrderLeg(ctx, symbol, longExchangeID)
	if err != nil {
		return nil, err
	}
	short, err := h.loadOrderLeg(ctx, symbol, shortExchangeID)
	if err != nil {
		return nil, err
	}

	// A size in money has no quantity until it is converted at a price, so it is
	// floored to a whole number of steps on both venues. A quantity is not
	// rounded: it passes or it is refused.
	floorTo := decimal.Zero
	if sizeType == domain.SizeTypePrice {
		floorTo = ordersize.CommonStep(long.Market, short.Market)
	}
	orders := ordersize.Plan(baseQtyTotal, baseQtyStep, steps, floorTo)

	return &openSizing{
		Long:         long,
		Short:        short,
		BaseQtyTotal: baseQtyTotal,
		BaseQtyStep:  baseQtyStep,
		Orders:       orders,
		Violations:   ordersize.CheckPlan(orders, long, short),
	}, nil
}

// openSteps is the number of orders an open of requestedSize goes out in, with
// portions of portionSize: the last one takes what is left. Position creation
// stores the same figure that the preflight reports.
func openSteps(requestedSize, portionSize decimal.Decimal) int {
	steps, rem := requestedSize.QuoRem(portionSize, 0)
	if rem.IsPositive() {
		steps = steps.Add(decimal.NewFromInt(1))
	}
	return int(steps.IntPart())
}

// loadOrderLeg reads one venue's market and the price its orders are valued at.
func (h *Handler) loadOrderLeg(ctx context.Context, symbol, exchangeID string) (ordersize.Leg, error) {
	m, err := h.store.GetMarket(ctx, exchangeID, symbol)
	if err != nil {
		return ordersize.Leg{}, fmt.Errorf("load market %s/%s: %w", exchangeID, symbol, err)
	}
	if m == nil {
		return ordersize.Leg{}, fmt.Errorf("market %s/%s not found", exchangeID, symbol)
	}
	t, err := h.store.GetTicker(ctx, exchangeID, symbol)
	if err != nil {
		return ordersize.Leg{}, fmt.Errorf("load ticker %s/%s: %w", exchangeID, symbol, err)
	}
	if t == nil {
		return ordersize.Leg{}, fmt.Errorf("ticker %s/%s not found", exchangeID, symbol)
	}
	leg := ordersize.NewLeg(*m, t)
	if !leg.Price.IsPositive() {
		return ordersize.Leg{}, fmt.Errorf("ticker %s/%s has no positive price", exchangeID, symbol)
	}
	return leg, nil
}

// newLegPreflight describes how one leg of an open is sized.
func newLegPreflight(leg ordersize.Leg, baseQtyTotal, baseQtyStep decimal.Decimal) *legOpenPreflight {
	m, price := leg.Market, leg.Price
	contractSize := ordersize.ContractSize(m)

	contractsTotal := baseQtyTotal.Div(contractSize)
	contractsStep := baseQtyStep.Div(contractSize)
	notionalTotal := baseQtyTotal.Mul(price)
	notionalStep := baseQtyStep.Mul(price)

	minContracts := ordersize.MinContracts(m)
	if !minContracts.IsPositive() {
		minContracts = decimal.NewFromInt(defaultMinContracts)
	}

	requiredContracts, requiredNotional, requiredBaseQty := deriveOrderPlanForLeg(
		baseQtyStep,
		contractSize,
		price,
		minContracts,
		m.AmountStep,
		m.MinCost,
		m.MinNotional,
	)

	return &legOpenPreflight{
		ExchangeID:        m.ExchangeID,
		Price:             price,
		ContractSize:      contractSize,
		MinContracts:      minContracts,
		AmountStep:        m.AmountStep,
		MinCost:           m.MinCost,
		MinNotional:       m.MinNotional,
		ContractsTotal:    contractsTotal,
		ContractsStep:     contractsStep,
		NotionalTotal:     notionalTotal,
		NotionalStep:      notionalStep,
		RequiredContracts: requiredContracts,
		RequiredBaseQty:   requiredBaseQty,
		RequiredNotional:  requiredNotional,
	}
}

// violationItems turns the limits an order breaks into the items the preflight
// and the error of a rejected size both report.
func violationItems(violations []ordersize.Violation) []openPreflightItem {
	if len(violations) == 0 {
		return nil
	}
	items := make([]openPreflightItem, len(violations))
	for i, v := range violations {
		items[i] = openPreflightItem{
			Code:     v.Code,
			Exchange: v.Exchange,
			Field:    violationField(v.Code),
			Message:  v.Message,
		}
	}
	return items
}

// violationField names the preflight leg field a limit is read against.
func violationField(code string) string {
	switch code {
	case ordersize.CodeMinContracts, ordersize.CodeAmountStep:
		return "contracts_step"
	case ordersize.CodeMinCost, ordersize.CodeMinNotional:
		return "notional_step"
	case ordersize.CodeUnknownAmountStep:
		return "amount_step"
	case ordersize.CodeNoPrice:
		return "price"
	}
	return ""
}

// validateInstrumentIdentity rejects a position whose two legs are not verified
// as the same instrument, or whose legs are not ordinary trading contracts. The
// CCXT symbol is built from the ticker alone, so two assets that share one (ON
// is a stock on Bybit and a coin on Binance) pass every other check here, and a
// contract that is settling or pre-market passes them too (issue #50).
//
// The check is still advisory: creating a position does not run it. The size
// limits are not (issue #48); see sizeOpen.
func validateInstrumentIdentity(rules arbitrage.IdentityRules, symbol string, long, short domain.Market) []openPreflightItem {
	reason, detail := rules.Verify(long, short)
	switch reason {
	case arbitrage.PairVerified:
		return nil
	case arbitrage.ReasonNotTrading, arbitrage.ReasonPreMarket, arbitrage.ReasonUnknownStatus:
		return []openPreflightItem{{
			Code:    "contract_not_tradable",
			Field:   "symbol",
			Message: fmt.Sprintf("%s on %s and %s is not an ordinary trading contract (%s): %s", symbol, long.ExchangeID, short.ExchangeID, reason, detail),
		}}
	}
	return []openPreflightItem{{
		Code:    "unverified_instrument",
		Field:   "symbol",
		Message: fmt.Sprintf("%s on %s and %s is not verified as one instrument (%s): %s", symbol, long.ExchangeID, short.ExchangeID, reason, detail),
	}}
}

// The codes of two preflight warnings that the browser reads by value (issue
// #274): its open form asks for the margin on a field of its own and leaves them
// out of the list of warnings it shows. frontend/lib/wire.ts holds the same
// values, and TestFrontendWireConstantsMatchTheBackend keeps the two together.
const (
	codeMissingMarginCapital = "missing_margin_capital"
	codeIsolatedNoCapital    = "isolated_no_capital"
)

func warnMarginConfig(req preflightOpenRequest) []openPreflightItem {
	warns := make([]openPreflightItem, 0, 2)

	// Warn when leverage > 1 but no margin_capital provided — the position will
	// use full notional collateral which is inefficient for isolated margin.
	if req.Leverage > 1 && req.MarginCapital == "" {
		warns = append(warns, openPreflightItem{
			Code:    codeMissingMarginCapital,
			Field:   "margin_capital",
			Message: fmt.Sprintf("leverage %d is set but margin_capital is not provided; isolated margin will default to full notional, which is inefficient", req.Leverage),
		})
	}

	// Warn when isolated margin mode is requested but no margin_capital is given.
	if req.MarginMode == "isolated" && req.MarginCapital == "" {
		warns = append(warns, openPreflightItem{
			Code:    codeIsolatedNoCapital,
			Field:   "margin_capital",
			Message: "margin_mode is 'isolated' but margin_capital is not provided; position may open with unintended collateral",
		})
	}

	return warns
}

// codeFundingChargeDue warns that a net funding charge is due soon after the open
// (issue #366). It never changes can_open.
const codeFundingChargeDue = "funding_charge_due"

// warnFundingCharge warns of a net charge that is due soon and that the payments
// before it do not cover, and of what waiting saves. When the payments ahead
// cannot be told it says nothing.
func (h *Handler) warnFundingCharge(ctx context.Context, req preflightOpenRequest, now time.Time) []openPreflightItem {
	pair := rulefigures.Read(ctx, h.store, h.quality, now, req.Symbol, req.LongExchangeID, req.ShortExchangeID)
	long, short := fundingtiming.LegOfRate(pair.Long.Funding), fundingtiming.LegOfRate(pair.Short.Funding)
	charge, due := fundingtiming.ChargeSoon(long, short, now)
	if !due {
		return nil
	}
	const clock = "15:04 UTC"
	message := fmt.Sprintf("a net funding charge of %s%% of the size is due at %s, and the payments before it do not cover it",
		charge.PaymentPct.Neg(), charge.At.UTC().Format(clock))
	if entry := fundingtiming.Entry(long, short, now).Entry; entry != nil && entry.Advice == domain.FundingEnterWait {
		message += fmt.Sprintf(": at today's rates, opening after %s saves %s%%", entry.WaitUntil.UTC().Format(clock), entry.SavesPct.Decimal)
	}
	return []openPreflightItem{{Code: codeFundingChargeDue, Message: message}}
}

// deriveOrderPlanForLeg returns the smallest order on one market that is at or
// above all of: baseQtyTarget, minContracts, and the minimum cost and notional
// at price. The order is a whole number of amountStep contracts. When the
// market reports no amount step (zero), the quantity meets the same floors but
// is not rounded to an order size.
func deriveOrderPlanForLeg(
	baseQtyTarget decimal.Decimal,
	contractSize decimal.Decimal,
	price decimal.Decimal,
	minContracts decimal.Decimal,
	amountStep decimal.Decimal,
	minCost decimal.Decimal,
	minNotional decimal.Decimal,
) (contracts decimal.Decimal, notional decimal.Decimal, adjustedBaseQty decimal.Decimal) {
	one := decimal.NewFromInt(1)
	if !contractSize.IsPositive() {
		contractSize = one
	}
	if !amountStep.IsPositive() {
		// Keep quotients that do not terminate at the usual division precision,
		// rounded up so the result still reaches every floor.
		amountStep = decimal.New(1, -int32(decimal.DivisionPrecision))
	}

	contracts = decimal.Max(
		ceilToStep(baseQtyTarget, contractSize, amountStep),
		ceilToStep(minContracts, one, amountStep),
	)

	// Both are quote values the order has to reach.
	minValue := decimal.Max(minCost, minNotional)
	if price.IsPositive() && minValue.IsPositive() {
		contracts = decimal.Max(contracts, ceilToStep(minValue, price.Mul(contractSize), amountStep))
	}

	adjustedBaseQty = contracts.Mul(contractSize)
	notional = adjustedBaseQty.Mul(price)
	return contracts, notional, adjustedBaseQty
}

// commonOrderQty returns the smallest base quantity that is at or above what
// each leg requires and is a whole number of amount steps on both markets. The
// legs are opened for the same quantity, so the figure for the position has to
// be an order size on each. A leg with no known step adds no rounding.
func commonOrderQty(long, short *legOpenPreflight) decimal.Decimal {
	qty := decimal.Max(long.RequiredBaseQty, short.RequiredBaseQty)
	baseStep := ordersize.LeastCommonMultiple(
		long.AmountStep.Mul(long.ContractSize),
		short.AmountStep.Mul(short.ContractSize),
	)
	if !baseStep.IsPositive() {
		return qty
	}
	return ceilToStep(qty, decimal.NewFromInt(1), baseStep)
}

// ceilToStep returns the smallest whole multiple of step that is at or above
// num/den. It divides once and looks at the remainder, so a quotient that falls
// exactly on a step is never pushed to the next one by rounding. num must not be
// negative; den and step must be positive.
func ceilToStep(num, den, step decimal.Decimal) decimal.Decimal {
	steps, rem := num.QuoRem(den.Mul(step), 0)
	if rem.IsPositive() {
		steps = steps.Add(decimal.NewFromInt(1))
	}
	return steps.Mul(step)
}
