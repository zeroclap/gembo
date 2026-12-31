package api

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/networks"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
)

// What the accounts hold and moved, and by which networks money can go between
// venues (issue #374). account-data-collector reads it; these routes serve what it
// stored and ask no venue. What was not read is said to be unknown: it is never
// zero, and never left out of a sum without saying so.

const (
	defaultMovements = 100
	maxMovements     = 1000
)

// walletView is a wallet. Known is false when it was never read or the last
// reading is too old: its amounts are then only what was last seen.
type walletView struct {
	domain.Wallet
	Known bool `json:"known"`
}

type accountWalletsView struct {
	AccountID  string                  `json:"account_id"`
	ExchangeID string                  `json:"exchange_id"`
	Label      string                  `json:"label"`
	VenueUID   string                  `json:"venue_uid"`
	Kind       domain.VenueAccountKind `json:"kind"`
	Wallets    []walletView            `json:"wallets"`
}

// coinTotalView is what the known wallets hold of one coin. Free is null when a
// wallet does not say.
type coinTotalView struct {
	Coin  string              `json:"coin"`
	Total decimal.Decimal     `json:"total"`
	Free  decimal.NullDecimal `json:"free"`
}

// walletsView is every wallet of a user. Complete is false when something is
// missing from the totals, and Missing says what.
type walletsView struct {
	Accounts []accountWalletsView `json:"accounts"`
	Totals   []coinTotalView      `json:"totals"`
	Complete bool                 `json:"complete"`
	Missing  []string             `json:"missing"`
}

// nameOf is how an account is called in a sentence.
func nameOf(a domain.VenueAccount) string {
	if a.Label != "" {
		return a.ExchangeID + " " + a.Label
	}
	return a.ExchangeID + " " + maskUID(a.VenueUID)
}

func accountIDs(accounts []domain.VenueAccount) []string {
	ids := make([]string, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.ID)
	}
	return ids
}

