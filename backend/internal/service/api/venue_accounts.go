package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
)

// Whose a key is, what it may do, and the accounts behind the keys (issue #374).
// The rules of a key are in internal/pkg/venueaccounts; this file decides what is
// stored and what is refused.

// inspectWithin bounds how long a request waits for a venue to say what a key is.
const inspectWithin = 10 * time.Second

// readKeyVenues are the venues that can say that a key may only read. Aster's and
// Hyperliquid's pair signs for the wallet, so it is never read-only.
var readKeyVenues = []string{"binance", "bybit", "okx"}

var errNoInspector = errors.New("this server asks no venue about keys")

// keyRefusal is why a key or a change of an account is not taken.
type keyRefusal struct {
	status        int
	code, message string
}

// inspect asks the venue about a key. A venue client takes no context, so the
// answer is waited for and no longer than inspectWithin.
func (h *Handler) inspect(ctx context.Context, key domain.CredentialKey) (domain.KeyInfo, error) {
	if h.inspectKey == nil {
		return domain.KeyInfo{}, errNoInspector
	}
	ctx, cancel := context.WithTimeout(ctx, inspectWithin)
	defer cancel()
	type answer struct {
		info domain.KeyInfo
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		info, err := h.inspectKey(ctx, key)
		got <- answer{info, err}
	}()
	select {
	case a := <-got:
		var un base.Unavailable
		if a.err != nil && !errors.As(a.err, &un) {
			slog.Warn("check a key", "exchange", key.ExchangeID, "problem", base.ReadProblem(a.err), "error", ccxtutil.RedactURLs(a.err.Error()))
		}
		return a.info, a.err
	case <-ctx.Done():
		slog.Warn("check a key", "exchange", key.ExchangeID, "problem", "no answer in time")
		return domain.KeyInfo{}, ctx.Err()
	}
}

// tradingCheck is the check to store of a trading key.
func tradingCheck(info domain.KeyInfo, err error, now time.Time) *domain.KeyCheck {
	if errors.Is(err, errNoInspector) {
		c := venueaccounts.Unchecked(errNoInspector.Error(), now)
		return &c
	}
	c := venueaccounts.CheckOf(info, err, now)
	c.Warnings = venueaccounts.TradingWarnings(c, now)
	return &c
}

// checkNewCredential puts on a credential that is about to be stored what the
// venue says of its key. A key that fails is stored all the same: nothing depends
// on it yet, and the reply says so.
func (h *Handler) checkNewCredential(ctx context.Context, cred *domain.ExchangeCredential) error {
	if h.venueAccounts == nil {
		return nil
	}
	info, err := h.inspect(ctx, cred.Key())
	return h.linkCredential(ctx, cred, info, err)
}

func (h *Handler) linkCredential(ctx context.Context, cred *domain.ExchangeCredential, info domain.KeyInfo, cause error) error {
	cred.Check = tradingCheck(info, cause, time.Now())
	if cause != nil || info.AccountUID == "" {
		return nil
	}
	account, err := h.venueAccounts.SaveVenueAccount(ctx, venueaccounts.AccountOf(cred.UserID, cred.ExchangeID, info))
	if err != nil {
		return err
	}
	cred.VenueAccountID = account.ID
	return nil
}

