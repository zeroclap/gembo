package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
	"github.com/zeroclap/gembo/internal/pkg/fundinghistory"
)

// simulateRequest is the JSON body for the simulate endpoint.
type simulateRequest struct {
	Symbol          string `json:"symbol"`
	LongExchangeID  string `json:"long_exchange_id"`
	ShortExchangeID string `json:"short_exchange_id"`
	PositionSize    string `json:"position_size"`
	Quantity        string `json:"quantity"`
	SizeType        string `json:"size_type"`    // "price" (default) or "quantity"
	SlippagePct     string `json:"slippage_pct"` // allowance beyond the books, optional
	HoldHours       string `json:"hold_hours"`   // hold period in hours (e.g. "30"), optional
}

// allowanceOf reads a simulation's slippage_pct: what is charged on top of the
// books, for movement between reading them and filling. None is zero.
func allowanceOf(value string) (decimal.Decimal, error) {
	if value == "" {
		return decimal.Zero, nil
	}
	return decimal.NewFromString(value)
}

// handleSimulateFundingArbitrage runs a P&L simulation on a specific
// funding arbitrage opportunity using the caller-provided position size. The
// cost of filling it comes from both venues' books (issue #176).
func (h *Handler) handleSimulateFundingArbitrage(w http.ResponseWriter, r *http.Request) {
	var req simulateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}

	if req.Symbol == "" || req.LongExchangeID == "" || req.ShortExchangeID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "symbol, long_exchange_id, and short_exchange_id are required")
		return
	}

	sizeType := domain.SizeType(req.SizeType)
	if sizeType == "" {
		sizeType = domain.SizeTypePrice // default
	}
	if sizeType != domain.SizeTypePrice && sizeType != domain.SizeTypeQuantity {
		writeErr(w, http.StatusBadRequest, "bad_request", "size_type must be \"price\" or \"quantity\"")
		return
	}

	slippagePct, err := allowanceOf(req.SlippagePct)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "slippage_pct must be a valid number")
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
			writeErr(w, http.StatusBadRequest, "bad_request", "hold_hours must be a non-negative number")
			return
		}
		simReq.HoldHours = holdHours
	}

	switch sizeType {
	case domain.SizeTypeQuantity:
		qty, qerr := decimal.NewFromString(req.Quantity)
		if qerr != nil || !qty.IsPositive() {
			writeErr(w, http.StatusBadRequest, "bad_request", "quantity must be a positive number when size_type is \"quantity\"")
			return
		}
		simReq.Quantity = qty
	default:
		positionSize, perr := decimal.NewFromString(req.PositionSize)
		if perr != nil || !positionSize.IsPositive() {
			writeErr(w, http.StatusBadRequest, "bad_request", "position_size must be a positive number")
			return
		}
		simReq.PositionSize = positionSize
	}

	// Look up the arbitrage opportunity.
	arb, err := h.arbitrageFor(r.Context(), domain.ArbitrageTypeFunding, req.Symbol, req.LongExchangeID, req.ShortExchangeID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if arb == nil {
		writeErr(w, http.StatusNotFound, "not_found", "arbitrage opportunity not found")
		return
	}

	depth, issues, err := h.simulationDepth(r.Context(), req.Symbol, req.LongExchangeID, req.ShortExchangeID,
		arbitrage.SimulatedQuantity(*arb.Funding, simReq))
	if err != nil {
		writeDepthError(w, err)
		return
	}

	now := time.Now().UTC()
	result := arbitrage.Simulate(*arb.Funding, simReq, depth, now)
	result.DepthIssues = issues
	result.FundingRange24h, err = h.fundingRange24h(r.Context(), req.Symbol, *arb.Funding, now)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	writeOK(w, result)
}

// writeDepthError answers a request whose books could not be read at all.
func writeDepthError(w http.ResponseWriter, err error) {
	var refused *depthRefused
	if errors.As(err, &refused) {
		writeDepthRefused(w, refused)
		return
	}
	writeErr(w, http.StatusInternalServerError, "internal", err.Error())
}

// FundingHistoryReader reads what market-data-collector stored of contracts'
// funding history (issue #169). The Redis store implements it.
type FundingHistoryReader interface {
	FundingHistories(ctx context.Context, exchangeID string, symbols []string) (map[string]domain.ContractFundingHistory, error)
}

// WithFundingHistory has the funding simulation say what the pair paid over the
// last 24 hours. Without it that is served as not yet backfilled.
func WithFundingHistory(r FundingHistoryReader) HandlerOption {
	return func(h *Handler) { h.paidHistory = r }
}

// fundingRange24h is what the pair paid, read as the arbitrage worker reads it
// (issue #170). One pair is read for each request.
func (h *Handler) fundingRange24h(
	ctx context.Context, symbol string, pair domain.FundingArbitrage, now time.Time,
) (domain.FundingRange24h, error) {
	var legs [2]fundinghistory.Leg
	for i, leg := range []domain.ArbitrageLeg{pair.Long, pair.Short} {
		var stored map[string]domain.ContractFundingHistory
		if h.paidHistory != nil {
			var err error
			if stored, err = h.paidHistory.FundingHistories(ctx, leg.ExchangeID, []string{symbol}); err != nil {
				return domain.FundingRange24h{}, err
			}
		}
		legs[i] = fundinghistory.LegOf(leg, stored[symbol])
	}
	return fundinghistory.Range24h(legs[0], legs[1], pair.NetRate8h, now), nil
}
