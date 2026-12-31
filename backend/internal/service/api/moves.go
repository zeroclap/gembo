package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/moveplan"
	"github.com/zeroclap/gembo/internal/pkg/moves"
	"github.com/zeroclap/gembo/internal/pkg/transferguard"
	"github.com/zeroclap/gembo/internal/pkg/transferkey"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
	"github.com/zeroclap/gembo/internal/store"
)

// Moves that Gembo sends between wallets and between accounts of one venue
// (issue #384, phase 3 of #344). The api plans, shows and records a user's
// confirmation; wallet-manager alone sends, and checks everything again before
// it does. The api holds no key that can move money and calls no venue that
// could.

// managerSilent is how long wallet-manager may be quiet before the api takes it
// as not running: it publishes what it enforces every 15 s.
const managerSilent = time.Minute

// WithMoves sets the store of what sending a move needs.
func WithMoves(ms store.MoveStore) HandlerOption {
	return func(h *Handler) { h.moveStore = ms }
}

// WithTransferKeySealer sets what seals a transfer key, which only
// wallet-manager can open again. Without one no transfer key is stored.
func WithTransferKeySealer(s *transferkey.Sealer) HandlerOption {
	return func(h *Handler) { h.transferSealer = s }
}

// sendingView is what the server does with a confirmed move now.
type sendingView struct {
	// On is that a confirmed move is sent; in dry_run everything is checked and
	// nothing sent.
	On            bool       `json:"on"`
	Mode          string     `json:"mode"`
	InternalMoves bool       `json:"internal_moves"`
	SeenAt        *time.Time `json:"seen_at"`
	// Problem is why it does not, "" when it does.
	Problem string `json:"problem"`
}

// sending reads what wallet-manager published of what it enforces.
func (h *Handler) sending(ctx context.Context) (sendingView, transferguard.Settings, error) {
	var settings transferguard.Settings
	v := sendingView{Mode: string(transferguard.ModeOff)}
	raw, at, err := h.moveStore.WalletManager(ctx)
	if err != nil {
		return v, settings, err
	}
	if raw == nil || time.Since(at) > managerSilent {
		if raw != nil {
			v.SeenAt = &at
		}
		v.Problem = "wallet-manager, which sends moves, is not running on this server"
		return v, settings, nil
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return v, settings, fmt.Errorf("read wallet-manager's settings: %w", err)
	}
	v.SeenAt, v.Mode, v.InternalMoves = &at, string(settings.Mode), settings.InternalMoves
	if no := settings.Halted(false, false); no != nil {
		v.Problem = no.Message + " on this server"
		return v, settings, nil
	}
	v.On = true
	return v, settings, nil
}

func (h *Handler) requireMoves(w http.ResponseWriter) bool {
	if !h.requireTransfers(w) {
		return false
	}
	if h.moveStore == nil || h.guardStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "moves_unavailable", "moving money requires a configured database")
		return false
	}
	return true
}

// mayMove reads whether the user may move money, now and not from the token.
func (h *Handler) mayMove(ctx context.Context, userID string) (bool, error) {
	u, err := h.userStore.GetUserByID(ctx, userID)
	if err != nil {
		return false, err
	}
	return u != nil && u.CanMoveFunds, nil
}

const notAllowedToMove = "your user may not move money (users.can_move_funds)"

func (h *Handler) requireMayMove(w http.ResponseWriter, ctx context.Context, userID string) bool {
	ok, err := h.mayMove(ctx, userID)
	switch {
	case err != nil:
		accountsError(w, "read the user", err)
		return false
	case !ok:
		writeErr(w, http.StatusForbidden, "moves_not_allowed", notAllowedToMove)
		return false
	}
	return true
}

// moveCallView is one call wallet-manager would make, and with whose key.
type moveCallView struct {
	N             int             `json:"n"`
	Kind          string          `json:"kind"`
	ExchangeID    string          `json:"exchange_id"`
	FromAccountID string          `json:"from_account_id"`
	FromName      string          `json:"from_name"`
	FromWallet    string          `json:"from_wallet"`
	ToAccountID   string          `json:"to_account_id"`
	ToName        string          `json:"to_name"`
	ToWallet      string          `json:"to_wallet"`
	Amount        decimal.Decimal `json:"amount"`
	KeyAccountID  string          `json:"key_account_id"`
	KeyName       string          `json:"key_name"`
	KeyTitle      string          `json:"key_title"`
	// State is where the call is, "planned" in a plan, with why it failed or is
	// not known, and what shows that it arrived.
	State  string `json:"state"`
	Reason string `json:"reason"`
	Proof  string `json:"proof"`
}