// checkReplacedKey decides whether the key of next may take the place of the
// stored one, and puts the check of it on next. The positions, ledger and
// snapshots of a credential are those of one account, so a key of another is
// refused. Where the venue cannot tell, the operator says that it is the same
// (sameAccount), which never overrides what a venue does say.
func (h *Handler) checkReplacedKey(ctx context.Context, stored domain.ExchangeCredential, next *domain.ExchangeCredential, sameAccount bool) (*keyRefusal, error) {
	if h.venueAccounts == nil || stored.Key() == next.Key() {
		return nil, nil
	}
	used, err := h.venueAccounts.CredentialHasPositions(ctx, stored.UserID, stored.ID)
	if err != nil {
		return nil, err
	}
	info, cause := h.inspect(ctx, next.Key())
	var un base.Unavailable
	silent := errors.Is(cause, errNoInspector) || errors.As(cause, &un) || (cause == nil && info.AccountUID == "")
	if cause != nil && !silent && (used || stored.VenueAccountID != "") {
		return &keyRefusal{http.StatusUnprocessableEntity, "key_check_failed",
			"the new key could not be checked, and the stored one is kept: " + base.ReadProblem(cause)}, nil
	}
	another := &keyRefusal{http.StatusConflict, "another_account",
		"the new key belongs to another account than the stored one, which is kept: add it as a credential of its own"}
	known := stored.APIKey == next.APIKey // the same key with another secret
	if cause == nil && !silent {
		switch {
		case stored.VenueAccountID != "":
			account, err := h.venueAccounts.GetVenueAccount(ctx, stored.UserID, stored.VenueAccountID)
			if err != nil {
				return nil, err
			}
			if account == nil || account.VenueUID != info.AccountUID {
				return another, nil
			}
			known = true
		case !known:
			// Nobody has asked yet whose the stored key is. It may still say.
			if old, err := h.inspect(ctx, stored.Key()); err == nil && old.AccountUID != "" {
				if old.AccountUID != info.AccountUID {
					return another, nil
				}
				known = true
			}
		}
	}
	if !known && !sameAccount && (used || stored.VenueAccountID != "") {
		return &keyRefusal{http.StatusConflict, "account_not_confirmed",
			"the venue does not say whether the new key is of the same account as the stored one, which is kept: positions refer to that account. " +
				"If you are sure it is the same, say so (gembo credentials update -new-key -same-account)"}, nil
	}
	return nil, h.linkCredential(ctx, next, info, cause)
}

func (h *Handler) requireVenueAccounts(w http.ResponseWriter) bool {
	if h.venueAccounts == nil || h.wallets == nil || h.userStore == nil {
		writeErr(w, http.StatusServiceUnavailable, "accounts_unavailable", "accounts and wallets require a configured database")
		return false
	}
	return true
}

// accountsError answers a request that a store failed.
func accountsError(w http.ResponseWriter, what string, err error) {
	slog.Error(what, "error", err)
	writeErr(w, http.StatusInternalServerError, "internal_error", "failed to "+what)
}

// handleCheckExchangeCredential asks the venue about a stored key now.
func (h *Handler) handleCheckExchangeCredential(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	ctx := r.Context()
	stored, err := h.userStore.GetExchangeCredentialByID(ctx, au.ID, r.PathValue("id"))
	if err != nil {
		accountsError(w, "load credential", err)
		return
	}
	if stored == nil {
		writeErr(w, http.StatusNotFound, "not_found", "credential not found")
		return
	}
	if h.inspectKey == nil {
		writeErr(w, http.StatusServiceUnavailable, "check_unavailable", errNoInspector.Error())
		return
	}
	checker := venueaccounts.Checker{Store: h.venueAccounts, Inspect: h.inspect}
	if _, _, err := checker.Credential(ctx, *stored); err != nil {
		accountsError(w, "check credential", err)
		return
	}
	// Read again: the key may have been changed meanwhile, and then the check of
	// the old one was not kept.
	stored, err = h.userStore.GetExchangeCredentialByID(ctx, au.ID, stored.ID)
	if err != nil {
		accountsError(w, "load credential", err)
		return
	}
	if stored == nil {
		writeErr(w, http.StatusNotFound, "not_found", "credential not found")
		return
	}
	writeOK(w, viewCredential(*stored))
}

// maskUID shows the end of a venue's id of an account, to tell two apart.
func maskUID(uid string) string {
	switch r := []rune(uid); {
	case len(r) == 0:
		return ""
	case len(r) < 8:
		return keyMask
	default:
		return keyMask + string(r[len(r)-4:])
	}
}

// venueAccountView is an account as the API serves it. The venue's id of it is
// masked, as a key is.
type venueAccountView struct {
	ID         string                  `json:"id"`
	ExchangeID string                  `json:"exchange_id"`
	VenueUID   string                  `json:"venue_uid"`
	Label      string                  `json:"label"`
	Kind       domain.VenueAccountKind `json:"kind"`
	KindSource domain.FactSource       `json:"kind_source"`
	// ParentUID is that of the master account of a sub-account, and ParentID the
	// account itself where it is one of the user's here.
	ParentUID    string                  `json:"parent_uid"`
	ParentID     string                  `json:"parent_id"`
	ParentSource domain.FactSource       `json:"parent_source"`
	Credentials  []accountCredentialView `json:"credentials"`
	ReadKeys     []venueKeyView          `json:"read_keys"`
	// TransferKey is the key that may move money of the account, null without,
	// and VenueName what the venue calls it in a transfer, shortened.
	TransferKey  *transferKeyView           `json:"transfer_key"`
	VenueName    string                     `json:"venue_name"`
	Capabilities []venueaccounts.Capability `json:"capabilities"`
}

