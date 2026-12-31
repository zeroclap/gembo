package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/store/storetest"
)

const (
	uidA = "700000001234"
	uidB = "700000005678"
)

// accountsWorld is a handler over stores in memory and venues that know the keys
// it is given.
type accountsWorld struct {
	t      *testing.T
	users  *mockUserStore
	stored *storetest.VenueAccounts
	keys   map[string]domain.KeyInfo // what a venue says, by API key
	errs   map[string]error
	h      *Handler
}

func newAccountsWorld(t *testing.T) *accountsWorld {
	t.Helper()
	w := &accountsWorld{t: t, users: newMockUserStore(), stored: storetest.NewVenueAccounts(), keys: map[string]domain.KeyInfo{}, errs: map[string]error{}}
	w.stored.OnCheck = func(id, account string, check domain.KeyCheck) {
		for user := range w.users.credsByUser {
			for i := range w.users.credsByUser[user] {
				if c := &w.users.credsByUser[user][i]; c.ID == id {
					c.Check = &check
					if account != "" {
						c.VenueAccountID = account
					}
				}
			}
		}
	}
	w.h = newAccountHandler(w.users)
	WithVenueAccounts(w.stored, w.stored)(w.h)
	WithKeyInspector(func(_ context.Context, key domain.CredentialKey) (domain.KeyInfo, error) {
		if err := w.errs[key.APIKey]; err != nil {
			return domain.KeyInfo{}, err
		}
		info, ok := w.keys[key.APIKey]
		if !ok {
			return info, &ccxt.Error{Type: "AuthenticationError", Message: "bad key " + key.APIKey}
		}
		return info, nil
	})(w.h)
	return w
}

func (w *accountsWorld) do(method, path, body string) (int, string) {
	w.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken())
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	for _, uid := range []string{uidA, uidB} {
		if strings.Contains(rec.Body.String(), uid) {
			w.t.Errorf("%s %s serves a venue's whole id of an account: %s", method, path, rec.Body)
		}
	}
	return rec.Code, rec.Body.String()
}

// read decodes the data of a reply that must have the status.
func read[T any](w *accountsWorld, status int, method, path, body string) T {
	w.t.Helper()
	code, reply := w.do(method, path, body)
	var out struct{ Data T }
	if code != status {
		w.t.Fatalf("%s %s = %d %s, want %d", method, path, code, reply, status)
	}
	if status != http.StatusNoContent {
		if err := json.Unmarshal([]byte(reply), &out); err != nil {
			w.t.Fatal(err)
		}
	}
	return out.Data
}

func (w *accountsWorld) refused(status int, code, method, path, body string) {
	w.t.Helper()
	got, reply := w.do(method, path, body)
	if got != status || !strings.Contains(reply, `"code":"`+code+`"`) {
		w.t.Errorf("%s %s = %d %s, want %d %s", method, path, got, reply, status, code)
	}
}

func boolPtr(b bool) *bool { return &b }

func tradingKey(uid string) domain.KeyInfo {
	return domain.KeyInfo{AccountUID: uid, Kind: domain.VenueAccountMaster, Read: boolPtr(true), Trade: boolPtr(true),
		Withdraw: boolPtr(false), MoveWallets: boolPtr(false), MoveAccounts: boolPtr(false), IPRestricted: boolPtr(true)}
}

func readingKey(uid string) domain.KeyInfo {
	k := tradingKey(uid)
	k.Trade = boolPtr(false)
	return k
}

const newBybit = `{"exchange_id":"bybit","title":"T","api_key":"%","api_secret":"secret"}`

func withKey(body, key string) string { return strings.Replace(body, "%", key, 1) }

