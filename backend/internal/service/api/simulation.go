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

	// Parse optional enter_at, which must leave some of the hold.
	if req.EnterAt != "" {
		enterAt, eerr := time.Parse(time.RFC3339, req.EnterAt)
		if eerr != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "enter_at must be an RFC 3339 time")
			return
		}
		hold := simReq.HoldHours
		if !hold.IsPositive() {
			hold = arbitrage.DefaultHoldHours
		}
		wait := decimal.NewFromFloat(time.Until(enterAt).Hours())
		if !wait.IsPositive() || !wait.LessThan(hold) {
			writeErr(w, http.StatusBadRequest, "bad_request", "enter_at must be ahead, and before the end of the hold, which is counted from now")
			return
		}
		simReq.EnterAt = enterAt.UTC()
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
	long, short, err := h.paidLegs(r.Context(), req.Symbol, arb.Funding.Long, arb.Funding.Short)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	result.FundingRange24h = fundinghistory.Range24h(long, short, arb.Funding.NetRate8h, now)
	result.RecentPayments = fundinghistory.Recent(long, short, now)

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

// paidLegs are both legs of a pair with what is stored of what they paid, read as
// the arbitrage worker reads it (issue #170). One pair is read for each request.
func (h *Handler) paidLegs(ctx context.Context, symbol string, long, short domain.ArbitrageLeg) (l, s fundinghistory.Leg, err error) {
	read := func(leg domain.ArbitrageLeg) (fundinghistory.Leg, error) {
		var stored map[string]domain.ContractFundingHistory
		if h.paidHistory != nil {
			var err error
			if stored, err = h.paidHistory.FundingHistories(ctx, leg.ExchangeID, []string{symbol}); err != nil {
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
