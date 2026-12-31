package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marginneed"
	"github.com/zeroclap/gembo/internal/pkg/moveplan"
	"github.com/zeroclap/gembo/internal/pkg/moves"
	"github.com/zeroclap/gembo/internal/pkg/networks"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
	"github.com/zeroclap/gembo/internal/pkg/tracking"
	"github.com/zeroclap/gembo/internal/store"
)

// Planning a move of money the operator makes by hand, and following it until it
// arrives (issue #382). Nothing here sends anything to a venue, or asks one
// anything: a plan is worked out from what was last read, and a transfer is
// followed through the movements that were stored.

const (
	// maxOpenTransfers is the most a user can have followed at once.
	maxOpenTransfers = 50
	// endedShown is how long an ended transfer is in the list without ?all.
	endedShown = 24 * time.Hour
)

// WithTransfers sets the store of declared transfers and rebalance settings.
func WithTransfers(ts store.TransferStore) HandlerOption {
	return func(h *Handler) { h.transfers = ts }
}

// transferView is a transfer as the API serves it. Movements are the records its
// steps were matched with and those it could be matched with; they are served of
// one transfer only, not in the list.
type transferView struct {
	domain.Transfer
	FromName  string            `json:"from_name"`
	ToName    string            `json:"to_name"`
	Movements []domain.Movement `json:"movements"`
	// Calls are the calls to the venue of a move Gembo sends, with whose key
	// each is made, and Digest what confirming the rest of it names (issue
	// #384); none for a move made by hand.
	Calls  []moveCallView `json:"calls"`
	Digest string         `json:"digest"`
}

// transferRequest declares a move the operator is making or has made.
type transferRequest struct {
	From       string            `json:"from"`
	FromWallet string            `json:"from_wallet"`
	To         string            `json:"to"`
	ToWallet   string            `json:"to_wallet"`
	Coin       string            `json:"coin"`
	Amount     decimal.Decimal   `json:"amount"`
	Network    string            `json:"network"`
	Origin     domain.MoveOrigin `json:"origin"`
	Purpose    string            `json:"purpose"`
}

type matchRequest struct {
	MovementIDs []string `json:"movement_ids"`
}

// transferRefusal is why a change of a transfer was not made.
type transferRefusal struct {
	status        int
	code, message string
}

func (r *transferRefusal) Error() string { return r.message }

func refuseTransfer(status int, code, format string, args ...any) *transferRefusal {
	return &transferRefusal{status, code, fmt.Sprintf(format, args...)}
}

func transferError(w http.ResponseWriter, what string, err error) {
	var no *transferRefusal
	if errors.As(err, &no) {
		writeErr(w, no.status, no.code, no.message)
		return
	}
	accountsError(w, what, err)
}

func (h *Handler) requireTransfers(w http.ResponseWriter) bool {
	if !h.requireVenueAccounts(w) {
		return false
	}
	if h.transfers == nil || h.positionStore == nil || h.dealStore == nil || h.workStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "transfers_unavailable", "transfers require a configured database")
		return false
	}
	return true
}

// checkMove refuses a move that is not one: the same fields as a plan takes.
func checkMove(m *transferRequest) *transferRefusal {
	var err error
	if m.Coin, err = parseCoin(m.Coin); err != nil {
		return refuseTransfer(http.StatusBadRequest, "invalid_request", "%s", err)
	}
	m.Network = strings.ToLower(strings.TrimSpace(m.Network))
	wallets := []string{"", domain.WalletFunding, domain.WalletSpot, domain.WalletTrading}
	switch _, known := networks.ByID(m.Network); {
	case m.From == "" || m.To == "":
		return refuseTransfer(http.StatusBadRequest, "invalid_request", "name the account it leaves and the account it goes to")
	case !m.Amount.IsPositive():
		return refuseTransfer(http.StatusBadRequest, "invalid_request", "the amount must be above zero")
	case !slices.Contains(wallets, m.FromWallet) || !slices.Contains(wallets, m.ToWallet):
		return refuseTransfer(http.StatusBadRequest, "invalid_request", "a wallet is funding, spot or trading")
	case m.Network != "" && !known:
		return refuseTransfer(http.StatusBadRequest, "invalid_request", "%q is not a network Gembo knows (gembo wallets networks)", m.Network)
	}
	return nil
}