func TestACredentialIsCheckedWhenStored(t *testing.T) {
	w := newAccountsWorld(t)
	withdraws := tradingKey(uidA)
	withdraws.Withdraw = boolPtr(true)
	w.keys["one"], w.keys["two"] = withdraws, tradingKey(uidA)
	one := read[exchangeCredentialView](w, 201, "POST", "/v1/account/credentials", withKey(newBybit, "one"))
	if one.Check == nil || one.Check.Status != domain.KeyCheckOK || len(one.Check.Warnings) != 1 || !strings.Contains(one.Check.Warnings[0], "can withdraw") {
		t.Errorf("check = %+v, want a warning of withdrawals", one.Check)
	}
	two := read[exchangeCredentialView](w, 201, "POST", "/v1/account/credentials", withKey(newBybit, "two"))
	if two.VenueAccountID == "" || two.VenueAccountID != one.VenueAccountID {
		t.Errorf("two keys of one account are linked to %q and %q", one.VenueAccountID, two.VenueAccountID)
	}
	// A key the venue refuses is stored, since nothing depends on it, and says so.
	bad := read[exchangeCredentialView](w, 201, "POST", "/v1/account/credentials", withKey(newBybit, "bad"))
	if bad.Check == nil || bad.Check.Status != domain.KeyCheckFailed || bad.VenueAccountID != "" || strings.Contains(bad.Check.Reason, "bad key") {
		t.Errorf("a refused key: %+v", bad.Check)
	}
	w.keys["bad"] = tradingKey(uidB)
	if again := read[exchangeCredentialView](w, 200, "POST", "/v1/account/credentials/"+bad.ID+"/check", ""); again.Check.Status != domain.KeyCheckOK || again.VenueAccountID == "" {
		t.Errorf("checked again: %+v", again)
	}
	w.refused(404, "not_found", "POST", "/v1/account/credentials/none/check", "")
	w.h.inspectKey = nil
	w.refused(503, "check_unavailable", "POST", "/v1/account/credentials/"+bad.ID+"/check", "")
}

func TestReplacingAKey(t *testing.T) {
	silent := base.Unavailable{Reason: "not stated"}
	for name, c := range map[string]struct {
		linked, positions bool
		old, next         any // domain.KeyInfo or error
		same              bool
		status            int
		code              string
	}{
		"the same account":                          {linked: true, positions: true, next: tradingKey(uidA), status: 200},
		"another account":                           {linked: true, next: tradingKey(uidB), status: 409, code: "another_account"},
		"another account, and said to be the same":  {linked: true, next: tradingKey(uidB), same: true, status: 409, code: "another_account"},
		"one the venue refuses":                     {linked: true, next: errors.New("no"), same: true, status: 422, code: "key_check_failed"},
		"unlinked, refused, with positions":         {positions: true, next: errors.New("no"), same: true, status: 422, code: "key_check_failed"},
		"unlinked, refused, nothing depends on it":  {next: errors.New("no"), status: 200},
		"unlinked, the old key says another":        {old: tradingKey(uidA), next: tradingKey(uidB), same: true, status: 409, code: "another_account"},
		"unlinked, the old key says the same":       {positions: true, old: tradingKey(uidA), next: tradingKey(uidA), status: 200},
		"unlinked, the old key is dead":             {positions: true, old: errors.New("expired"), next: tradingKey(uidA), status: 409, code: "account_not_confirmed"},
		"the old key is dead, said to be the same":  {positions: true, old: errors.New("expired"), next: tradingKey(uidA), same: true, status: 200},
		"a venue that cannot tell, with positions":  {positions: true, next: silent, status: 409, code: "account_not_confirmed"},
		"a venue that cannot tell, said to be same": {positions: true, next: silent, same: true, status: 200},
		"a venue that cannot tell, unused":          {next: silent, status: 200},
	} {
		t.Run(name, func(t *testing.T) {
			w := newAccountsWorld(t)
			say := func(key string, v any) {
				switch v := v.(type) {
				case domain.KeyInfo:
					w.keys[key] = v
				case error:
					w.errs[key] = v
				}
			}
			say("old", c.old)
			say("next", c.next)
			cred := domain.ExchangeCredential{ID: "cred-1", UserID: "test-user-id", ExchangeID: "bybit", Title: "T", APIKey: "old", APISecret: "s",
				Check: &domain.KeyCheck{Status: domain.KeyCheckOK, Reason: "of the old key"}}
			if c.linked {
				a, _ := w.stored.SaveVenueAccount(context.Background(), domain.VenueAccount{UserID: cred.UserID, ExchangeID: "bybit", VenueUID: uidA})
				cred.VenueAccountID = a.ID
			}
			w.users.credsByUser[cred.UserID] = []domain.ExchangeCredential{cred}
			w.stored.Positions["cred-1"] = c.positions
			body := withKey(newBybit, "next")
			if c.same {
				body = strings.TrimSuffix(body, "}") + `,"same_account":true}`
			}
			if c.status != 200 {
				w.refused(c.status, c.code, "PUT", "/v1/account/credentials/cred-1", body)
				if got := w.users.credsByUser[cred.UserID][0]; got.APIKey != "old" || got.Check.Reason != "of the old key" {
					t.Errorf("a refused key changed the stored one: %+v", got)
				}
				return
			}
			got := read[exchangeCredentialView](w, 200, "PUT", "/v1/account/credentials/cred-1", body)
			if w.users.credsByUser[cred.UserID][0].APIKey != "next" || got.Check == nil || got.Check.Reason == "of the old key" {
				t.Errorf("after: %+v", got)
			}
		})
	}
}

