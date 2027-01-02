package marketapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/pkg/envelope"
	"github.com/zeroclap/gembo/internal/pkg/fundinghistory"
)

// SimulateRequest is the JSON body of the funding simulation.
type SimulateRequest struct {
	Symbol          string `json:"symbol"`
	LongExchangeID  string `json:"long_exchange_id"`
	ShortExchangeID string `json:"short_exchange_id"`
	PositionSize    string `json:"position_size"`
	Quantity        string `json:"quantity"`
	SizeType        string `json:"size_type"`    // "price" (default) or "quantity"
	SlippagePct     string `json:"slippage_pct"` // allowance beyond the books, optional
	HoldHours       string `json:"hold_hours"`   // hold period in hours (e.g. "30"), optional
	EnterAt         string `json:"enter_at"`     // RFC 3339; enter then instead of now, optional
}

// allowanceOf reads a simulation's slippage_pct: what is charged on top of the
// books, for movement between reading them and filling. None is zero.
func allowanceOf(value string) (decimal.Decimal, error) {
	if value == "" {
		return decimal.Zero, nil
	}
	return decimal.NewFromString(value)
}

// SimulateFundingArbitrage runs a P&L simulation on a specific funding
// arbitrage opportunity using the caller-provided position size. The cost of
// filling it comes from both venues' books (issue #176), or, without Books, from
// their best prices.
func (h *Handlers) SimulateFundingArbitrage(w http.ResponseWriter, r *http.Request) {
	var req SimulateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}

	if req.Symbol == "" || req.LongExchangeID == "" || req.ShortExchangeID == "" {
		badRequest(w, "symbol, long_exchange_id, and short_exchange_id are required")
		return
	}

	sizeType := domain.SizeType(req.SizeType)
	if sizeType == "" {
		sizeType = domain.SizeTypePrice // default
	}
	if sizeType != domain.SizeTypePrice && sizeType != domain.SizeTypeQuantity {
		badRequest(w, "size_type must be \"price\" or \"quantity\"")
		return
	}

	slippagePct, err := allowanceOf(req.SlippagePct)
	if err != nil {
		badRequest(w, "slippage_pct must be a valid number")
		return
	}

	simReq := domain.SimulationRequest{
		Symbol:          req.Symbol,
		LongExchangeID:  req.LongExchangeID,
		ShortExchangeID: req.ShortExchangeID,
		SizeType:        sizeType,
		SlippagePct:     slippagePct,
	}

	// Parse optional hold_hours.
	if req.HoldHours != "" {
		holdHours, herr := decimal.NewFromString(req.HoldHours)
		if herr != nil || holdHours.IsNegative() {
			badRequest(w, "hold_hours must be a non-negative number")
			return
		}
		simReq.HoldHours = holdHours
	}

	// Parse optional enter_at, which must leave some of the hold.
	if req.EnterAt != "" {
		enterAt, eerr := time.Parse(time.RFC3339, req.EnterAt)
		if eerr != nil {
			badRequest(w, "enter_at must be an RFC 3339 time")
			return
		}
		hold := simReq.HoldHours
		if !hold.IsPositive() {
			hold = arbitrage.DefaultHoldHours
		}
		wait := decimal.NewFromFloat(time.Until(enterAt).Hours())
		if !wait.IsPositive() || !wait.LessThan(hold) {
			badRequest(w, "enter_at must be ahead, and before the end of the hold, which is counted from now")
			return
		}
		simReq.EnterAt = enterAt.UTC()
	}

	switch sizeType {
	case domain.SizeTypeQuantity:
		qty, qerr := decimal.NewFromString(req.Quantity)
		if qerr != nil || !qty.IsPositive() {
			badRequest(w, "quantity must be a positive number when size_type is \"quantity\"")
			return
		}
		simReq.Quantity = qty
	default:
		positionSize, perr := decimal.NewFromString(req.PositionSize)
		if perr != nil || !positionSize.IsPositive() {
			badRequest(w, "position_size must be a positive number")
			return
		}
		simReq.PositionSize = positionSize
	}

	// Look up the arbitrage opportunity.
	var arb *domain.Arbitrage
	if h.serves(req.LongExchangeID, req.ShortExchangeID) {
		arb, err = ArbitrageFor(r.Context(), h.store, domain.ArbitrageTypeFunding, req.Symbol, req.LongExchangeID, req.ShortExchangeID)
		if err != nil {
			fail(w, err)
			return
		}
	}
	if arb == nil {
		envelope.Fail(w, http.StatusNotFound, "not_found", "arbitrage opportunity not found")
		return
	}

	long, short := arb.Funding.Long, arb.Funding.Short
	depth, issues, err := h.depth(r.Context(), req.Symbol, topOf(long), topOf(short),
		arbitrage.SimulatedQuantity(*arb.Funding, simReq))
	if err != nil {
		writeDepthError(w, err)
		return
	}

	now := time.Now().UTC()
	result := arbitrage.Simulate(*arb.Funding, simReq, depth, now)
	result.DepthIssues = issues
	if h.books == nil {
		result.Depth, result.BestPricesOnly = nil, true
	}
	paidLong, paidShort, err := PaidLegs(r.Context(), h.history, req.Symbol, long, short)
	if err != nil {
		fail(w, err)
		return
	}
	result.FundingRange24h = fundinghistory.Range24h(paidLong, paidShort, arb.Funding.NetRate8h, now)
	result.RecentPayments = fundinghistory.Recent(paidLong, paidShort, now)

	envelope.OK(w, result)
}