// moveInput is what a plan of a move of the user's is worked out from.
func (h *Handler) moveInput(ctx context.Context, userID, coin string, u userAccounts) (moveplan.Input, error) {
	in := moveplan.Input{Coin: coin, Now: time.Now()}
	snapshots, err := h.wallets.GetAccountSnapshots(ctx, accountIDs(u.accounts))
	if err != nil {
		return in, fmt.Errorf("read wallets: %w", err)
	}
	for _, a := range u.accounts {
		snap := snapshots[a.ID]
		snap.AccountID, snap.ExchangeID = a.ID, a.ExchangeID
		in.Accounts = append(in.Accounts, moveplan.Account{VenueAccount: a, Name: nameOf(a), Snapshot: snap})
	}
	if in.Networks, err = h.wallets.GetVenueNetworks(ctx, networks.Venues); err != nil {
		return in, fmt.Errorf("read networks: %w", err)
	}
	if in.Need, err = h.marginNeed(ctx, userID, u); err != nil {
		return in, fmt.Errorf("work out the margin needed: %w", err)
	}
	settings, err := h.transfers.ListRebalanceSettings(ctx, userID)
	if err != nil {
		return in, fmt.Errorf("read the settings: %w", err)
	}
	for _, s := range settings {
		if s.Coin == coin {
			in.BufferAmount, in.BufferPct = s.BufferAmount, s.BufferPct
		}
	}
	if in.Open, err = h.transfers.ListTransfers(ctx, userID); err != nil {
		return in, fmt.Errorf("read the transfers: %w", err)
	}
	return in, nil
}

// marginNeed is what the user's positions, armed deals and entry orders need of
// each account.
func (h *Handler) marginNeed(ctx context.Context, userID string, u userAccounts) (marginneed.Result, error) {
	var none marginneed.Result
	positions, err := h.positionStore.ListPositions(ctx, domain.PositionFilter{UserID: userID, Status: []domain.PositionStatus{
		domain.PositionStatusPending, domain.PositionStatusOpening, domain.PositionStatusOpen,
		domain.PositionStatusPartiallyOpen, domain.PositionStatusClosing,
	}})
	if err != nil {
		return none, err
	}
	records, err := h.dealStore.ReadDeals(ctx, userID, domain.DealFilter{States: []domain.DealState{domain.DealStateArmed, domain.DealStateProposed}})
	if err != nil {
		return none, err
	}
	armed := make([]domain.Deal, 0, len(records))
	for _, r := range records {
		armed = append(armed, r.Deal)
	}
	orders, err := h.workStore.ListWorkOrders(ctx, userID, false)
	if err != nil {
		return none, err
	}
	accountOf := map[string]string{}
	for _, c := range u.creds {
		accountOf[c.ID] = c.VenueAccountID
	}
	return marginneed.Of(marginneed.Inputs{
		Positions: positions, Armed: armed, Orders: orders,
		Account: func(credentialID string) string { return accountOf[credentialID] },
		Coin:    pnl.SettleCurrency,
		Price: func(exchangeID, symbol string) (decimal.Decimal, bool) {
			t, err := h.store.GetTicker(ctx, exchangeID, symbol)
			if err != nil || t == nil || !t.Price.IsPositive() || t.IsStale(time.Now(), h.quality) {
				return decimal.Zero, false
			}
			return t.Price, true
		},
	}), nil
}

// planMove works out the plan of a move between two of the user's accounts.
func (h *Handler) planMove(ctx context.Context, userID string, m transferRequest, declared bool) (moveplan.Plan, userAccounts, error) {
	u, err := h.loadAccounts(ctx, userID)
	if err != nil {
		return moveplan.Plan{}, u, fmt.Errorf("list accounts: %w", err)
	}
	for _, id := range []string{m.From, m.To} {
		if !slices.ContainsFunc(u.accounts, func(a domain.VenueAccount) bool { return a.ID == id }) {
			return moveplan.Plan{}, u, refuseTransfer(http.StatusNotFound, "not_found", "account not found")
		}
	}
	in, err := h.moveInput(ctx, userID, m.Coin, u)
	if err != nil {
		return moveplan.Plan{}, u, err
	}
	in.Amount, in.Network, in.Declared = m.Amount, m.Network, declared
	in.FromID, in.FromWallet, in.ToID, in.ToWallet = m.From, m.FromWallet, m.To, m.ToWallet
	plan := moveplan.Make(in)
	if plan.AddressMissing {
		// account-data-collector reads the addresses of a coin that was asked about.
		if err := h.wallets.WantCoin(ctx, userID, m.Coin); err != nil {
			slog.Warn("remember a coin that was asked about", "coin", m.Coin, "error", err)
		}
	}
	return plan, u, nil
}