// accountCredentialView is a trading credential of an account.
type accountCredentialView struct {
	ID    string           `json:"id"`
	Title string           `json:"title"`
	Check *domain.KeyCheck `json:"check"`
}

// venueKeyView is a read-only key. As with a credential, no secret comes out.
type venueKeyView struct {
	ID        string           `json:"id"`
	AccountID string           `json:"account_id"`
	Title     string           `json:"title"`
	APIKey    string           `json:"api_key"`
	Check     *domain.KeyCheck `json:"check"`
	CreatedAt time.Time        `json:"created_at"`
}

func viewVenueKey(k domain.VenueAccountKey) venueKeyView {
	return venueKeyView{ID: k.ID, AccountID: k.AccountID, Title: k.Title, APIKey: maskAPIKey(k.APIKey), Check: k.Check, CreatedAt: k.CreatedAt}
}

// userAccounts is everything stored of a user's accounts.
type userAccounts struct {
	accounts []domain.VenueAccount
	creds    []domain.ExchangeCredential
	keys     []domain.VenueAccountKey
	// transferKeys are the keys that may move money, sealed.
	transferKeys []domain.TransferKey
}

func (h *Handler) loadAccounts(ctx context.Context, userID string) (u userAccounts, err error) {
	if u.accounts, err = h.venueAccounts.ListVenueAccounts(ctx, userID); err != nil {
		return u, err
	}
	if u.creds, err = h.userStore.ListExchangeCredentialsByUserID(ctx, userID); err != nil {
		return u, err
	}
	if u.keys, err = h.venueAccounts.ListVenueAccountKeys(ctx, userID); err != nil || h.moveStore == nil {
		return u, err
	}
	u.transferKeys, err = h.moveStore.ListTransferKeys(ctx, userID)
	return u, err
}

// parentOf is the master account of a, when it is one of the user's.
func (u userAccounts) parentOf(a domain.VenueAccount) *domain.VenueAccount {
	for i, p := range u.accounts {
		if a.ParentUID != "" && p.ExchangeID == a.ExchangeID && p.VenueUID == a.ParentUID && p.ID != a.ID {
			return &u.accounts[i]
		}
	}
	return nil
}

func (u userAccounts) checks(accountID string) (trading, read []*domain.KeyCheck) {
	for _, c := range u.creds {
		if c.VenueAccountID == accountID {
			trading = append(trading, c.Check)
		}
	}
	for _, k := range u.keys {
		if k.AccountID == accountID {
			read = append(read, k.Check)
		}
	}
	return trading, read
}

func (u userAccounts) view(a domain.VenueAccount) venueAccountView {
	var keys venueaccounts.Keys
	v := venueAccountView{
		ID: a.ID, ExchangeID: a.ExchangeID, VenueUID: maskUID(a.VenueUID), Label: a.Label, Kind: a.Kind, KindSource: a.KindSource,
		ParentUID: maskUID(a.ParentUID), ParentSource: a.ParentSource, Credentials: []accountCredentialView{}, ReadKeys: []venueKeyView{},
		VenueName: maskName(a.VenueName),
	}
	for _, k := range u.transferKeys {
		if k.AccountID == a.ID {
			view := viewTransferKey(k)
			v.TransferKey, keys.Transfer = &view, &k.Check
		}
	}
	for _, c := range u.creds {
		if c.VenueAccountID == a.ID {
			v.Credentials = append(v.Credentials, accountCredentialView{c.ID, c.Title, c.Check})
		}
	}
	for _, k := range u.keys {
		if k.AccountID == a.ID {
			v.ReadKeys = append(v.ReadKeys, viewVenueKey(k))
		}
	}
	keys.Trading, keys.Read = u.checks(a.ID)
	if p := u.parentOf(a); p != nil {
		v.ParentID = p.ID
		trading, read := u.checks(p.ID)
		keys.Master = append(trading, read...)
		for _, k := range u.transferKeys {
			if k.AccountID == p.ID {
				keys.MasterTransfer = &k.Check
			}
		}
	}
	v.Capabilities = venueaccounts.Capabilities(a, keys)
	return v
}