func (h *Handler) handleWallets(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	u, err := h.loadAccounts(r.Context(), au.ID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	snapshots, err := h.wallets.GetAccountSnapshots(r.Context(), accountIDs(u.accounts))
	if err != nil {
		accountsError(w, "read wallets", err)
		return
	}
	writeOK(w, viewWallets(u, snapshots, time.Now()))
}

func viewWallets(u userAccounts, snapshots map[string]domain.AccountSnapshot, now time.Time) walletsView {
	out := walletsView{Accounts: []accountWalletsView{}, Totals: []coinTotalView{}, Missing: []string{}}
	totals := map[string]*coinTotalView{}
	for _, a := range u.accounts {
		v := accountWalletsView{AccountID: a.ID, ExchangeID: a.ExchangeID, Label: a.Label, VenueUID: maskUID(a.VenueUID), Kind: a.Kind, Wallets: []walletView{}}
		snap := snapshots[a.ID]
		if len(snap.Wallets) == 0 {
			why := "its wallets have not been read"
			if trading, read := u.checks(a.ID); len(trading)+len(read) == 0 {
				why = "no key of it is stored"
			}
			out.Missing = append(out.Missing, nameOf(a)+": "+why)
		}
		for _, wallet := range snap.Wallets {
			known := wallet.Known(now)
			v.Wallets = append(v.Wallets, walletView{wallet, known})
			if !known {
				why := wallet.Problem
				if why == "" {
					why = "the last reading is too old"
				}
				out.Missing = append(out.Missing, nameOf(a)+", "+wallet.Name+" wallet: "+why)
				continue
			}
			for _, amount := range wallet.Amounts {
				t := totals[amount.Coin]
				if t == nil {
					t = &coinTotalView{Coin: amount.Coin, Free: decimal.NewNullDecimal(decimal.Zero)}
					totals[amount.Coin] = t
				}
				t.Total = t.Total.Add(amount.Total)
				if !amount.Free.Valid {
					t.Free = decimal.NullDecimal{}
				} else if t.Free.Valid {
					t.Free.Decimal = t.Free.Decimal.Add(amount.Free.Decimal)
				}
			}
		}
		out.Accounts = append(out.Accounts, v)
	}
	// A key whose account is not known yet has wallets nobody has read.
	for _, c := range u.creds {
		if c.VenueAccountID != "" {
			continue
		}
		why := "its account is not known yet"
		switch {
		case !slices.Contains(venueaccounts.Covered, c.ExchangeID):
			why = "Gembo does not read the wallets of this venue"
		case c.Check != nil && c.Check.Reason != "":
			why = c.Check.Reason
		}
		out.Missing = append(out.Missing, "credential "+c.Title+" ("+c.ExchangeID+"): "+why)
	}
	for _, t := range totals {
		out.Totals = append(out.Totals, *t)
	}
	slices.SortFunc(out.Totals, func(a, b coinTotalView) int { return strings.Compare(a.Coin, b.Coin) })
	out.Complete = len(out.Missing) == 0
	return out
}

// movementCoverageView is what was read whole of one kind of an account's
// movements. More than one span means that what lies between them was not read.
type movementCoverageView struct {
	AccountID string              `json:"account_id"`
	Kind      domain.MovementKind `json:"kind"`
	Spans     []timeSpanView      `json:"spans"`
	// Problem is why the last read of it failed.
	Problem string `json:"problem"`
}

type timeSpanView struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

type movementsView struct {
	Movements []domain.Movement      `json:"movements"`
	Coverage  []movementCoverageView `json:"coverage"`
	// More says that there are older ones than the limit let through.
	More bool `json:"more"`
}

// movementFilter reads the query of a movement list; to is a day, inclusive.
func movementFilter(r *http.Request) (domain.MovementFilter, error) {
	q := r.URL.Query()
	f := domain.MovementFilter{
		AccountID: q.Get("account"), Kind: domain.MovementKind(q.Get("kind")), Coin: strings.ToUpper(q.Get("coin")), Limit: defaultMovements,
	}
	if f.Kind != "" && !slices.Contains(domain.MovementKinds, f.Kind) {
		return f, fmt.Errorf("kind must be one of: deposit, withdrawal, wallet, account")
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxMovements {
			return f, fmt.Errorf("limit must be between 1 and %d", maxMovements)
		}
		f.Limit = n
	}
	for name, into := range map[string]*time.Time{"from": &f.From, "to": &f.To} {
		if v := q.Get(name); v != "" {
			day, err := time.Parse(time.DateOnly, v)
			if err != nil {
				return f, fmt.Errorf("%s must be a day like 2006-01-02", name)
			}
			*into = day
		}
	}
	if !f.To.IsZero() {
		f.To = f.To.AddDate(0, 0, 1)
		if !f.From.Before(f.To) {
			return f, fmt.Errorf("from is after to")
		}
	}
	return f, nil
}

func (h *Handler) handleWalletMovements(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	ctx := r.Context()
	f, err := movementFilter(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	accounts, err := h.venueAccounts.ListVenueAccounts(ctx, au.ID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	if f.AccountID != "" {
		accounts = slices.DeleteFunc(accounts, func(a domain.VenueAccount) bool { return a.ID != f.AccountID })
		if len(accounts) == 0 {
			writeErr(w, http.StatusNotFound, "not_found", "account not found")
			return
		}
	}
	limit := f.Limit
	f.Limit++
	list, err := h.venueAccounts.ListMovements(ctx, au.ID, f)
	if err != nil {
		accountsError(w, "list movements", err)
		return
	}
	spans, err := h.venueAccounts.ListMovementSpans(ctx, au.ID)
	if err != nil {
		accountsError(w, "list movements", err)
		return
	}
	snapshots, err := h.wallets.GetAccountSnapshots(ctx, accountIDs(accounts))
	if err != nil {
		accountsError(w, "read wallets", err)
		return
	}
	out := movementsView{Movements: list, Coverage: []movementCoverageView{}, More: len(list) > limit}
	if out.More {
		out.Movements = list[:limit]
	}
	for _, a := range accounts {
		for _, kind := range domain.MovementKinds {
			if f.Kind != "" && f.Kind != kind {
				continue
			}
			c := movementCoverageView{AccountID: a.ID, Kind: kind, Spans: []timeSpanView{}, Problem: snapshots[a.ID].MovementProblems[kind]}
			for _, s := range spans {
				if s.AccountID == a.ID && s.Kind == kind {
					c.Spans = append(c.Spans, timeSpanView{s.From, s.To})
				}
			}
			out.Coverage = append(out.Coverage, c)
		}
	}
	writeOK(w, out)
}

// networkView is a network as a venue states it, with the network Gembo knows it
// to be, or why it knows none.
type networkView struct {
	domain.CoinNetwork
	Network     string `json:"network"`
	NetworkName string `json:"network_name"`
	Unknown     string `json:"unknown"`
}

// venueNetworksView is one venue's networks. ReadAt is null when they have not
// been read.
type venueNetworksView struct {
	ExchangeID string        `json:"exchange_id"`
	ReadAt     *time.Time    `json:"read_at"`
	Networks   []networkView `json:"networks"`
}

type networksView struct {
	Routes []networks.Route    `json:"routes"`
	Venues []venueNetworksView `json:"venues"`
}

// followedCoins are the coins a request asks for: one, or every one followed.
func followedCoins(r *http.Request) ([]string, error) {
	coin := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("coin")))
	switch {
	case coin == "":
		return networks.Coins, nil
	case !slices.Contains(networks.Coins, coin):
		return nil, fmt.Errorf("coin must be one of: %s", strings.Join(networks.Coins, ", "))
	}
	return []string{coin}, nil
}

func (h *Handler) handleWalletNetworks(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.currentAuthUser(w, r); !ok || !h.requireVenueAccounts(w) {
		return
	}
	coins, err := followedCoins(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	stored, err := h.wallets.GetVenueNetworks(r.Context(), networks.Venues)
	if err != nil {
		accountsError(w, "read networks", err)
		return
	}
	out := networksView{Routes: []networks.Route{}, Venues: []venueNetworksView{}}
	for _, coin := range coins {
		out.Routes = append(out.Routes, networks.Routes(coin, stored, time.Now())...)
	}
	for _, venue := range networks.Venues {
		v := venueNetworksView{ExchangeID: venue, Networks: []networkView{}}
		if read, ok := stored[venue]; ok {
			v.ReadAt = &read.ReadAt
			for _, n := range read.Networks {
				if slices.Contains(coins, n.Coin) {
					known, why := networks.Identify(venue, n)
					v.Networks = append(v.Networks, networkView{n, known.ID, known.Name, why})
				}
			}
		}
		out.Venues = append(out.Venues, v)
	}
	writeOK(w, out)
}

// addressView is a deposit address with the network Gembo knows its chain to be,
// or why it knows none: such an address is not one to send to.
type addressView struct {
	domain.DepositAddress
	Network     string `json:"network"`
	NetworkName string `json:"network_name"`
	Unknown     string `json:"unknown"`
}

type accountAddressesView struct {
	AccountID  string        `json:"account_id"`
	ExchangeID string        `json:"exchange_id"`
	Label      string        `json:"label"`
	VenueUID   string        `json:"venue_uid"`
	Addresses  []addressView `json:"addresses"`
	ReadAt     *time.Time    `json:"read_at"` // null when they were never read
	Problem    string        `json:"problem"`
}

func (h *Handler) handleWalletAddresses(w http.ResponseWriter, r *http.Request) {
	au, ok := h.currentAuthUser(w, r)
	if !ok || !h.requireVenueAccounts(w) {
		return
	}
	coins, err := followedCoins(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	accounts, err := h.venueAccounts.ListVenueAccounts(r.Context(), au.ID)
	if err != nil {
		accountsError(w, "list accounts", err)
		return
	}
	snapshots, err := h.wallets.GetAccountSnapshots(r.Context(), accountIDs(accounts))
	if err != nil {
		accountsError(w, "read wallets", err)
		return
	}
	stored, err := h.wallets.GetVenueNetworks(r.Context(), networks.Venues)
	if err != nil {
		accountsError(w, "read networks", err)
		return
	}
	out := make([]accountAddressesView, 0, len(accounts))
	for _, a := range accounts {
		snap := snapshots[a.ID]
		v := accountAddressesView{
			AccountID: a.ID, ExchangeID: a.ExchangeID, Label: a.Label, VenueUID: maskUID(a.VenueUID), Addresses: []addressView{},
			ReadAt: snap.AddressesReadAt, Problem: snap.AddressesProblem,
		}
		for _, d := range snap.Addresses {
			if slices.Contains(coins, d.Coin) {
				// Binance names no contract with an address: its list of networks does.
				if d.Contract == "" {
					for _, n := range stored[a.ExchangeID].Networks {
						if n.Coin == d.Coin && n.Chain == d.Chain {
							d.Contract = n.Contract
						}
					}
				}
				known, why := networks.Identify(a.ExchangeID, domain.CoinNetwork{Coin: d.Coin, Chain: d.Chain, Contract: d.Contract})
				v.Addresses = append(v.Addresses, addressView{d, known.ID, known.Name, why})
			}
		}
		out = append(out, v)
	}
	writeOK(w, out)
}