// moveCalls are the calls of a move as they are shown.
func moveCalls(steps []domain.SendStep, u userAccounts) []moveCallView {
	byID := map[string]domain.VenueAccount{}
	for _, a := range u.accounts {
		byID[a.ID] = a
	}
	title := map[string]string{}
	for _, k := range u.transferKeys {
		title[k.AccountID] = k.Title
	}
	out := []moveCallView{}
	for _, s := range steps {
		out = append(out, moveCallView{
			N: s.N, Kind: string(s.Kind), ExchangeID: s.ExchangeID, FromAccountID: s.FromAccountID, FromName: nameOrNone(byID, s.FromAccountID),
			FromWallet: s.FromWallet, ToAccountID: s.ToAccountID, ToName: nameOrNone(byID, s.ToAccountID), ToWallet: s.ToWallet,
			Amount: s.Amount, KeyAccountID: s.KeyAccountID, KeyName: nameOrNone(byID, s.KeyAccountID), KeyTitle: title[s.KeyAccountID],
			State: string(s.State), Reason: s.Reason, Proof: s.Proof,
		})
	}
	return out
}

// capsView are the caps of a coin and what already counts against them.
type capsView struct {
	Effective config.TransferCaps `json:"effective"`
	Used      transferguard.Usage `json:"used"`
}

// movePlanView is a plan of a move Gembo would send. What keeps it from being
// confirmed is in the blockers of the plan.
type movePlanView struct {
	moveplan.Plan
	Calls []moveCallView `json:"calls"`
	// Digest is what a confirmation of this plan names: a plan that changed has
	// another.
	Digest  string      `json:"digest"`
	Caps    *capsView   `json:"caps"`
	Sending sendingView `json:"sending"`
}

// planned is a plan of a move to be sent, with what a confirmation stores.
type planned struct {
	view  movePlanView
	steps []domain.SendStep
	u     userAccounts
}

// planSend works out a move Gembo would send and everything that keeps it from
// being sent now. wallet-manager asks the same again before each step.
func (h *Handler) planSend(ctx context.Context, userID string, m transferRequest) (out planned, err error) {
	u, err := h.loadAccounts(ctx, userID)
	if err != nil {
		return out, fmt.Errorf("list accounts: %w", err)
	}
	out.u = u
	byID := map[string]domain.VenueAccount{}
	for _, a := range u.accounts {
		byID[a.ID] = a
	}
	for _, id := range []string{m.From, m.To} {
		if _, ok := byID[id]; !ok {
			return out, refuseTransfer(http.StatusNotFound, "not_found", "account not found")
		}
	}
	in, err := h.moveInput(ctx, userID, m.Coin, u)
	if err != nil {
		return out, err
	}
	in.Amount, in.Send = m.Amount, true
	in.FromID, in.FromWallet, in.ToID, in.ToWallet = m.From, m.FromWallet, m.To, m.ToWallet
	plan := moveplan.Make(in)
	out.view = movePlanView{Plan: plan, Calls: []moveCallView{}}
	block := func(format string, args ...any) {
		out.view.Blockers = append(out.view.Blockers, fmt.Sprintf(format, args...))
	}
	defer func() { out.view.Possible = plan.Possible && len(out.view.Blockers) == len(plan.Blockers) }()

	sending, settings, err := h.sending(ctx)
	if err != nil {
		return out, err
	}
	out.view.Sending = sending
	if !sending.On {
		block("%s.", sentence(sending.Problem))
	} else if settings.Mode == transferguard.ModeDryRun {
		out.view.Warnings = append(out.view.Warnings, "The server is in dry run: everything is checked and nothing is sent.")
	}
	may, err := h.mayMove(ctx, userID)
	if err != nil {
		return out, err
	}
	if !may {
		block("%s.", sentence(notAllowedToMove))
	}
	killSwitch, err := h.guardStore.KillSwitch(ctx)
	if err != nil {
		return out, fmt.Errorf("read the kill switch: %w", err)
	}
	if killSwitch.Halted {
		block("The kill switch is on: nothing new is sent.")
	}
	paused, err := h.moveStore.TransferPause(ctx, userID)
	if err != nil {
		return out, err
	}
	if paused != nil {
		block("Your moves are paused (gembo wallets resume).")
	}
	if !plan.Possible {
		return out, nil
	}

	steps, err := moves.SendSteps(plan.Steps, byID, func(id string) bool {
		return slices.ContainsFunc(u.transferKeys, func(k domain.TransferKey) bool { return k.AccountID == id })
	})
	var missing moves.MissingKey
	switch {
	case errors.As(err, &missing):
		for _, line := range strings.Split(err.Error(), "\n") {
			block("%s.", sentence(line))
		}
	case err != nil:
		return out, refuseTransfer(http.StatusUnprocessableEntity, "cannot_send", "%s", err)
	}
	out.steps = steps
	out.view.Digest = moves.Digest(m.Coin, steps)
	out.view.Calls = moveCalls(steps, u)
	blockUnnamed(steps, byID, block)
	err = h.blockSend(ctx, userID, m, settings, &out, block)
	return out, err
}

