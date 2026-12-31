package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/activity"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
)

// The activity list (issue #344): every move of money, the two sides of one
// transfer as one row, and what each day's trading did. It is made from what the
// collectors stored and asks no venue. internal/pkg/activity joins and adds up;
// the one thing written here is what the operator says a move was for.

const (
	defaultActivity = 100
	maxActivity     = 1000
	// A list asks for the last activityDays days unless it says from when, and for
	// maxActivityDays at most, so that no request reads every ledger row there is.
	activityDays    = 30
	maxActivityDays = 366
	// maxPurpose is how long, in characters, what a move was for may be.
	maxPurpose = 200
)

// activityView is the list from the first day to the last, both inclusive. Gaps
// says what of those days was not read, so that rows may be missing.
type activityView struct {
	From string            `json:"from"`
	To   string            `json:"to"`
	Rows []domain.Activity `json:"rows"`
	// More says that there are older rows of these days than the limit let through.
	More bool                 `json:"more"`
	Gaps []domain.ActivityGap `json:"gaps"`
}

type setPurposeRequest struct {
	Purpose *string `json:"purpose"`
}

// activityQuery reads the query of an activity list.
func activityQuery(r *http.Request, now time.Time) (q activity.Query, limit int, err error) {
	v := r.URL.Query()
	q = activity.Query{AccountID: v.Get("account"), Kind: domain.ActivityKind(v.Get("kind")), Coin: strings.ToUpper(v.Get("coin"))}
	if q.Kind != "" && !slices.Contains(domain.ActivityKinds, q.Kind) {
		return q, 0, fmt.Errorf("kind must be one of: deposit, withdrawal, wallet, account, trading")
	}
	limit = defaultActivity
	if s := v.Get("limit"); s != "" {
		if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > maxActivity {
			return q, 0, fmt.Errorf("limit must be between 1 and %d", maxActivity)
		}
	}
	day := func(name string) (time.Time, error) {
		s := v.Get(name)
		if s == "" {
			return time.Time{}, nil
		}
		d, err := time.Parse(time.DateOnly, s)
		if err != nil {
			return time.Time{}, fmt.Errorf("%s must be a day like 2006-01-02", name)
		}
		return d, nil
	}
	last, err := day("to")
	if err != nil {
		return q, 0, err
	}
	if last.IsZero() {
		last = now.UTC().Truncate(24 * time.Hour)
	}
	q.To = last.AddDate(0, 0, 1)
	if q.From, err = day("from"); err != nil {
		return q, 0, err
	}
	switch {
	case q.From.IsZero():
		q.From = q.To.AddDate(0, 0, -activityDays)
	case !q.From.Before(q.To):
		return q, 0, fmt.Errorf("from is after to")
	case q.From.Before(q.To.AddDate(0, 0, -maxActivityDays)):
		return q, 0, fmt.Errorf("from and to may be %d days apart at most", maxActivityDays)
	}
	return q, limit, nil
}