// Nothing is asked of a venue when only a title changes.
func TestARenamedCredentialIsNotChecked(t *testing.T) {
	w := newAccountsWorld(t)
	w.keys["one"] = tradingKey(uidA)
	c := read[exchangeCredentialView](w, 201, "POST", "/v1/account/credentials", withKey(newBybit, "one"))
	w.errs["one"] = errors.New("asked")
	got := read[exchangeCredentialView](w, 200, "PUT", "/v1/account/credentials/"+c.ID, `{"exchange_id":"bybit","title":"New"}`)
	if got.Title != "New" || got.Check == nil || got.Check.Status != domain.KeyCheckOK || got.VenueAccountID != c.VenueAccountID {
		t.Errorf("renamed = %+v", got)
	}
}

func TestReadKeys(t *testing.T) {
	w := newAccountsWorld(t)
	ctx := context.Background()
	sub, _ := w.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: "test-user-id", ExchangeID: "bybit", VenueUID: "500000000001", Kind: domain.VenueAccountSub,
		KindSource: domain.FactFromVenue, ParentUID: uidA, ParentSource: domain.FactFromVenue})
	theirs, _ := w.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: "other", ExchangeID: "bybit", VenueUID: uidA})
	const path = "/v1/account/venue-keys"
	w.keys["reads"], w.keys["trades"], w.keys["stranger"] = readingKey(uidA), tradingKey(uidA), readingKey(uidB)
	vague := readingKey(uidA)
	vague.MoveAccounts = nil
	w.keys["vague"], w.keys["nameless"] = vague, readingKey("")
	of := func(key, account string) string {
		return strings.TrimSuffix(withKey(newBybit, key), "}") + `,"master_of":"` + account + `"}`
	}
	w.refused(422, "key_not_read_only", "POST", path, withKey(newBybit, "trades"))
	w.refused(422, "key_not_read_only", "POST", path, withKey(newBybit, "vague"))
	w.refused(422, "key_check_failed", "POST", path, withKey(newBybit, "nameless"))
	w.refused(422, "key_check_failed", "POST", path, withKey(newBybit, "unknown"))
	w.refused(409, "not_its_master", "POST", path, of("stranger", sub.ID))
	w.refused(400, "invalid_key", "POST", path, of("reads", theirs.ID))
	w.refused(400, "invalid_key", "POST", path, `{"exchange_id":"whitebit","title":"T","api_key":"a","api_secret":"b"}`)
	if keys, _ := w.stored.ListVenueAccountKeys(ctx, ""); len(keys) != 0 {
		t.Fatalf("a refused key was stored: %+v", keys)
	}

	key := read[venueKeyView](w, 201, "POST", path, of("reads", sub.ID))
	if key.Check == nil || key.Check.Status != domain.KeyCheckOK {
		t.Errorf("key = %+v", key)
	}
	accounts := read[[]venueAccountView](w, 200, "GET", "/v1/account/venue-accounts", "")
	if len(accounts) != 2 {
		t.Fatalf("accounts = %+v, want the sub-account and its master", accounts)
	}
	for _, a := range accounts {
		if a.ID == sub.ID && (a.ParentID != key.AccountID || a.ParentUID != "********1234") {
			t.Errorf("sub = %+v", a)
		}
		if a.ID == key.AccountID && (len(a.ReadKeys) != 1 || len(a.Capabilities) == 0) {
			t.Errorf("master = %+v", a)
		}
	}
	// It is no credential that trading could take.
	if n := len(w.users.credsByUser["test-user-id"]); n != 0 {
		t.Errorf("%d trading credentials", n)
	}
	read[any](w, 204, "DELETE", path+"/"+key.ID, "")
	w.refused(404, "not_found", "DELETE", path+"/"+key.ID, "")
}

