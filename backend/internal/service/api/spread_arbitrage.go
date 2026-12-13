package api

import (
	"encoding/json"
	"net/http"
	"sort"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/arbitrage"
)

// handleListSpreadArbitrage returns all pre-computed spread arbitrage
// opportunities, sorted by net spread percentage descending.
func (h *Handler) handleListSpreadArbitrage(w http.ResponseWriter, r *http.Request) {
	all, err := h.store.ListArbitrage(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}

	arbs := make([]domain.Arbitrage, 0, len(all))
	for _, a := range all {
		if a.Type == domain.ArbitrageTypeSpread {
			arbs = append(arbs, a)
		}
	}

	sort.Slice(arbs, func(i, j int) bool {
		if arbs[i].Spread == nil || arbs[j].Spread == nil {
			return false
		}
		return arbs[i].Spread.NetSpreadPct.GreaterThan(arbs[j].Spread.NetSpreadPct)
	})

	writeOK(w, arbs)
}

// spreadSimulateRequest is the JSON body for POST /v1/arbitrage/spread/simulate.
type spreadSimulateRequest struct {
	Symbol          string `json:"symbol"`
	BuyExchangeID   string `json:"buy_exchange_id"`
	SellExchangeID  string `json:"sell_exchange_id"`
	PositionSize    string `json:"position_size"`
	TargetSpreadPct string `json:"target_spread_pct"`
	SlippagePct     string `json:"slippage_pct"`
}

// handleSimulateSpreadArbitrage runs a P&L simulation on a specific spread
// arbitrage opportunity.
func (h *Handler) handleSimulateSpreadArbitrage(w http.ResponseWriter, r *http.Request) {
	var req spreadSimulateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}

	if req.Symbol == "" || req.BuyExchangeID == "" || req.SellExchangeID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request",
			"symbol, buy_exchange_id, and sell_exchange_id are required")
		return
	}

	positionSize, err := decimal.NewFromString(req.PositionSize)
	if err != nil || !positionSize.IsPositive() {
		writeErr(w, http.StatusBadRequest, "bad_request",
			"position_size must be a positive number")
		return
	}

	targetSpreadPct, err := decimal.NewFromString(req.TargetSpreadPct)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request",
			"target_spread_pct must be a valid number")
		return
	}

	slippagePct, err := allowanceOf(req.SlippagePct)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request",
			"slippage_pct must be a valid number")
		return
	}

	// Look up the spread arbitrage opportunity.
	arb, err := h.arbitrageFor(r.Context(),
		domain.ArbitrageTypeSpread, req.Symbol, req.BuyExchangeID, req.SellExchangeID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if arb == nil {
		writeErr(w, http.StatusNotFound, "not_found",
			"spread arbitrage opportunity not found")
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

	qty := arbitrage.SpreadQuantity(*arb.Spread, simReq)
	depth, issues, err := h.simulationDepth(r.Context(), req.Symbol, req.BuyExchangeID, req.SellExchangeID, qty)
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

	result := arbitrage.SimulateSpread(*arb.Spread, simReq, depth)
	result.DepthIssues = issues
	writeOK(w, result)
}