func (h *Handler) handlePlanTransfer(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	q := r.URL.Query()
	amount, err := decimal.NewFromString(q.Get("amount"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", "amount must be a number")
		return
	}
	m := transferRequest{From: q.Get("from"), FromWallet: q.Get("from_wallet"), To: q.Get("to"), ToWallet: q.Get("to_wallet"),
		Coin: q.Get("coin"), Amount: amount, Network: q.Get("network")}
	if no := checkMove(&m); no != nil {
		writeErr(w, no.status, "invalid_query", no.message)
		return
	}
	plan, _, err := h.planMove(r.Context(), au.ID, m, false)
	if err != nil {
		transferError(w, "plan the move", err)
		return
	}
	writeOK(w, plan)
}

func (h *Handler) handleCreateTransfer(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	var req transferRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "invalid JSON body")
		return
	}
	if no := checkMove(&req); no != nil {
		writeErr(w, no.status, no.code, no.message)
		return
	}
	req.Purpose = strings.TrimSpace(req.Purpose)
	if req.Origin == "" {
		req.Origin = domain.OriginPlanned
	}
	switch {
	case !slices.Contains([]domain.MoveOrigin{domain.OriginPlanned, domain.OriginRebalancing, domain.OriginArbitrage}, req.Origin):
		writeErr(w, http.StatusBadRequest, "invalid_request", "an origin is planned, rebalancing or arbitrage")
		return
	case utf8.RuneCountInString(req.Purpose) > maxPurpose || strings.ContainsFunc(req.Purpose, unicode.IsControl):
		writeErr(w, http.StatusBadRequest, "invalid_purpose", fmt.Sprintf("a purpose is one line of %d characters at most", maxPurpose))
		return
	}
	ctx := r.Context()
	plan, u, err := h.planMove(ctx, au.ID, req, true)
	if err != nil {
		transferError(w, "plan the move", err)
		return
	}
	if !plan.Possible {
		writeErr(w, http.StatusUnprocessableEntity, "cannot_follow", strings.Join(plan.Blockers, "; "))
		return
	}
	now := time.Now().UTC()
	t := domain.Transfer{
		Coin: req.Coin, Amount: req.Amount, Network: plan.Network, Origin: req.Origin, Purpose: req.Purpose,
		From:   domain.TransferEnd{AccountID: req.From, ExchangeID: plan.From.ExchangeID, Wallet: req.FromWallet},
		To:     domain.TransferEnd{AccountID: req.To, ExchangeID: plan.To.ExchangeID, Wallet: plan.To.Wallet},
		Status: domain.TransferWaiting, PlannedFee: plan.Fee, PlannedArrives: plan.Arrives,
		Notes: plan.Warnings, Candidates: []string{}, Steps: plan.Steps,
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(tracking.Expiry),
	}
	stored, err := h.transfers.ChangeTransfers(ctx, au.ID, func(all []domain.Transfer) ([]domain.Transfer, error) {
		open := 0
		for _, o := range all {
			if o.Status.Open() {
				open++
			}
		}
		if open >= maxOpenTransfers {
			return nil, refuseTransfer(http.StatusConflict, "too_many_transfers", "%d transfers are followed already: cancel one (gembo transfers cancel)", open)
		}
		return []domain.Transfer{t}, nil
	})
	if err != nil {
		transferError(w, "store the transfer", err)
		return
	}
	h.writeTransfer(w, r.Context(), au.ID, stored[0].ID, u)
}

// followTransfers brings the user's transfers up to the records stored, so that what is
// read is current. A failure is only logged: what was stored is served.
func (h *Handler) followTransfers(ctx context.Context, userID string) {
	if err := tracking.Follow(ctx, h.transfers, h.venueAccounts, userID, time.Now().UTC()); err != nil {
		slog.Warn("follow transfers", "error", err)
	}
}