func TestDescribingAnAccount(t *testing.T) {
	w := newAccountsWorld(t)
	ctx := context.Background()
	save := func(user, uid string, a domain.VenueAccount) string {
		a.UserID, a.ExchangeID, a.VenueUID = user, "okx", uid
		got, _ := w.stored.SaveVenueAccount(ctx, a)
		return "/v1/account/venue-accounts/" + got.ID
	}
	id := func(path string) string { return path[strings.LastIndex(path, "/")+1:] }
	open := save("test-user-id", "1", domain.VenueAccount{})
	master := save("test-user-id", "2", domain.VenueAccount{Kind: domain.VenueAccountMaster, KindSource: domain.FactFromVenue})
	theirs := save("other", "3", domain.VenueAccount{})

	if a := read[venueAccountView](w, 200, "PUT", master, `{"label":" main "}`); a.Label != "main" || a.Kind != domain.VenueAccountMaster {
		t.Errorf("renamed = %+v", a)
	}
	w.refused(409, "stated_by_venue", "PUT", master, `{"kind":"sub"}`)
	w.refused(404, "not_found", "PUT", theirs, `{"label":"mine"}`)
	w.refused(400, "invalid_account", "PUT", open, `{"kind":"wallet"}`)
	w.refused(400, "invalid_account", "PUT", open, `{"parent_id":"`+id(master)+`"}`) // not said to be a sub
	w.refused(400, "invalid_account", "PUT", open, `{"kind":"sub","parent_id":"`+id(theirs)+`"}`)
	w.refused(400, "invalid_body", "PUT", open, `{"venue_uid":"9"}`)
	a := read[venueAccountView](w, 200, "PUT", open, `{"kind":"sub","parent_id":"`+id(master)+`"}`)
	if a.ParentID != id(master) || a.ParentSource != domain.FactStated || a.KindSource != domain.FactStated {
		t.Errorf("said to be a sub-account = %+v", a)
	}
	if a := read[venueAccountView](w, 200, "PUT", open, `{"kind":"unknown"}`); a.ParentID != "" || a.KindSource != "" {
		t.Errorf("no longer = %+v", a)
	}
}

func TestWallets(t *testing.T) {
	w := newAccountsWorld(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-time.Hour)
	holds := func(name, total, free string, at *time.Time, problem string) domain.Wallet {
		a := domain.WalletAmount{Coin: "USDT", Total: decimal.RequireFromString(total)}
		if free != "" {
			a.Free = decimal.NewNullDecimal(decimal.RequireFromString(free))
		}
		return domain.Wallet{Name: name, Amounts: []domain.WalletAmount{a}, ReadAt: at, Problem: problem}
	}
	add := func(user, uid string, wallets ...domain.Wallet) string {
		a, _ := w.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: user, ExchangeID: "bybit", VenueUID: uid})
		_ = w.stored.SetAccountSnapshot(ctx, domain.AccountSnapshot{AccountID: a.ID, ExchangeID: "bybit", Wallets: wallets,
			MovementProblems: map[domain.MovementKind]string{domain.MovementWithdrawal: "the key may not"}})
		return a.ID
	}
	id := add("test-user-id", uidA, holds("funding", "5", "5", &now, ""), holds("trading", "7", "6", &now, ""))
	stranger := add("other", uidB, holds("funding", "1000", "1000", &now, ""))

	got := read[walletsView](w, 200, "GET", "/v1/wallets", "")
	if len(got.Accounts) != 1 || !got.Complete || len(got.Totals) != 1 || got.Totals[0].Total.String() != "12" || got.Totals[0].Free.Decimal.String() != "11" {
		t.Errorf("wallets = %+v", got)
	}

	// What is not known is not summed, and is named.
	add("test-user-id", uidA, holds("funding", "5", "", &now, ""), holds("trading", "7", "6", &old, "refused"))
	w.users.credsByUser["test-user-id"] = []domain.ExchangeCredential{{ID: "c", UserID: "test-user-id", ExchangeID: "whitebit", Title: "W"}}
	got = read[walletsView](w, 200, "GET", "/v1/wallets", "")
	if got.Complete || got.Totals[0].Total.String() != "5" || got.Totals[0].Free.Valid || got.Accounts[0].Wallets[1].Known {
		t.Errorf("wallets = %+v", got)
	}
	if m := strings.Join(got.Missing, "\n"); !strings.Contains(m, "trading wallet: refused") || !strings.Contains(m, "credential W (whitebit)") {
		t.Errorf("missing = %s", m)
	}

	day := func(n int) time.Time { return time.Date(2026, 12, n, 5, 0, 0, 0, time.UTC) }
	for i, a := range []string{id, id, stranger} {
		m := domain.Movement{UserID: "test-user-id", AccountID: a, Kind: domain.MovementDeposit, VenueID: string(rune('a' + i)), Coin: "USDT", At: day(10 + i)}
		if a == stranger {
			m.UserID = "other"
		}
		_ = w.stored.SaveMovements(ctx, []domain.Movement{m})
	}
	_ = w.stored.AddMovementSpan(ctx, domain.MovementSpan{AccountID: id, Kind: domain.MovementDeposit, From: day(1), To: day(5)})
	_ = w.stored.AddMovementSpan(ctx, domain.MovementSpan{AccountID: id, Kind: domain.MovementDeposit, From: day(8), To: day(12)})
	all := read[movementsView](w, 200, "GET", "/v1/wallets/movements", "")
	if len(all.Movements) != 2 || all.More || len(all.Coverage) != 4 || len(all.Coverage[0].Spans) != 2 || all.Coverage[1].Problem == "" || len(all.Coverage[1].Spans) != 0 {
		t.Errorf("movements = %+v", all)
	}
	if one := read[movementsView](w, 200, "GET", "/v1/wallets/movements?limit=1&kind=deposit&coin=usdt&account="+id, ""); len(one.Movements) != 1 || !one.More || len(one.Coverage) != 1 {
		t.Errorf("one = %+v", one)
	}
	if d := read[movementsView](w, 200, "GET", "/v1/wallets/movements?from=2026-12-10&to=2026-12-10", ""); len(d.Movements) != 1 {
		t.Errorf("a day = %+v", d)
	}
	w.refused(404, "not_found", "GET", "/v1/wallets/movements?account="+stranger, "")
	for _, q := range []string{"kind=x", "limit=0", "limit=1001", "from=x", "from=2026-12-02&to=2026-12-01"} {
		w.refused(400, "invalid_query", "GET", "/v1/wallets/movements?"+q, "")
	}
}

