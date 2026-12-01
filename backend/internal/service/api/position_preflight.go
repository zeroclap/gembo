package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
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
}

func (h *Handler) handlePreflightOpenPosition(w http.ResponseWriter, r *http.Request) {
	var req preflightOpenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}

	out, err := h.buildOpenPreflight(r.Context(), req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "preflight_input", err.Error())
		return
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

	steps := 1
	if portionSize.GreaterThan(decimal.Zero) {
		steps = int(requestedSize.Div(portionSize).Ceil().IntPart())
	}

	baseQtyTotal, baseQtyStep, err := h.preflightBaseQuantities(ctx, req.Symbol, req.LongExchangeID, req.ShortExchangeID, sizeType, requestedSize, portionSize)
	if err != nil {
		return nil, err
	}

	longLeg, longMarket, err := h.preflightLeg(ctx, req.Symbol, req.LongExchangeID, baseQtyTotal, baseQtyStep)
	if err != nil {
		return nil, err
	}
	shortLeg, shortMarket, err := h.preflightLeg(ctx, req.Symbol, req.ShortExchangeID, baseQtyTotal, baseQtyStep)
	if err != nil {
		return nil, err
	}

	errs := validateInstrumentIdentity(h.identity, req.Symbol, longMarket, shortMarket)
	errs = append(errs, validateLegOpen(longLeg)...)
	errs = append(errs, validateLegOpen(shortLeg)...)
	warns := warnMarginConfig(req)
	warns = append(warns, warnUnknownAmountStep(longLeg, shortLeg)...)

	res := &openPreflightResponse{
		Symbol:          req.Symbol,
		LongExchangeID:  req.LongExchangeID,
		ShortExchangeID: req.ShortExchangeID,
		SizeType:        sizeType,
		RequestedSize:   requestedSize,
		PortionSize:     portionSize,
		Steps:           steps,
		BaseQtyTotal:    baseQtyTotal,
		BaseQtyStep:     baseQtyStep,
		RequiredBaseQty: commonOrderQty(longLeg, shortLeg),
		Long:            *longLeg,
		Short:           *shortLeg,
		RulesVersion:    "market-metadata-v3",
		Errors:          errs,
		Warnings:        warns,
		CanOpen:         len(errs) == 0,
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

func bestTickerPrice(t *domain.Ticker) decimal.Decimal {
	if t == nil {
		return decimal.Zero
	}
	if t.Price.GreaterThan(decimal.Zero) {
		return t.Price
	}
	if t.Ask.GreaterThan(decimal.Zero) {
		return t.Ask
	}
	if t.Bid.GreaterThan(decimal.Zero) {
		return t.Bid
	}
	return decimal.Zero
}

// preflightLeg sizes one leg of a position. It returns the market it read, so
// the caller can check that the two legs are the same instrument.
func (h *Handler) preflightLeg(
	ctx context.Context,
	symbol, exchangeID string,
	baseQtyTotal, baseQtyStep decimal.Decimal,
) (*legOpenPreflight, domain.Market, error) {
	m, err := h.store.GetMarket(ctx, exchangeID, symbol)
	if err != nil {
		return nil, domain.Market{}, fmt.Errorf("load market %s/%s: %w", exchangeID, symbol, err)
	}
	if m == nil {
		return nil, domain.Market{}, fmt.Errorf("market %s/%s not found", exchangeID, symbol)
	}
	t, err := h.store.GetTicker(ctx, exchangeID, symbol)
	if err != nil {
		return nil, domain.Market{}, fmt.Errorf("load ticker %s/%s: %w", exchangeID, symbol, err)
	}
	if t == nil {
		return nil, domain.Market{}, fmt.Errorf("ticker %s/%s not found", exchangeID, symbol)
	}

	price := bestTickerPrice(t)
	if price.LessThanOrEqual(decimal.Zero) {
		return nil, domain.Market{}, fmt.Errorf("ticker %s/%s has no positive price", exchangeID, symbol)
	}

	contractSize := m.ContractSize
	if contractSize.LessThanOrEqual(decimal.Zero) {
		contractSize = decimal.NewFromInt(1)
	}

	contractsTotal := baseQtyTotal.Div(contractSize)
	contractsStep := baseQtyStep.Div(contractSize)
	notionalTotal := baseQtyTotal.Mul(price)
	notionalStep := baseQtyStep.Mul(price)

	minContracts := m.MinAmount
	if !minContracts.IsPositive() {
		// No minimum reported: one step is the smallest order there is.
		minContracts = m.AmountStep
	}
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
		ExchangeID:        exchangeID,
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
	}, *m, nil
}