// blockUnnamed refuses a step that names a sub-account the venue knows by a name
// nobody has given: Binance takes a sub-account by its email.
func blockUnnamed(steps []domain.SendStep, byID map[string]domain.VenueAccount, block func(string, ...any)) {
	for _, s := range steps {
		if s.Kind != domain.TransferStepAccount || s.ExchangeID != "binance" || s.KeyAccountID == "" {
			continue
		}
		for _, id := range []string{s.FromAccountID, s.ToAccountID} {
			if a := byID[id]; a.Kind == domain.VenueAccountSub && a.VenueName == "" {
				block("Set the email Binance knows %s by (gembo accounts set -venue-name).", nameOf(a))
			}
		}
	}
}

// blockSend asks of the steps what wallet-manager asks before it sends them,
// against the balances last read.
func (h *Handler) blockSend(ctx context.Context, userID string, m transferRequest, settings transferguard.Settings, out *planned,
	block func(string, ...any)) error {
	limits, err := h.moveStore.ListTransferLimits(ctx, userID)
	if err != nil {
		return err
	}
	var mine *domain.TransferLimits
	for _, l := range limits {
		if l.Coin == m.Coin {
			mine = &l
		}
	}
	all, err := h.transfers.ListTransfers(ctx, userID)
	if err != nil {
		return err
	}
	usage := moves.Usage(all, m.Coin, m.To, "", time.Now().UTC())
	if out.view.Sending.On {
		if caps, no := settings.Effective(m.Coin, mine); no != nil {
			block("%s.", sentence(no.Message))
		} else {
			out.view.Caps = &capsView{Effective: caps, Used: usage}
			if no := settings.Check(transferguard.Move{Coin: m.Coin, Amount: m.Amount, Limits: mine, Usage: usage}); no != nil {
				block("%s.", sentence(no.Message))
			}
		}
	}
	busy, err := h.moveStore.AccountsBusy(ctx, userID)
	if err != nil {
		return err
	}
	credentials, err := h.moveStore.CredentialAccounts(ctx, userID)
	if err != nil {
		return err
	}
	need, err := moves.ReadNeed(ctx, needSource{h}, userID, credentials, m.Coin)
	if err != nil {
		return fmt.Errorf("work out the margin needed: %w", err)
	}
	snapshots, err := h.wallets.GetAccountSnapshots(ctx, accountIDs(out.u.accounts))
	if err != nil {
		return fmt.Errorf("read wallets: %w", err)
	}
	seen := map[string]bool{}
	for _, s := range out.steps {
		account := out.u.account(s.FromAccountID)
		if !seen[s.FromAccountID] {
			seen[s.FromAccountID] = true
			shared, err := h.moveStore.AccountShared(ctx, userID, s.FromAccountID)
			if err != nil {
				return err
			}
			if shared {
				block("%s is connected by another user too, whose positions Gembo cannot count: it is not moved from.", nameOf(account))
			}
			if busy[s.FromAccountID] != "" {
				out.view.Warnings = append(out.view.Warnings,
					fmt.Sprintf("Something is being done on %s: the move waits until it is over.", nameOf(account)))
			}
		}
		if s.FromWallet != domain.WalletTrading {
			continue
		}
		cover := fmt.Errorf("the trading wallet of %s was not read", nameOf(account))
		for _, w := range snapshots[s.FromAccountID].Wallets {
			if w.Name == s.FromWallet {
				cover = moves.Cover(account, w, m.Coin, s.Amount, need(account))
			}
		}
		if cover != nil {
			block("%s.", sentence(cover.Error()))
		}
	}
	return nil
}

// needSource is what the api has of what a user's accounts need.
type needSource struct{ h *Handler }