func TestNetworksAndAddresses(t *testing.T) {
	w := newAccountsWorld(t)
	ctx := context.Background()
	const tron = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	fee := decimal.NewNullDecimal(decimal.NewFromInt(1))
	for venue, chain := range map[string]string{"bybit": "TRX", "binance": "TRX"} {
		_ = w.stored.SetVenueNetworks(ctx, domain.VenueNetworks{ExchangeID: venue, ReadAt: time.Now(), Networks: []domain.CoinNetwork{
			{Coin: "USDT", Chain: chain, Contract: tron, Deposit: true, Withdraw: venue == "bybit", WithdrawFee: fee},
			{Coin: "USDC", Chain: "SOMETHING", Contract: "x", Deposit: true, Withdraw: true},
		}})
	}
	got := read[networksView](w, 200, "GET", "/v1/wallets/networks?coin=usdt", "")
	if len(got.Routes) != 2 || len(got.Venues) != 3 || got.Venues[2].ReadAt != nil {
		t.Fatalf("networks = %+v", got)
	}
	for _, r := range got.Routes {
		if r.Open != (r.From == "bybit") || (!r.Open && len(r.Reasons) == 0) {
			t.Errorf("route = %+v", r)
		}
	}
	if all := read[networksView](w, 200, "GET", "/v1/wallets/networks", ""); len(all.Venues[0].Networks) != 2 || len(all.Routes) != 2 {
		t.Errorf("every coin = %+v", all)
	}
	w.refused(400, "invalid_query", "GET", "/v1/wallets/networks?coin=BTC", "")

	a, _ := w.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: "test-user-id", ExchangeID: "binance", VenueUID: uidA})
	now := time.Now()
	_ = w.stored.SetAccountSnapshot(ctx, domain.AccountSnapshot{AccountID: a.ID, AddressesReadAt: &now, Addresses: []domain.DepositAddress{
		{Coin: "USDT", Chain: "TRX", Address: "Taddress"}, {Coin: "USDC", Chain: "SOMETHING", Address: "elsewhere"},
	}})
	addresses := read[[]accountAddressesView](w, 200, "GET", "/v1/wallets/addresses", "")
	if len(addresses) != 1 || len(addresses[0].Addresses) != 2 {
		t.Fatalf("addresses = %+v", addresses)
	}
	// Binance names no contract with an address: the one of its networks counts.
	if d := addresses[0].Addresses[0]; d.Network == "" || d.Unknown != "" {
		t.Errorf("a known network = %+v", d)
	}
	if d := addresses[0].Addresses[1]; d.Network != "" || d.Unknown == "" {
		t.Errorf("an unknown network = %+v", d)
	}
}

func TestAccountsNeedADatabase(t *testing.T) {
	w := newAccountsWorld(t)
	w.h.venueAccounts = nil
	w.refused(503, "accounts_unavailable", "GET", "/v1/wallets", "")
}