// validateInstrumentIdentity rejects a position whose two legs are not verified
// as the same instrument, or whose legs are not ordinary trading contracts. The
// CCXT symbol is built from the ticker alone, so two assets that share one (ON
// is a stock on Bybit and a coin on Binance) pass every other check here, and a
// contract that is settling or pre-market passes them too (issue #50).
//
// The check is advisory, like the rest of the preflight: creating a position
// does not run it (issue #48).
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

func warnMarginConfig(req preflightOpenRequest) []openPreflightItem {
	warns := make([]openPreflightItem, 0, 2)

	// Warn when leverage > 1 but no margin_capital provided — the position will
	// use full notional collateral which is inefficient for isolated margin.
	if req.Leverage > 1 && req.MarginCapital == "" {
		warns = append(warns, openPreflightItem{
			Code:    "missing_margin_capital",
			Field:   "margin_capital",
			Message: fmt.Sprintf("leverage %d is set but margin_capital is not provided; isolated margin will default to full notional, which is inefficient", req.Leverage),
		})
	}

	// Warn when isolated margin mode is requested but no margin_capital is given.
	if req.MarginMode == "isolated" && req.MarginCapital == "" {
		warns = append(warns, openPreflightItem{
			Code:    "isolated_no_capital",
			Field:   "margin_capital",
			Message: "margin_mode is 'isolated' but margin_capital is not provided; position may open with unintended collateral",
		})
	}

	return warns
}

// warnUnknownAmountStep reports the legs whose required quantity could not be
// rounded to an order size.
func warnUnknownAmountStep(legs ...*legOpenPreflight) []openPreflightItem {
	var warns []openPreflightItem
	for _, leg := range legs {
		if leg.AmountStep.IsPositive() {
			continue
		}
		warns = append(warns, openPreflightItem{
			Code:     "unknown_amount_step",
			Exchange: leg.ExchangeID,
			Field:    "amount_step",
			Message:  fmt.Sprintf("%s market metadata has no amount step; the required quantity is not rounded to an order size", leg.ExchangeID),
		})
	}
	return warns
}

func validateLegOpen(leg *legOpenPreflight) []openPreflightItem {
	errOut := make([]openPreflightItem, 0, 4)

	if leg.ContractsStep.LessThan(leg.MinContracts) {
		errOut = append(errOut, openPreflightItem{
			Code:     "min_contracts",
			Exchange: leg.ExchangeID,
			Field:    "contracts_step",
			Message:  fmt.Sprintf("step contracts %s is below minimum %s", leg.ContractsStep, leg.MinContracts),
		})
	}

	if leg.MinCost.GreaterThan(decimal.Zero) && leg.NotionalStep.LessThan(leg.MinCost) {
		errOut = append(errOut, openPreflightItem{
			Code:     "min_cost",
			Exchange: leg.ExchangeID,
			Field:    "notional_step",
			Message:  fmt.Sprintf("step notional %s is below minimum cost %s", leg.NotionalStep, leg.MinCost),
		})
	}

	if leg.MinNotional.GreaterThan(decimal.Zero) && leg.NotionalStep.LessThan(leg.MinNotional) {
		errOut = append(errOut, openPreflightItem{
			Code:     "min_notional",
			Exchange: leg.ExchangeID,
			Field:    "notional_step",
			Message:  fmt.Sprintf("step notional %s is below minimum notional %s", leg.NotionalStep, leg.MinNotional),
		})
	}

	return errOut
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
	baseStep := leastCommonMultiple(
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

// leastCommonMultiple returns the smallest positive number that is a whole
// multiple of both a and b. An argument that is not positive is ignored.
func leastCommonMultiple(a, b decimal.Decimal) decimal.Decimal {
	if !a.IsPositive() {
		return b
	}
	if !b.IsPositive() {
		return a
	}
	// Scaled by the finer of the two exponents, both are integers.
	exp := min(a.Exponent(), b.Exponent())
	x, y := a.Shift(-exp).BigInt(), b.Shift(-exp).BigInt()
	lcm := new(big.Int).Quo(x, new(big.Int).GCD(nil, nil, x, y))
	return decimal.NewFromBigInt(lcm.Mul(lcm, y), exp)
}