func (n needSource) ListPositions(ctx context.Context, f domain.PositionFilter) ([]domain.Position, error) {
	return n.h.positionStore.ListPositions(ctx, f)
}

func (n needSource) ReadDeals(ctx context.Context, userID string, f domain.DealFilter) ([]domain.DealRecord, error) {
	return n.h.dealStore.ReadDeals(ctx, userID, f)
}

func (n needSource) ListWorkOrders(ctx context.Context, userID string, all bool) ([]domain.WorkOrder, error) {
	return n.h.workStore.ListWorkOrders(ctx, userID, all)
}

func (n needSource) ListRebalanceSettings(ctx context.Context, userID string) ([]domain.RebalanceSettings, error) {
	return n.h.transfers.ListRebalanceSettings(ctx, userID)
}

func (u userAccounts) account(id string) domain.VenueAccount {
	for _, a := range u.accounts {
		if a.ID == id {
			return a
		}
	}
	return domain.VenueAccount{}
}

func nameOrNone(byID map[string]domain.VenueAccount, id string) string {
	if a, ok := byID[id]; ok {
		return nameOf(a)
	}
	return ""
}

// sentence starts a line with a capital and ends it with nothing.
func sentence(s string) string {
	s = strings.TrimSuffix(strings.TrimSpace(s), ".")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// parseMove reads the ends, the coin and the amount of a move to be sent.
func parseMove(m *transferRequest) *transferRefusal {
	if m.Network != "" {
		return refuseTransfer(http.StatusBadRequest, "invalid_request", "a move Gembo sends stays inside a venue, over no network")
	}
	return checkMove(m)
}

func (h *Handler) handlePlanMove(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) {
		return
	}
	q := r.URL.Query()
	amount, err := decimal.NewFromString(q.Get("amount"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", "amount must be a number")
		return
	}
	m := transferRequest{From: q.Get("from"), FromWallet: q.Get("from_wallet"), To: q.Get("to"), ToWallet: q.Get("to_wallet"),
		Coin: q.Get("coin"), Amount: amount}
	if no := parseMove(&m); no != nil {
		writeErr(w, no.status, "invalid_query", no.message)
		return
	}
	p, err := h.planSend(r.Context(), au.ID, m)
	if err != nil {
		transferError(w, "plan the move", err)
		return
	}
	writeOK(w, p.view)
}

// moveRequest confirms a plan: the move, and the digest of what was shown.
type moveRequest struct {
	transferRequest
	Digest string `json:"digest"`
}

func (h *Handler) handleCreateMove(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) || !h.requireMayMove(w, r.Context(), au.ID) {
		return
	}
	var req moveRequest
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13))
	body.DisallowUnknownFields()
	if err := body.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "the body holds from, to, coin, amount and the digest of the plan")
		return
	}
	if no := parseMove(&req.transferRequest); no != nil {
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
	p, err := h.planSend(ctx, au.ID, req.transferRequest)
	if err != nil {
		transferError(w, "plan the move", err)
		return
	}
	switch {
	case !p.view.Possible:
		writeErr(w, http.StatusUnprocessableEntity, "cannot_move", strings.Join(p.view.Blockers, " "))
		return
	case req.Digest != p.view.Digest:
		writeErr(w, http.StatusConflict, "plan_changed", "the plan is not the one that was confirmed: look at it again")
		return
	}
	now := time.Now().UTC()
	plan := p.view.Plan
	t := domain.Transfer{
		Coin: req.Coin, Amount: req.Amount, Origin: req.Origin, Purpose: req.Purpose,
		From:   domain.TransferEnd{AccountID: req.From, ExchangeID: plan.From.ExchangeID, Wallet: req.FromWallet},
		To:     domain.TransferEnd{AccountID: req.To, ExchangeID: plan.To.ExchangeID, Wallet: plan.To.Wallet},
		Status: domain.TransferWaiting, Notes: plan.Warnings, Candidates: []string{}, Steps: plan.Steps,
		CreatedAt: now, Send: &domain.Send{Steps: p.steps},
	}
	moves.Approve(&t, now)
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
		transferError(w, "store the move", err)
		return
	}
	h.writeTransfer(w, ctx, au.ID, stored[0].ID, p.u)
}

// sent refuses a change of a move for one that Gembo does not send.
func sent(t domain.Transfer) error {
	if t.Send == nil {
		return refuseTransfer(http.StatusConflict, "not_sent_by_gembo", "Gembo does not send this transfer: it is one made by hand")
	}
	return nil
}