func viewTransfer(t domain.Transfer, u userAccounts) transferView {
	name := func(end domain.TransferEnd) string {
		for _, a := range u.accounts {
			if a.ID == end.AccountID {
				return nameOf(a)
			}
		}
		return end.ExchangeID + " (an account that is gone)"
	}
	v := transferView{Transfer: t, FromName: name(t.From), ToName: name(t.To), Movements: []domain.Movement{}, Calls: []moveCallView{}}
	if t.Send != nil {
		v.Calls, v.Digest = moveCalls(t.Send.Steps, u), moves.Digest(t.Coin, t.Send.Steps)
	}
	return v
}

// writeTransfer follows the user's transfers and answers with one of them and its
// movements.
func (h *Handler) writeTransfer(w http.ResponseWriter, ctx context.Context, userID, id string, u userAccounts) {
	h.followTransfers(ctx, userID)
	t, err := h.transfers.GetTransfer(ctx, userID, id)
	if err != nil {
		accountsError(w, "read the transfer", err)
		return
	}
	if t == nil {
		writeErr(w, http.StatusNotFound, "not_found", "transfer not found")
		return
	}
	v := viewTransfer(*t, u)
	ids := slices.Clone(t.Candidates)
	for _, s := range t.Steps {
		ids = append(ids, s.MovementIDs...)
	}
	for _, id := range ids {
		m, err := h.venueAccounts.GetMovement(ctx, userID, id)
		if err != nil {
			accountsError(w, "read the movements", err)
			return
		}
		if m != nil {
			v.Movements = append(v.Movements, *m)
		}
	}
	writeOK(w, v)
}

