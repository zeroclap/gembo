package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/moveplan"
	"github.com/zeroclap/gembo/internal/pkg/rebalance"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
)

// Where a user wants each coin to be, how far it has drifted, and which moves
// would close the gaps (issue #382). It suggests: the operator makes a move at
// the venue, if at all, and Gembo moves nothing.

// suggestedMoveView is a suggested move with how it would be made now: its plan.
type suggestedMoveView struct {
	rebalance.Move
	Network     string              `json:"network"`
	NetworkName string              `json:"network_name"`
	Fee         decimal.NullDecimal `json:"fee"`
	Arrives     decimal.NullDecimal `json:"arrives"`
	// Possible says that it can be planned, and Blockers why not.
	Possible bool     `json:"possible"`
	Blockers []string `json:"blockers"`
}

type rebalanceReportView struct {
	Settings domain.RebalanceSettings `json:"settings"`
	Report   rebalance.Report         `json:"report"`
	Moves    []suggestedMoveView      `json:"moves"`
}

// rebalanceRequest are the settings of a coin. A threshold left out takes its
// default.
type rebalanceRequest struct {
	Targets      map[string]decimal.Decimal `json:"targets"`
	BufferAmount *decimal.Decimal           `json:"buffer_amount"`
	BufferPct    *decimal.Decimal           `json:"buffer_pct"`
	DriftPct     *decimal.Decimal           `json:"drift_pct"`
	DriftAmount  *decimal.Decimal           `json:"drift_amount"`
}

// settings are what a request states, or why it is refused.
func (r rebalanceRequest) settings(userID, coin string) (domain.RebalanceSettings, error) {
	out := domain.RebalanceSettings{UserID: userID, Coin: coin, Targets: r.Targets, UpdatedAt: time.Now().UTC()}
	out.DriftPct, out.DriftAmount = rebalance.Defaults(coin)
	if len(r.Targets) == 0 {
		return out, fmt.Errorf("name the share of at least one venue")
	}
	sum := decimal.Zero
	for venue, pct := range r.Targets {
		if !slices.Contains(venueaccounts.Covered, venue) {
			return out, fmt.Errorf("%q is not a venue whose wallets Gembo reads", venue)
		}
		if !pct.IsPositive() {
			return out, fmt.Errorf("the share of %s must be above zero: leave a venue out to keep it outside", venue)
		}
		sum = sum.Add(pct)
	}
	// Thirds do not add up to 100 exactly.
	if sum.Sub(decimal.NewFromInt(100)).Abs().GreaterThan(decimal.New(1, -1)) {
		return out, fmt.Errorf("the shares add up to %s, not 100", sum)
	}
	for _, f := range []struct {
		name string
		from *decimal.Decimal
		to   *decimal.Decimal
		most int64 // 0 for no limit
	}{
		{"buffer_amount", r.BufferAmount, &out.BufferAmount, 0},
		{"buffer_pct", r.BufferPct, &out.BufferPct, 1000},
		{"drift_pct", r.DriftPct, &out.DriftPct, 100},
		{"drift_amount", r.DriftAmount, &out.DriftAmount, 0},
	} {
		if f.from == nil {
			continue
		}
		if f.from.IsNegative() || f.most > 0 && f.from.GreaterThan(decimal.NewFromInt(f.most)) {
			return out, fmt.Errorf("%s is out of range", f.name)
		}
		*f.to = *f.from
	}
	return out, nil
}

func (h *Handler) handleRebalance(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	coin, err := queryCoin(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	out, err := h.rebalanceReports(r.Context(), au.ID, coin)
	if err != nil {
		accountsError(w, "work out the rebalance", err)
		return
	}
	writeOK(w, out)
}

func (h *Handler) rebalanceReports(ctx context.Context, userID, coin string) ([]rebalanceReportView, error) {
	settings, err := h.transfers.ListRebalanceSettings(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := []rebalanceReportView{}
	if len(settings) == 0 {
		return out, nil
	}
	h.followTransfers(ctx, userID)
	u, err := h.loadAccounts(ctx, userID)
	if err != nil {
		return nil, err
	}
	trades := map[string]bool{}
	for _, c := range u.creds {
		trades[c.VenueAccountID] = true
	}
	for _, s := range settings {
		if coin != "" && s.Coin != coin {
			continue
		}
		in, err := h.moveInput(ctx, userID, s.Coin, u)
		if err != nil {
			return nil, err
		}
		accounts := make([]rebalance.Account, 0, len(in.Accounts))
		for _, a := range in.Accounts {
			accounts = append(accounts, rebalance.Account{
				ID: a.ID, ExchangeID: a.ExchangeID, Name: a.Name, Snapshot: a.Snapshot, Trades: trades[a.ID],
			})
		}
		report := rebalance.Of(rebalance.Input{Settings: s, Accounts: accounts, Need: in.Need, Open: in.Open, Now: in.Now})
		view := rebalanceReportView{Settings: s, Report: report, Moves: []suggestedMoveView{}}
		for _, m := range report.Moves {
			in.Amount, in.FromID, in.ToID = m.Amount, m.From.AccountID, m.To.AccountID
			plan := moveplan.Make(in)
			view.Moves = append(view.Moves, suggestedMoveView{
				Move: m, Network: plan.Network, NetworkName: plan.NetworkName, Fee: plan.Fee, Arrives: plan.Arrives,
				Possible: plan.Possible, Blockers: plan.Blockers,
			})
		}
		out = append(out, view)
	}
	return out, nil
}

func (h *Handler) handleSetRebalance(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	coin, err := parseCoin(r.PathValue("coin"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var req rebalanceRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	s, err := req.settings(au.ID, coin)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := h.transfers.SetRebalanceSettings(r.Context(), s); err != nil {
		accountsError(w, "store the settings", err)
		return
	}
	writeOK(w, s)
}

func (h *Handler) handleDeleteRebalance(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	coin, err := parseCoin(r.PathValue("coin"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	found, err := h.transfers.DeleteRebalanceSettings(r.Context(), au.ID, coin)
	if err != nil {
		accountsError(w, "remove the settings", err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "not_found", "no targets are set for "+coin)
		return
	}
	writeOK(w, map[string]string{"coin": coin})
}