func moveState(err error) error {
	if errors.Is(err, moves.ErrState) {
		return refuseTransfer(http.StatusConflict, "move_state", "%s", err)
	}
	return err
}

// continueRequest confirms the rest of a stopped move.
type continueRequest struct {
	Digest string `json:"digest"`
}

func (h *Handler) handleContinueMove(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) || !h.requireMayMove(w, r.Context(), au.ID) {
		return
	}
	var req continueRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", `the body is {"digest": "..."}`)
		return
	}
	sending, _, err := h.sending(r.Context())
	if err != nil {
		accountsError(w, "read what the server sends", err)
		return
	}
	if !sending.On {
		writeErr(w, http.StatusConflict, "moves_off", sending.Problem)
		return
	}
	h.changeTransfer(w, r, au.ID, func(all []domain.Transfer, i int) ([]domain.Transfer, error) {
		t := all[i]
		if err := sent(t); err != nil {
			return nil, err
		}
		if err := moves.Resumable(t); err != nil {
			return nil, moveState(err)
		}
		if req.Digest != moves.Digest(t.Coin, t.Send.Steps) {
			return nil, refuseTransfer(http.StatusConflict, "plan_changed", "the move is not as it was confirmed: look at it again")
		}
		moves.Resume(&t)
		moves.Approve(&t, time.Now().UTC())
		return []domain.Transfer{t}, nil
	})
}

func (h *Handler) handleStopMove(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) {
		return
	}
	h.changeTransfer(w, r, au.ID, func(all []domain.Transfer, i int) ([]domain.Transfer, error) {
		t := all[i]
		if err := sent(t); err != nil {
			return nil, err
		}
		if !t.Status.Open() {
			return nil, refuseTransfer(http.StatusConflict, "transfer_ended", "the transfer is %s", t.Status)
		}
		moves.Stop(&t, moves.ReasonByUser, time.Now().UTC())
		return []domain.Transfer{t}, nil
	})
}

// resolveRequest is the operator's word on a step whose outcome is not known.
type resolveRequest struct {
	Step int   `json:"step"`
	Sent *bool `json:"sent"`
}

func (h *Handler) handleResolveMove(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) || !h.requireMayMove(w, r.Context(), au.ID) {
		return
	}
	var req resolveRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13)).Decode(&req); err != nil || req.Sent == nil || req.Step < 1 {
		writeErr(w, http.StatusBadRequest, "invalid_body", `the body is {"step": 1, "sent": true} or "sent": false`)
		return
	}
	h.changeTransfer(w, r, au.ID, func(all []domain.Transfer, i int) ([]domain.Transfer, error) {
		t := all[i]
		if err := sent(t); err != nil {
			return nil, err
		}
		if err := moves.Resolve(&t, req.Step, *req.Sent, time.Now().UTC()); err != nil {
			return nil, moveState(err)
		}
		return []domain.Transfer{t}, nil
	})
}

// moveLimitsView is what a user's moves are held to.
type moveLimitsView struct {
	CanMoveFunds bool            `json:"can_move_funds"`
	PausedAt     *time.Time      `json:"paused_at"`
	Sending      sendingView     `json:"sending"`
	Coins        []coinLimitView `json:"coins"`
}

// coinLimitView are the limits of a coin: the user's, the platform's ceiling,
// and the lower of the two, which is what holds; each null without.
type coinLimitView struct {
	Coin      string                 `json:"coin"`
	Limits    *domain.TransferLimits `json:"limits"`
	Ceiling   *config.TransferCaps   `json:"ceiling"`
	Effective *config.TransferCaps   `json:"effective"`
	// Why nothing of it is moved, "" when something is.
	Problem   string          `json:"problem"`
	UsedToday decimal.Decimal `json:"used_today"`
	InTransit decimal.Decimal `json:"in_transit"`
}