func (h *Handler) handleListTransfers(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	var all bool
	switch r.URL.Query().Get("all") {
	case "", "false":
	case "true":
		all = true
	default:
		writeErr(w, http.StatusBadRequest, "invalid_query", "all must be true or false")
		return
	}
	ctx := r.Context()
	u, err := h.loadAccounts(ctx, au.ID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	h.followTransfers(ctx, au.ID)
	transfers, err := h.transfers.ListTransfers(ctx, au.ID)
	if err != nil {
		accountsError(w, "list transfers", err)
		return
	}
	out := []transferView{}
	for _, t := range transfers {
		if all || t.Status.Open() || time.Since(t.UpdatedAt) < endedShown {
			out = append(out, viewTransfer(t, u))
		}
	}
	writeOK(w, out)
}

func (h *Handler) handleGetTransfer(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	u, err := h.loadAccounts(r.Context(), au.ID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	h.writeTransfer(w, r.Context(), au.ID, r.PathValue("id"), u)
}

// changeTransfer makes one change of a transfer of the user's and answers with it.
// change is given all of them and the one at i, and returns those to store.
func (h *Handler) changeTransfer(w http.ResponseWriter, r *http.Request, userID string,
	change func(all []domain.Transfer, i int) ([]domain.Transfer, error)) {
	ctx, id := r.Context(), r.PathValue("id")
	u, err := h.loadAccounts(ctx, userID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	if _, err := h.transfers.ChangeTransfers(ctx, userID, func(all []domain.Transfer) ([]domain.Transfer, error) {
		i := slices.IndexFunc(all, func(t domain.Transfer) bool { return t.ID == id })
		if i < 0 {
			return nil, refuseTransfer(http.StatusNotFound, "not_found", "transfer not found")
		}
		return change(all, i)
	}); err != nil {
		transferError(w, "change the transfer", err)
		return
	}
	h.writeTransfer(w, ctx, userID, id, u)
}

// ended refuses a change of a transfer that is over. One that expired can still
// be matched, confirmed or cancelled.
func ended(t domain.Transfer) error {
	if t.Status == domain.TransferCredited || t.Status == domain.TransferCancelled {
		return refuseTransfer(http.StatusConflict, "transfer_ended", "the transfer is %s", t.Status)
	}
	return nil
}

func (h *Handler) handleConfirmTransfer(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	h.changeTransfer(w, r, au.ID, func(all []domain.Transfer, i int) ([]domain.Transfer, error) {
		if err := ended(all[i]); err != nil {
			return nil, err
		}
		if err := followingSent(all[i]); err != nil {
			return nil, err
		}
		return []domain.Transfer{tracking.Confirm(all[i], time.Now().UTC())}, nil
	})
}

func (h *Handler) handleCancelTransfer(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	h.changeTransfer(w, r, au.ID, func(all []domain.Transfer, i int) ([]domain.Transfer, error) {
		if err := ended(all[i]); err != nil {
			return nil, err
		}
		t := all[i]
		if t.Send != nil {
			// One that has money on its way is not cancelled: it is followed.
			if err := moves.Cancel(&t, time.Now().UTC()); err != nil {
				return nil, moveState(err)
			}
			return []domain.Transfer{t}, nil
		}
		t.Status, t.Candidates, t.UpdatedAt = domain.TransferCancelled, []string{}, time.Now().UTC()
		return []domain.Transfer{t}, nil
	})
}

func (h *Handler) handleMatchTransfer(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireTransfers(w) {
		return
	}
	var req matchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13)).Decode(&req); err != nil || len(req.MovementIDs) == 0 || len(req.MovementIDs) > 10 {
		writeErr(w, http.StatusBadRequest, "invalid_body", `the body is {"movement_ids": [...]}, ten at most`)
		return
	}
	ctx := r.Context()
	var picked []domain.Movement
	for _, id := range req.MovementIDs {
		m, err := h.venueAccounts.GetMovement(ctx, au.ID, id)
		if err != nil {
			accountsError(w, "read the movement", err)
			return
		}
		if m == nil {
			writeErr(w, http.StatusNotFound, "not_found", "movement "+id+" not found")
			return
		}
		// Following lets go of a failed record, so it would be taken and dropped.
		if m.Status == domain.MovementFailed {
			writeErr(w, http.StatusUnprocessableEntity, "not_a_step", "movement "+id+" failed at the venue: it moved nothing")
			return
		}
		picked = append(picked, *m)
	}
	before, err := h.transfers.ListTransfers(ctx, au.ID)
	if err != nil {
		accountsError(w, "list transfers", err)
		return
	}
	now := time.Now().UTC()
	movements, err := tracking.Load(ctx, h.venueAccounts, au.ID, before, now)
	if err != nil {
		accountsError(w, "read the movements", err)
		return
	}
	movements = append(movements, picked...)
	h.changeTransfer(w, r, au.ID, func(all []domain.Transfer, i int) ([]domain.Transfer, error) {
		return match(all, i, picked, movements, now)
	})
}

// match puts the picked movements on the transfer at i, and follows the rest
// again, since what was taken can settle another.
func match(all []domain.Transfer, i int, picked, movements []domain.Movement, now time.Time) ([]domain.Transfer, error) {
	t := all[i]
	if err := ended(t); err != nil {
		return nil, err
	}
	if err := followingSent(t); err != nil {
		return nil, err
	}
	for _, o := range all {
		if o.ID == t.ID || o.Status == domain.TransferCancelled {
			continue
		}
		for _, s := range o.Steps {
			for _, m := range picked {
				if slices.Contains(s.MovementIDs, m.ID) {
					return nil, refuseTransfer(http.StatusConflict, "movement_taken", "movement %s is transfer %s's", m.ID, o.ID)
				}
			}
		}
	}
	byID := map[string]domain.Movement{}
	for _, m := range movements {
		byID[m.ID] = m
	}
	pinned, err := tracking.Pin(t, picked, byID)
	if err != nil {
		return nil, refuseTransfer(http.StatusUnprocessableEntity, "not_a_step", "%s", err)
	}
	// What the operator says was seen is followed again, however old.
	if pinned.Status == domain.TransferExpired {
		pinned.Status, pinned.ExpiresAt = domain.TransferWaiting, now.Add(tracking.Expiry)
	}
	pinned.UpdatedAt = now
	all = slices.Clone(all)
	all[i] = pinned
	changed := tracking.Advance(all, movements, now)
	if !slices.ContainsFunc(changed, func(c domain.Transfer) bool { return c.ID == pinned.ID }) {
		changed = append(changed, pinned)
	}
	return changed, nil
}