// SpreadSimulateRequest is the JSON body of the spread simulation.
type SpreadSimulateRequest struct {
	Symbol          string `json:"symbol"`
	BuyExchangeID   string `json:"buy_exchange_id"`
	SellExchangeID  string `json:"sell_exchange_id"`
	PositionSize    string `json:"position_size"`
	TargetSpreadPct string `json:"target_spread_pct"`
	SlippagePct     string `json:"slippage_pct"`
}

// SimulateSpreadArbitrage runs a P&L simulation on a specific spread arbitrage
// opportunity. Without Books it charges nothing beyond the best prices.
func (h *Handlers) SimulateSpreadArbitrage(w http.ResponseWriter, r *http.Request) {
	var req SpreadSimulateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}

	if req.Symbol == "" || req.BuyExchangeID == "" || req.SellExchangeID == "" {
		badRequest(w, "symbol, buy_exchange_id, and sell_exchange_id are required")
		return
	}

	positionSize, err := decimal.NewFromString(req.PositionSize)
	if err != nil || !positionSize.IsPositive() {
		badRequest(w, "position_size must be a positive number")
		return
	}

	targetSpreadPct, err := decimal.NewFromString(req.TargetSpreadPct)
	if err != nil {
		badRequest(w, "target_spread_pct must be a valid number")
		return
	}

	slippagePct, err := allowanceOf(req.SlippagePct)
	if err != nil {
		badRequest(w, "slippage_pct must be a valid number")
		return
	}

	// Look up the spread arbitrage opportunity.
	var arb *domain.Arbitrage
	if h.serves(req.BuyExchangeID, req.SellExchangeID) {
		arb, err = ArbitrageFor(r.Context(), h.store,
			domain.ArbitrageTypeSpread, req.Symbol, req.BuyExchangeID, req.SellExchangeID)
		if err != nil {
			fail(w, err)
			return
		}
	}
	if arb == nil {
		envelope.Fail(w, http.StatusNotFound, "not_found", "spread arbitrage opportunity not found")
		return
	}

	simReq := domain.SpreadSimulationRequest{
		Symbol:          req.Symbol,
		BuyExchangeID:   req.BuyExchangeID,
		SellExchangeID:  req.SellExchangeID,
		PositionSize:    positionSize,
		TargetSpreadPct: targetSpreadPct,
		SlippagePct:     slippagePct,
	}

	spread := *arb.Spread
	qty := arbitrage.SpreadQuantity(spread, simReq)
	depth, issues, err := h.depth(r.Context(), req.Symbol,
		arbitrage.TopQuote{ExchangeID: req.BuyExchangeID, Bid: spread.BuyBid, Ask: spread.BuyAsk},
		arbitrage.TopQuote{ExchangeID: req.SellExchangeID, Bid: spread.SellBid, Ask: spread.SellAsk},
		qty)
	if err != nil {
		writeDepthError(w, err)
		return
	}
	if !qty.IsPositive() {
		for _, leg := range []struct {
			exchangeID string
			side       domain.PositionSide
		}{{req.BuyExchangeID, domain.PositionSideLong}, {req.SellExchangeID, domain.PositionSideShort}} {
			issues = append(issues, domain.DepthIssue{
				ExchangeID: leg.exchangeID, Side: leg.side, Reason: domain.DepthNoPrice,
				Message: "the opportunity has no price to turn the size into a quantity",
			})
		}
	}

	result := arbitrage.SimulateSpread(spread, simReq, depth)
	result.DepthIssues = issues
	if h.books == nil {
		result.Depth, result.BestPricesOnly = nil, true
	}
	envelope.OK(w, result)
}

// topOf is a funding leg's best bid and ask.
func topOf(leg domain.ArbitrageLeg) arbitrage.TopQuote {
	return arbitrage.TopQuote{ExchangeID: leg.ExchangeID, Bid: leg.Bid, Ask: leg.Ask}
}

// depth is what a simulated size fills at: in the books, or without Books at
// the best prices of the opportunity's quotes. A size of zero fills nothing.
func (h *Handlers) depth(
	ctx context.Context, symbol string, long, short arbitrage.TopQuote, qty decimal.Decimal,
) (*domain.PairDepth, []domain.DepthIssue, error) {
	if h.books != nil {
		return h.books.Depth(ctx, symbol, long.ExchangeID, short.ExchangeID, qty)
	}
	if !qty.IsPositive() {
		return nil, []domain.DepthIssue{}, nil
	}
	return arbitrage.BestPrices(long, short, qty)
}

// writeDepthError answers a request whose books could not be read at all.
func writeDepthError(w http.ResponseWriter, err error) {
	var busy *Busy
	if errors.As(err, &busy) {
		WriteBusy(w, busy)
		return
	}
	fail(w, err)
}

// PaidLegs are both legs of a pair with what is stored of what they paid, read
// as the arbitrage worker reads it (issue #170). One pair is read for each call.
// A nil history reads as nothing stored.
func PaidLegs(
	ctx context.Context, history FundingHistory, symbol string, long, short domain.ArbitrageLeg,
) (l, s fundinghistory.Leg, err error) {
	read := func(leg domain.ArbitrageLeg) (fundinghistory.Leg, error) {
		var stored map[string]domain.ContractFundingHistory
		if history != nil {
			var err error
			if stored, err = history.FundingHistories(ctx, leg.ExchangeID, []string{symbol}); err != nil {
				return fundinghistory.Leg{}, err
			}
		}
		return fundinghistory.LegOf(leg, stored[symbol]), nil
	}
	if l, err = read(long); err != nil {
		return l, s, err
	}
	s, err = read(short)
	return l, s, err
}