func (h *Handler) writeMoveLimits(w http.ResponseWriter, ctx context.Context, userID string) {
	may, err := h.mayMove(ctx, userID)
	if err != nil {
		accountsError(w, "read the user", err)
		return
	}
	v := moveLimitsView{CanMoveFunds: may, Coins: []coinLimitView{}}
	sending, settings, err := h.sending(ctx)
	if err != nil {
		accountsError(w, "read what the server sends", err)
		return
	}
	v.Sending = sending
	if v.PausedAt, err = h.moveStore.TransferPause(ctx, userID); err != nil {
		accountsError(w, "read the pause", err)
		return
	}
	limits, err := h.moveStore.ListTransferLimits(ctx, userID)
	if err != nil {
		accountsError(w, "read the limits", err)
		return
	}
	all, err := h.transfers.ListTransfers(ctx, userID)
	if err != nil {
		accountsError(w, "list transfers", err)
		return
	}
	coins := []string{}
	for _, l := range limits {
		coins = append(coins, l.Coin)
	}
	for coin := range settings.Ceilings {
		coins = append(coins, coin)
	}
	slices.Sort(coins)
	now := time.Now().UTC()
	for _, coin := range slices.Compact(coins) {
		row := coinLimitView{Coin: coin}
		for _, l := range limits {
			if l.Coin == coin {
				row.Limits = &l
			}
		}
		if c, ok := settings.Ceilings[coin]; ok {
			row.Ceiling = &c
		}
		if effective, no := settings.Effective(coin, row.Limits); no != nil {
			row.Problem = no.Message
		} else {
			row.Effective = &effective
		}
		usage := moves.Usage(all, coin, "", "", now)
		row.UsedToday, row.InTransit = usage.Day, usage.InTransit
		v.Coins = append(v.Coins, row)
	}
	writeOK(w, v)
}

func (h *Handler) handleGetMoveLimits(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) {
		return
	}
	h.writeMoveLimits(w, r.Context(), au.ID)
}

// limitsRequest are a user's limits of a coin, all of them.
type limitsRequest struct {
	PerTransfer          decimal.Decimal `json:"per_transfer"`
	PerDay               decimal.Decimal `json:"per_day"`
	PerDestinationPerDay decimal.Decimal `json:"per_destination_per_day"`
	InTransit            decimal.Decimal `json:"in_transit"`
}

func (h *Handler) handleSetMoveLimits(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) || !h.requireMayMove(w, r.Context(), au.ID) {
		return
	}
	coin, err := parseCoin(r.PathValue("coin"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var req limitsRequest
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13))
	body.DisallowUnknownFields()
	if err := body.Decode(&req); err != nil || !req.PerTransfer.IsPositive() || !req.PerDay.IsPositive() ||
		!req.PerDestinationPerDay.IsPositive() || !req.InTransit.IsPositive() {
		writeErr(w, http.StatusBadRequest, "invalid_body", "the limits are per_transfer, per_day, per_destination_per_day and in_transit, each above zero")
		return
	}
	if err := h.moveStore.SetTransferLimits(r.Context(), au.ID, domain.TransferLimits{
		Coin: coin, PerTransfer: req.PerTransfer, PerDay: req.PerDay, PerDestinationPerDay: req.PerDestinationPerDay,
		InTransit: req.InTransit, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		accountsError(w, "set the limits", err)
		return
	}
	h.writeMoveLimits(w, r.Context(), au.ID)
}

// handleDeleteMoveLimits removes a user's limits of a coin, after which none of
// it is moved: it needs no right to move money.
func (h *Handler) handleDeleteMoveLimits(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) {
		return
	}
	coin, err := parseCoin(r.PathValue("coin"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	found, err := h.moveStore.DeleteTransferLimits(r.Context(), au.ID, coin)
	switch {
	case err != nil:
		accountsError(w, "remove the limits", err)
		return
	case !found:
		writeErr(w, http.StatusNotFound, "not_found", "you have no limits for "+coin)
		return
	}
	h.writeMoveLimits(w, r.Context(), au.ID)
}

// handlePauseMoves holds the user's own moves: anyone may.
func (h *Handler) handlePauseMoves(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) {
		return
	}
	if err := h.moveStore.PauseTransfers(r.Context(), au.ID); err != nil {
		accountsError(w, "pause the moves", err)
		return
	}
	h.writeMoveLimits(w, r.Context(), au.ID)
}

func (h *Handler) handleResumeMoves(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) || !h.requireMayMove(w, r.Context(), au.ID) {
		return
	}
	if err := h.moveStore.ResumeTransfers(r.Context(), au.ID); err != nil {
		accountsError(w, "resume the moves", err)
		return
	}
	h.writeMoveLimits(w, r.Context(), au.ID)
}

// followingSent refuses what a person says of a transfer made by hand for one
// Gembo sends, which its own records follow.
func followingSent(t domain.Transfer) error {
	if t.Send != nil {
		return refuseTransfer(http.StatusConflict, "sent_by_gembo",
			"Gembo sends this move and follows it: say what became of a step with gembo transfers resolve")
	}
	return nil
}