func (h *Handler) handleWalletActivity(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	now := time.Now().UTC()
	q, limit, err := activityQuery(r, now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	u, err := h.loadAccounts(r.Context(), au.ID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	if q.AccountID != "" && !slices.ContainsFunc(u.accounts, func(a domain.VenueAccount) bool { return a.ID == q.AccountID }) {
		writeErr(w, http.StatusNotFound, "not_found", "account not found")
		return
	}
	out, err := h.listActivity(r.Context(), au.ID, u, q, now)
	if err != nil {
		accountsError(w, "list activity", err)
		return
	}
	if out.More = len(out.Rows) > limit; out.More {
		out.Rows = out.Rows[:limit]
	}
	writeOK(w, out)
}

func (h *Handler) listActivity(ctx context.Context, userID string, u userAccounts, q activity.Query, now time.Time) (activityView, error) {
	out := activityView{From: q.From.Format(time.DateOnly), To: q.To.AddDate(0, 0, -1).Format(time.DateOnly)}
	// The other side of a move inside these days may be outside them.
	movements, err := h.venueAccounts.ListMovements(ctx, userID, domain.MovementFilter{From: q.From.Add(-activity.MatchMargin), To: q.To.Add(activity.MatchMargin)})
	if err != nil {
		return out, err
	}
	rows := activity.Moves(movements)

	var coverage []domain.LedgerCoverage
	if h.ledger != nil && (q.Kind == "" || q.Kind == domain.ActivityTrading) {
		entries, err := h.ledger.ListLedgerEntries(ctx, userID, nil, q.From, q.To)
		if err != nil {
			return out, err
		}
		if coverage, err = h.ledger.ListLedgerCoverage(ctx, userID); err != nil {
			return out, err
		}
		accountOf := map[string]string{}
		for _, c := range u.creds {
			accountOf[c.ID] = c.VenueAccountID
		}
		rows = append(rows, activity.Trading(activity.Books{Entries: entries, Movements: movements, AccountOf: accountOf, Coverage: coverage}, now)...)
	}
	out.Rows = activity.Select(rows, q)
	if err := h.tellTransfers(ctx, userID, out.Rows); err != nil {
		return out, err
	}

	spans, err := h.venueAccounts.ListMovementSpans(ctx, userID)
	if err != nil {
		return out, err
	}
	snapshots, err := h.wallets.GetAccountSnapshots(ctx, accountIDs(u.accounts))
	if err != nil {
		return out, err
	}
	out.Gaps = activity.Gaps(activitySources(u, q, spans, snapshots, coverage), q.From, q.To, now)
	return out, nil
}

// movementKinds is what each kind of row is made from: a move between two
// accounts may be a withdrawal and a deposit.
var movementKinds = map[domain.ActivityKind][]domain.MovementKind{
	"":                        domain.MovementKinds,
	domain.ActivityDeposit:    {domain.MovementDeposit},
	domain.ActivityWithdrawal: {domain.MovementWithdrawal},
	domain.ActivityWallet:     {domain.MovementWallet},
	domain.ActivityAccount:    {domain.MovementDeposit, domain.MovementWithdrawal, domain.MovementAccount},
}

// activitySources is what the rows a query asks for are made from, and how far
// each was read.
func activitySources(u userAccounts, q activity.Query, spans []domain.MovementSpan,
	snapshots map[string]domain.AccountSnapshot, coverage []domain.LedgerCoverage) []activity.Source {
	var out []activity.Source
	ledger := func(s activity.Source, credentialIDs []string) {
		s.Kind = domain.ActivityTrading
		for _, c := range coverage {
			if slices.Contains(credentialIDs, c.CredentialID) {
				s.Spans = append(s.Spans, activity.Span{From: c.From, To: c.To})
			}
		}
		if len(s.Spans) == 0 && s.Reason == "" {
			s.Reason = "no ledger of it has been read: one is read for a key that positions use"
		}
		out = append(out, s)
	}
	trading := q.Kind == "" || q.Kind == domain.ActivityTrading

	for _, a := range u.accounts {
		if q.AccountID != "" && a.ID != q.AccountID {
			continue
		}
		tradingKeys, readKeys := u.checks(a.ID)
		for _, kind := range movementKinds[q.Kind] {
			s := activity.Source{AccountID: a.ID, ExchangeID: a.ExchangeID, Kind: domain.ActivityKind(kind), LastProblem: snapshots[a.ID].MovementProblems[kind]}
			if len(tradingKeys)+len(readKeys) == 0 {
				s.Reason = "no key of it is stored"
			}
			for _, span := range spans {
				if span.AccountID == a.ID && span.Kind == kind {
					s.Spans = append(s.Spans, activity.Span{From: span.From, To: span.To})
				}
			}
			out = append(out, s)
		}
		if trading {
			var ids []string
			for _, c := range u.creds {
				if c.VenueAccountID == a.ID {
					ids = append(ids, c.ID)
				}
			}
			s := activity.Source{AccountID: a.ID, ExchangeID: a.ExchangeID}
			if len(ids) == 0 {
				s.Reason = "no trading key of it is stored"
			}
			ledger(s, ids)
		}
	}
	if q.AccountID != "" {
		return out
	}
	// A key whose account is not known: nothing of its moves is read.
	for _, c := range u.creds {
		if c.VenueAccountID != "" {
			continue
		}
		why := "its account is not known yet"
		switch {
		case !slices.Contains(venueaccounts.Covered, c.ExchangeID):
			why = "Gembo does not read the moves of this venue"
		case c.Check != nil && c.Check.Reason != "":
			why = c.Check.Reason
		}
		for _, kind := range movementKinds[q.Kind] {
			out = append(out, activity.Source{CredentialID: c.ID, ExchangeID: c.ExchangeID, Kind: domain.ActivityKind(kind), Reason: why})
		}
		if trading {
			ledger(activity.Source{CredentialID: c.ID, ExchangeID: c.ExchangeID}, []string{c.ID})
		}
	}
	return out
}

// handleSetMovementPurpose records what the operator says a move was for, on each
// side of it, so that it stays with the move however its sides are later joined.
func (h *Handler) handleSetMovementPurpose(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	var req setPurposeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || req.Purpose == nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", `the body is {"purpose": "what the move was for"}, empty to clear it`)
		return
	}
	purpose := strings.TrimSpace(*req.Purpose)
	if utf8.RuneCountInString(purpose) > maxPurpose || strings.ContainsFunc(purpose, unicode.IsControl) {
		writeErr(w, http.StatusBadRequest, "invalid_purpose", fmt.Sprintf("a purpose is one line of %d characters at most", maxPurpose))
		return
	}
	ctx := r.Context()
	id := r.PathValue("id")
	m, err := h.venueAccounts.GetMovement(ctx, au.ID, id)
	if err != nil {
		accountsError(w, "read movement", err)
		return
	}
	if m == nil {
		writeErr(w, http.StatusNotFound, "not_found", "move not found")
		return
	}
	around, err := h.venueAccounts.ListMovements(ctx, au.ID, domain.MovementFilter{From: m.At.Add(-activity.MatchMargin), To: m.At.Add(activity.MatchMargin)})
	if err != nil {
		accountsError(w, "read movement", err)
		return
	}
	rows := activity.Moves(around)
	i := slices.IndexFunc(rows, func(row domain.Activity) bool {
		return slices.ContainsFunc(row.Movements, func(o domain.Movement) bool { return o.ID == m.ID })
	})
	if i < 0 {
		accountsError(w, "read movement", fmt.Errorf("movement %s is in no row", m.ID))
		return
	}
	row := rows[i]
	ids := make([]string, len(row.Movements))
	for j := range row.Movements {
		ids[j], row.Movements[j].Purpose = row.Movements[j].ID, purpose
	}
	if err := h.venueAccounts.SetMovementPurpose(ctx, au.ID, ids, purpose); err != nil {
		accountsError(w, "set purpose", err)
		return
	}
	row.Purpose = purpose
	writeOK(w, row)
}

// tellTransfers puts on each row the tracked transfer it is a step of, with why
// the move was made and, where the row has none of its own, what for (issue
// #382).
func (h *Handler) tellTransfers(ctx context.Context, userID string, rows []domain.Activity) error {
	if h.transfers == nil {
		return nil
	}
	transfers, err := h.transfers.ListTransfers(ctx, userID)
	if err != nil {
		return err
	}
	of := map[string]domain.Transfer{}
	for _, t := range transfers {
		// One Gembo sends that was cancelled half way did move what it moved.
		if t.Status == domain.TransferCancelled && t.Send == nil {
			continue
		}
		for _, s := range t.Steps {
			for _, id := range s.MovementIDs {
				of[id] = t
			}
		}
	}
	for i := range rows {
		for _, m := range rows[i].Movements {
			if t, ok := of[m.ID]; ok {
				rows[i].TransferID, rows[i].Origin = t.ID, t.Origin
				if rows[i].Purpose == "" {
					rows[i].Purpose = t.Purpose
				}
				break
			}
		}
	}
	return nil
}