func (h *Handler) handleListVenueAccounts(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	u, err := h.loadAccounts(r.Context(), au.ID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	views := make([]venueAccountView, 0, len(u.accounts))
	for _, a := range u.accounts {
		views = append(views, u.view(a))
	}
	writeOK(w, views)
}

// describeAccountRequest changes what a user may say of an account. What is left
// out stays; an empty parent takes a stated one away.
type describeAccountRequest struct {
	Label     *string `json:"label"`
	Kind      *string `json:"kind"`
	ParentID  *string `json:"parent_id"`
	VenueName *string `json:"venue_name"`
}

func (h *Handler) handleDescribeVenueAccount(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	var req describeAccountRequest
	body := json.NewDecoder(r.Body)
	body.DisallowUnknownFields()
	if err := body.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "the body holds label, kind, parent_id and venue_name, each optional")
		return
	}
	u, err := h.loadAccounts(r.Context(), au.ID)
	if err != nil {
		accountsError(w, "load account", err)
		return
	}
	i := slices.IndexFunc(u.accounts, func(a domain.VenueAccount) bool { return a.ID == r.PathValue("id") })
	if i < 0 {
		writeErr(w, http.StatusNotFound, "not_found", "account not found")
		return
	}
	a := &u.accounts[i]
	if no := describe(a, req, u); no != nil {
		writeErr(w, no.status, no.code, no.message)
		return
	}
	found, err := h.venueAccounts.DescribeVenueAccount(r.Context(), *a)
	if err != nil {
		accountsError(w, "change account", err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "not_found", "account not found")
		return
	}
	writeOK(w, u.view(*a))
}

// describe applies req to a, or says why not. What the venue said of an account
// is never replaced by what a user says.
func describe(a *domain.VenueAccount, req describeAccountRequest, u userAccounts) *keyRefusal {
	invalid := func(message string) *keyRefusal {
		return &keyRefusal{http.StatusBadRequest, "invalid_account", message}
	}
	stated := func(what string) *keyRefusal {
		return &keyRefusal{http.StatusConflict, "stated_by_venue", "the venue states the " + what + " of this account, so it cannot be set"}
	}
	if req.Label != nil {
		a.Label = strings.TrimSpace(*req.Label)
		if len([]rune(a.Label)) > 100 {
			return invalid("label is longer than 100 characters")
		}
	}
	if req.VenueName != nil {
		a.VenueName = strings.TrimSpace(*req.VenueName)
		if len(a.VenueName) > 254 || strings.ContainsFunc(a.VenueName, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return invalid("venue_name is the email or the name the venue knows the account by, without spaces")
		}
	}
	if req.Kind != nil {
		kind := domain.VenueAccountKind(strings.ToLower(strings.TrimSpace(*req.Kind)))
		if !slices.Contains([]domain.VenueAccountKind{domain.VenueAccountUnknown, domain.VenueAccountMaster, domain.VenueAccountSub}, kind) {
			return invalid("kind must be one of: master, sub, unknown")
		}
		if kind != a.Kind {
			if a.KindSource == domain.FactFromVenue {
				return stated("kind")
			}
			a.Kind, a.KindSource = kind, domain.FactStated
			if kind == domain.VenueAccountUnknown {
				a.KindSource = ""
			}
			if kind != domain.VenueAccountSub && a.ParentSource != domain.FactFromVenue {
				a.ParentUID, a.ParentSource = "", ""
			}
		}
	}
	if req.ParentID == nil {
		return nil
	}
	uid := ""
	if id := strings.TrimSpace(*req.ParentID); id != "" {
		i := slices.IndexFunc(u.accounts, func(p domain.VenueAccount) bool { return p.ID == id })
		switch {
		case i < 0 || u.accounts[i].ExchangeID != a.ExchangeID || id == a.ID:
			return invalid("parent_id must be another of your accounts at " + a.ExchangeID)
		case u.accounts[i].Kind == domain.VenueAccountSub:
			return invalid("the parent is a sub-account itself")
		case a.Kind != domain.VenueAccountSub:
			return invalid("only a sub-account has a parent: set kind to sub")
		}
		uid = u.accounts[i].VenueUID
	}
	if uid == a.ParentUID {
		return nil
	}
	if a.ParentSource == domain.FactFromVenue {
		return stated("master account")
	}
	a.ParentUID, a.ParentSource = uid, domain.FactStated
	if uid == "" {
		a.ParentSource = ""
	}
	return nil
}

// createVenueKeyRequest adds a read-only key. MasterOf names the sub-account
// whose master account the key is of.
type createVenueKeyRequest struct {
	ExchangeID string `json:"exchange_id"`
	Title      string `json:"title"`
	APIKey     string `json:"api_key"`
	APISecret  string `json:"api_secret"`
	Passphrase string `json:"passphrase"`
	MasterOf   string `json:"master_of"`
}