// transferKeyView is a key that may move money: what it may do, and none of it.
type transferKeyView struct {
	ID        string          `json:"id"`
	AccountID string          `json:"account_id"`
	Title     string          `json:"title"`
	APIKey    string          `json:"api_key"`
	Check     domain.KeyCheck `json:"check"`
	CreatedAt time.Time       `json:"created_at"`
}

func viewTransferKey(k domain.TransferKey) transferKeyView {
	return transferKeyView{ID: k.ID, AccountID: k.AccountID, Title: k.Title, APIKey: keyMask + k.KeyHint, Check: k.Check,
		CreatedAt: k.CreatedAt}
}

// maskName shows enough of the name a venue knows an account by to tell two
// apart: an email is account data.
func maskName(name string) string {
	if name == "" {
		return ""
	}
	local, host, address := strings.Cut(name, "@")
	r := []rune(local)
	shown := string(r[:min(2, len(r))]) + keyMask
	if address {
		return shown + "@" + host
	}
	return shown
}

// createTransferKeyRequest adds the key that may move money of an account.
type createTransferKeyRequest struct {
	AccountID  string `json:"account_id"`
	Title      string `json:"title"`
	APIKey     string `json:"api_key"`
	APISecret  string `json:"api_secret"`
	Passphrase string `json:"passphrase"`
}

// handleCreateTransferKey stores a key that may move money. It is stored only
// once the venue has said that it is the account's own, that it cannot withdraw
// and that it can move, and it is sealed so that this process cannot open it
// again.
func (h *Handler) handleCreateTransferKey(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) || !h.requireMayMove(w, r.Context(), au.ID) {
		return
	}
	if h.transferSealer == nil {
		writeErr(w, http.StatusServiceUnavailable, "transfer_keys_unavailable",
			"this server keeps no transfer keys: TRANSFER_KEYS_PUBLIC_KEY_BASE64 is not set")
		return
	}
	ctx := r.Context()
	var req createTransferKeyRequest
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13))
	body.DisallowUnknownFields()
	if err := body.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "the body holds account_id, title, api_key, api_secret and passphrase")
		return
	}
	u, err := h.loadAccounts(ctx, au.ID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	account := u.account(req.AccountID)
	if account.ID == "" {
		writeErr(w, http.StatusNotFound, "not_found", "account not found")
		return
	}
	if !slices.Contains(exchanges.MoveVenues, account.ExchangeID) {
		writeErr(w, http.StatusBadRequest, "invalid_key", "Gembo moves money at: "+strings.Join(exchanges.MoveVenues, ", "))
		return
	}
	form, msg := validateCredentialRequest(upsertExchangeCredentialRequest{
		ExchangeID: account.ExchangeID, Title: req.Title, APIKey: req.APIKey, APISecret: req.APISecret, Passphrase: req.Passphrase,
	}, nil)
	if msg != "" {
		writeErr(w, http.StatusBadRequest, "invalid_key", msg)
		return
	}
	if slices.ContainsFunc(u.creds, func(c domain.ExchangeCredential) bool { return c.APIKey == form.APIKey }) ||
		slices.ContainsFunc(u.keys, func(k domain.VenueAccountKey) bool { return k.APIKey == form.APIKey }) {
		writeErr(w, http.StatusConflict, "key_in_use",
			"that key is stored as a trading or a read-only key: make one of its own that moves money and does nothing else")
		return
	}
	shared, err := h.moveStore.AccountShared(ctx, au.ID, account.ID)
	if err != nil {
		accountsError(w, "read who has the account", err)
		return
	}
	if shared {
		writeErr(w, http.StatusConflict, "account_shared",
			"another user has this account too: an account that money is moved from is one user's")
		return
	}
	info, err := h.inspect(ctx, domain.CredentialKey{
		ExchangeID: form.ExchangeID, APIKey: form.APIKey, APISecret: form.APISecret, Passphrase: form.Passphrase,
	})
	if errors.Is(err, errNoInspector) {
		writeErr(w, http.StatusServiceUnavailable, "check_unavailable", errNoInspector.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "key_check_failed", "the key could not be checked and is not stored: "+base.ReadProblem(err))
		return
	}
	if no := refuseTransferKey(account, info); no != nil {
		writeErr(w, no.status, no.code, no.message)
		return
	}
	check := venueaccounts.CheckOf(info, nil, time.Now())
	check.Warnings = transferKeyWarnings(account.ExchangeID, check)
	id := uuid.NewString()
	sealed, err := h.transferSealer.Seal(transferkey.Binding{ID: id, UserID: au.ID, AccountID: account.ID, ExchangeID: account.ExchangeID},
		transferkey.Secrets{APIKey: form.APIKey, APISecret: form.APISecret, Passphrase: form.Passphrase})
	if err != nil {
		accountsError(w, "seal the key", err)
		return
	}
	k := domain.TransferKey{
		ID: id, UserID: au.ID, AccountID: account.ID, ExchangeID: account.ExchangeID, VenueUID: account.VenueUID,
		Title: form.Title, KeyHint: keyHint(form.APIKey), Fingerprint: keyFingerprint(form.APIKey), Sealed: sealed, Check: check,
	}
	switch err := h.moveStore.CreateTransferKey(ctx, &k); {
	case errors.Is(err, store.ErrTransferKeyExists):
		writeErr(w, http.StatusConflict, "transfer_key_exists", err.Error()+": remove it first")
	case err != nil:
		accountsError(w, "store the key", err)
	default:
		writeOK(w, viewTransferKey(k))
	}
}

// keyFingerprint tells whether an API key is a stored one without holding it.
func keyFingerprint(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
}

// refuseTransferKeyAsTradingKey refuses to store, as a trading key, a key the
// user stored as one that moves money: the trading processes can open a trading
// key. It reports whether it wrote the reply.
func (h *Handler) refuseTransferKeyAsTradingKey(w http.ResponseWriter, ctx context.Context, userID, apiKey string) bool {
	if h.moveStore == nil {
		return false
	}
	keys, err := h.moveStore.ListTransferKeys(ctx, userID)
	if err != nil {
		accountsError(w, "list transfer keys", err)
		return true
	}
	fingerprint := keyFingerprint(apiKey)
	if !slices.ContainsFunc(keys, func(k domain.TransferKey) bool { return k.Fingerprint == fingerprint }) {
		return false
	}
	writeErr(w, http.StatusConflict, "key_in_use",
		"that key is stored as a key that moves money: make a trading key of its own")
	return true
}

// spotTradeRight is what a key that may trade spot states at a venue, which its
// right to trade futures does not say.
var spotTradeRight = map[string]string{"binance": "enableSpotAndMarginTrading", "bybit": "Spot:SpotTrade"}

// keyHint is the end of an API key, to tell two apart.
func keyHint(apiKey string) string {
	return strings.TrimPrefix(maskAPIKey(apiKey), keyMask)
}

// refuseTransferKey says why a key may not move money of the account.
func refuseTransferKey(account domain.VenueAccount, info domain.KeyInfo) *keyRefusal {
	refused := func(code, message string) *keyRefusal {
		return &keyRefusal{http.StatusUnprocessableEntity, code, message + ". It is not stored"}
	}
	switch {
	case info.AccountUID == "" || info.AccountUID != account.VenueUID:
		return refused("key_of_another_account", "the venue does not say that the key is this account's")
	case info.Withdraw == nil || *info.Withdraw:
		return refused("key_can_withdraw", "a transfer key must be one the venue says cannot withdraw")
	case info.MoveWallets != nil && !*info.MoveWallets && (info.MoveAccounts == nil || !*info.MoveAccounts):
		return refused("key_cannot_move", "the venue says the key cannot move anything")
	case account.ExchangeID != "okx" &&
		(info.Trade == nil || *info.Trade || slices.Contains(info.Permissions, spotTradeRight[account.ExchangeID])):
		return refused("key_can_trade", "a transfer key must be one the venue says cannot trade")
	}
	return nil
}

// transferKeyWarnings are what an operator should know of a transfer key.
func transferKeyWarnings(exchangeID string, c domain.KeyCheck) []string {
	w := []string{}
	if exchangeID == "okx" && c.Trade != nil && *c.Trade {
		w = append(w, "This key can trade too. Give it no more than the venue needs to move money.")
	}
	if c.IPRestricted == nil || !*c.IPRestricted {
		w = append(w, "This key is not restricted to an address: restrict it to the server's at the venue.")
	}
	return w
}

// handleDeleteTransferKey forgets a key: taking a right away needs none.
func (h *Handler) handleDeleteTransferKey(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireMoves(w) {
		return
	}
	found, err := h.moveStore.DeleteTransferKey(r.Context(), au.ID, r.PathValue("id"))
	switch {
	case err != nil:
		accountsError(w, "remove the key", err)
	case !found:
		writeErr(w, http.StatusNotFound, "not_found", "transfer key not found")
	default:
		writeOK(w, map[string]any{"deleted": true})
	}
}