// handleCreateVenueKey stores a key that can only read. Unlike a trading key it
// is stored only once the venue has said whose it is and that it can do nothing
// else.
func (h *Handler) handleCreateVenueKey(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	ctx := r.Context()
	var req createVenueKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_body", "request body must be valid JSON")
		return
	}
	form, msg := validateCredentialRequest(upsertExchangeCredentialRequest{
		ExchangeID: req.ExchangeID, Title: req.Title, APIKey: req.APIKey, APISecret: req.APISecret, Passphrase: req.Passphrase,
	}, nil)
	if msg == "" && !slices.Contains(readKeyVenues, form.ExchangeID) {
		msg = "a read-only key can be added for: " + strings.Join(readKeyVenues, ", ") + ". The wallets of another venue are read with its trading key"
	}
	if msg != "" {
		writeErr(w, http.StatusBadRequest, "invalid_key", msg)
		return
	}
	var sub *domain.VenueAccount
	if id := strings.TrimSpace(req.MasterOf); id != "" {
		a, err := h.venueAccounts.GetVenueAccount(ctx, au.ID, id)
		if err != nil {
			accountsError(w, "load account", err)
			return
		}
		if a == nil || a.ExchangeID != form.ExchangeID {
			writeErr(w, http.StatusBadRequest, "invalid_key", "master_of must be one of your accounts at "+form.ExchangeID)
			return
		}
		sub = a
	}

	key := domain.VenueAccountKey{
		UserID: au.ID, ExchangeID: form.ExchangeID, Title: form.Title, APIKey: form.APIKey, APISecret: form.APISecret, Passphrase: form.Passphrase,
	}
	info, err := h.inspect(ctx, key.Key())
	if errors.Is(err, errNoInspector) {
		writeErr(w, http.StatusServiceUnavailable, "check_unavailable", errNoInspector.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "key_check_failed", "the key could not be checked and is not stored: "+base.ReadProblem(err))
		return
	}
	if info.AccountUID == "" {
		writeErr(w, http.StatusUnprocessableEntity, "key_check_failed", "the venue did not say whose the key is, so it is not stored")
		return
	}
	if err := venueaccounts.ReadOnly(info); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "key_not_read_only", err.Error()+". It is not stored: make one that can only read")
		return
	}
	if sub != nil && !masterOf(info, *sub) {
		writeErr(w, http.StatusConflict, "not_its_master", "the key is not of the master account of that sub-account, so it is not stored")
		return
	}
	account, err := h.venueAccounts.SaveVenueAccount(ctx, venueaccounts.AccountOf(au.ID, form.ExchangeID, info))
	if err != nil {
		accountsError(w, "store account", err)
		return
	}
	now := time.Now()
	check := venueaccounts.CheckOf(info, nil, now)
	check.Warnings = venueaccounts.ReadKeyWarnings(info, check, now)
	key.AccountID, key.Check = account.ID, &check
	if err := h.venueAccounts.CreateVenueAccountKey(ctx, &key); err != nil {
		accountsError(w, "store key", err)
		return
	}
	if sub != nil && sub.ParentUID == "" {
		sub.ParentUID, sub.ParentSource = info.AccountUID, domain.FactStated
		if sub.Kind != domain.VenueAccountSub {
			sub.Kind, sub.KindSource = domain.VenueAccountSub, domain.FactStated
		}
		if _, err := h.venueAccounts.DescribeVenueAccount(ctx, *sub); err != nil {
			accountsError(w, "link the master account", err)
			return
		}
	}
	writeData(w, http.StatusCreated, viewVenueKey(key))
}

// masterOf says whether the key's account can be the master account of sub.
// Where the venue has named sub's master account, only that one is.
func masterOf(info domain.KeyInfo, sub domain.VenueAccount) bool {
	switch {
	case info.Kind == domain.VenueAccountSub, info.AccountUID == sub.VenueUID:
		return false
	case sub.ParentUID != "":
		return sub.ParentUID == info.AccountUID
	}
	return sub.Kind != domain.VenueAccountMaster || sub.KindSource != domain.FactFromVenue
}

func (h *Handler) handleDeleteVenueKey(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	deleted, err := h.venueAccounts.DeleteVenueAccountKey(r.Context(), au.ID, r.PathValue("id"))
	if err != nil {
		accountsError(w, "delete key", err)
		return
	}
	if !deleted {
		writeErr(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
