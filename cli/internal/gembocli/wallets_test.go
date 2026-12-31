package gembocli

import (
	"net/http"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
)

func some(s string) decimal.NullDecimal {
	return decimal.NewNullDecimal(decimal.RequireFromString(s))
}

func TestWalletsShowsWhatIsUnknownAsUnknown(t *testing.T) {
	f := newFakeAPI(t)
	known := WalletView{Wallet: Wallet{Name: "funding", ReadAt: &apiNow, Amounts: []WalletAmount{{Coin: "USDT", Total: decimal.NewFromInt(5)}}}, Known: true}
	empty := WalletView{Wallet: Wallet{Name: "spot", ReadAt: &apiNow, Amounts: []WalletAmount{}}, Known: true}
	unread := WalletView{Wallet: Wallet{Name: "trading", Problem: "the venue did not answer", Amounts: []WalletAmount{}}}
	w := Wallets{
		Accounts: []AccountWallets{{ExchangeID: "bybit", VenueUID: "********1234", Wallets: []WalletView{known, empty, unread}}, {ExchangeID: "okx", Label: "main", Wallets: []WalletView{}}},
		Totals:   []CoinTotal{{Coin: "USDT", Total: decimal.NewFromInt(5)}},
		Missing:  []string{"bybit ********1234, trading wallet: the venue did not answer"},
	}
	f.onData("GET /v1/wallets", http.StatusOK, w)
	r := f.run("", "wallets")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "funding", "empty", "UNKNOWN: the venue did not answer", "not stated", "okx main", "not read", "NOT of everything", "in no total")
	mustContain(t, "stderr", r.stderr, "1 wallet(s) or account(s) are unknown")
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.Contains(line, "trading") && strings.Contains(line, " 0 ") {
			t.Errorf("an unread wallet shows a zero: %s", line)
		}
	}

	w.Accounts, w.Missing, w.Complete = w.Accounts[:1], []string{}, true
	w.Accounts[0].Wallets = w.Accounts[0].Wallets[:2]
	f.onData("GET /v1/wallets", http.StatusOK, w)
	r = f.run("", "wallets")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Totals:")
	mustNotContain(t, "stdout", r.stdout, "UNKNOWN", "NOT of everything")
}

func TestWalletsHistoryListsEveryChange(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/account/venue-accounts", http.StatusOK, []VenueAccount{{ID: "a1", ExchangeID: "bybit", Label: "main"}, {ID: "a2", ExchangeID: "okx", Label: "hedge"}})
	bybit, okx := &ActivityEnd{AccountID: "a1", ExchangeID: "bybit", Wallet: "funding"}, &ActivityEnd{AccountID: "a2", ExchangeID: "okx"}
	f.onData("GET /v1/wallets/activity", http.StatusOK, ActivityList{
		From: "2020-02-01", To: "2020-03-01", More: true,
		Rows: []Activity{
			{Kind: ActivityTrading, At: apiNow, Coin: "USDT", Amount: decimal.RequireFromString("12.48"), ValueUSD: some("12.48"), Status: "done",
				Trading: &TradingDay{AccountID: "a1", ExchangeID: "bybit", Day: "2020-02-29", PricePnL: decimal.NewFromInt(13), Fee: decimal.RequireFromString("-0.52"), Other: decimal.NewFromInt(7)}},
			{ID: "m1", Kind: ActivityAccount, At: apiNow, Coin: "USDT", Amount: decimal.NewFromInt(100), ValueUSD: some("100"), From: bybit, To: okx,
				Fee: some("1"), FeeCoin: "USDT", Status: "pending", Origin: OriginExchange, Purpose: "margin\x1b[31m", Movements: []Movement{{Chain: "APTOS", TxID: "0xabc"}, {}}},
			{ID: "m2", Kind: ActivityDeposit, At: apiNow, Coin: "BTC", Amount: decimal.NewFromInt(2), To: okx, Status: "done", Origin: OriginExchange,
				PossibleMatches: []string{"m3", "m4"}},
		},
		Gaps: []ActivityGap{
			{AccountID: "a2", ExchangeID: "okx", Sources: []ActivityKind{ActivityWithdrawal, ActivityTrading}, From: apiNow.AddDate(0, 0, -2), To: apiNow, Reason: "the key may not read this"},
			{CredentialID: "c9", ExchangeID: "whitebit", Sources: []ActivityKind{ActivityWallet}, From: apiNow.AddDate(0, 0, -2), To: apiNow},
		},
	})
	r := f.run("", "wallets", "history", "-kind", "account", "-coin", "USDT", "-from", "2020-02-01", "-to", "2020-03-01", "-limit", "3", "-account", "a1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout,
		"From 2020-02-01 to 2020-03-01", "raise -limit",
		"bybit main", "+12.48", "partial", "price P&L +13, funding 0, fees -0.52; other +7, which no listed move explains",
		"bybit main funding", "okx hedge", "1 USDT", "on the exchange", "pending", "for: margin?[31m; network APTOS; tx 0xabc",
		"undecided", "unknown", "not stated", "other side may be m3 or m4",
		"Not read, so rows may be missing:", "okx hedge: withdrawals, trading from", "(the key may not read this)", "whitebit (credential c9): moves between wallets")
	mustNotContain(t, "stdout", r.stdout, "\x1b")
	if got := f.askedFor(http.MethodGet, "/v1/wallets/activity"); len(got) != 1 ||
		got[0].Path != "/v1/wallets/activity?account=a1&coin=USDT&from=2020-02-01&kind=account&limit=3&to=2020-03-01" {
		t.Errorf("asked %+v", got)
	}

	f.onData("GET /v1/wallets/activity", http.StatusOK, ActivityList{From: "2020-02-01", To: "2020-03-01"})
	r = f.run("", "wallets", "history")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Nothing is listed")
	mustNotContain(t, "stdout", r.stdout, "Not read", "older rows")
}

func TestWalletsPurpose(t *testing.T) {
	f := newFakeAPI(t)
	row := Activity{ID: "m1", Kind: ActivityAccount, At: apiNow, Coin: "USDT", Amount: decimal.NewFromInt(100), Purpose: "margin for BTC"}
	f.onData("PUT /v1/wallets/activity/{id}/purpose", http.StatusOK, row)
	r := f.run("", "wallets", "purpose", "m1", "margin", "for BTC")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "account of 100 USDT", "is for: margin for BTC", f.srv.URL)
	wantExactBody(t, oneChange(t, f, "PUT", "/v1/wallets/activity/m1/purpose"), map[string]any{"purpose": "margin for BTC"})

	f = newFakeAPI(t)
	row.Purpose = ""
	f.onData("PUT /v1/wallets/activity/{id}/purpose", http.StatusOK, row)
	r = f.run("", "wallets", "purpose", "m1", "-clear")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "has no purpose now")
	wantExactBody(t, oneChange(t, f, "PUT", "/v1/wallets/activity/m1/purpose"), map[string]any{"purpose": ""})

	for _, args := range [][]string{{}, {"m1"}, {"m1", " "}, {"m1", "x", "-clear"}, {"-clear"}} {
		wantCode(t, f.run("", append([]string{"wallets", "purpose"}, args...)...), 2)
	}
}

func TestWalletsNetworksAndAddresses(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("GET /v1/wallets/networks", http.StatusOK, Networks{
		Routes: []Route{
			{Coin: "USDT", From: "bybit", To: "okx", NetworkName: "Tron", Open: true, Fee: some("1"), Min: some("10"), Chosen: true},
			{Coin: "USDT", From: "okx", To: "bybit", NetworkName: "Tron", Reasons: []string{"withdrawals are closed at okx"}},
		},
		Venues: []VenueNetworks{{ExchangeID: "bybit", ReadAt: &apiNow, Networks: []VenueNetwork{{CoinNetwork{"USDT", "ODD"}, "not a network Gembo has verified"}}}, {ExchangeID: "binance"}},
	})
	r := f.run("", "wallets", "networks", "USDT")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "cheapest", "withdrawals are closed at okx", "unknown", "USDT on ODD", "binance: its networks have not been read")
	if got := f.asked(); got[0].Path != "/v1/wallets/networks?coin=USDT" {
		t.Errorf("asked %+v", got)
	}
	f.onData("GET /v1/wallets/addresses", http.StatusOK, []AccountAddresses{
		{ExchangeID: "bybit", Label: "main", ReadAt: &apiNow, Addresses: []AddressView{
			{DepositAddress: DepositAddress{Coin: "USDT", Chain: "TRX", Address: "Tgood"}, NetworkName: "Tron"},
			{DepositAddress: DepositAddress{Coin: "USDT", Chain: "ODD", Address: "0xodd"}, Unknown: "not a network Gembo has verified"},
		}},
		{ExchangeID: "okx", Label: "sub"},
	})
	r = f.run("", "wallets", "addresses")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "Tgood", "Tron", "NOT VERIFIED", "okx sub: not read yet")
	wantCode(t, f.run("", "wallets", "sideways"), 2)
	wantCode(t, f.run("", "wallets", "networks", "USDT", "USDC"), 2)
}

func TestAccounts(t *testing.T) {
	f := newFakeAPI(t)
	yes, no := true, false
	check := &KeyCheck{Status: KeyCheckOK, Read: &yes, Trade: &no, Warnings: []string{"This key works from any address."}}
	acc := VenueAccount{ID: "a1", ExchangeID: "bybit", VenueUID: "********1234", Kind: "sub", KindSource: FactStated, ParentUID: "********9999",
		Credentials: []AccountCredential{{ID: "c1", Title: "trade"}}, ReadKeys: []VenueKey{{ID: "k1", Title: "read", Check: check}},
		Capabilities: []Capability{{Name: "move_to_master", Reason: "Gembo does not move money yet."}}}
	f.onData("GET /v1/account/venue-accounts", http.StatusOK, []VenueAccount{acc})
	r := f.run("", "accounts", "list")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "sub (as you said)", "of master account ********9999", "credential trade (c1): not checked yet",
		"may read yes, trade no, move between wallets not stated", "WARNING: This key works", "move to master", "Gembo does not move money yet.")

	f.onData("PUT /v1/account/venue-accounts/{id}", http.StatusOK, acc)
	wantCode(t, f.run("", "accounts", "set", "a1", "-label", "main", "-master", ""), 0)
	wantExactBody(t, oneChange(t, f, "PUT", "/v1/account/venue-accounts/a1"), map[string]any{"label": "main", "parent_id": ""})
	wantCode(t, f.run("", "accounts", "set", "a1"), 2)
}

func TestAccountsKeysPrintNoSecret(t *testing.T) {
	f := newFakeAPI(t)
	f.onData("POST /v1/account/venue-keys", http.StatusCreated, VenueKey{ID: "k1", AccountID: "a2", Title: "read", APIKey: "********7890", Check: &KeyCheck{Status: KeyCheckOK}})
	r := f.run(testKey+"\n"+testSecret+"\n"+testPassphrase+"\n", "accounts", "keys", "add", "-exchange", "okx", "-title", "read", "-master-of", "a1", "-secrets-stdin")
	wantCode(t, r, 0)
	mustNotContain(t, "output", r.stdout+r.stderr, testKey, testSecret, testPassphrase)
	wantExactBody(t, oneChange(t, f, "POST", "/v1/account/venue-keys"), map[string]any{
		"exchange_id": "okx", "title": "read", "api_key": testKey, "api_secret": testSecret, "passphrase": testPassphrase, "master_of": "a1"})
	wantCode(t, f.run("", "accounts", "keys", "add", "-exchange", "aster", "-title", "read", "-secrets-stdin"), 2)

	f = newFakeAPI(t)
	f.on("DELETE /v1/account/venue-keys/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	wantCode(t, f.run("n\n", "accounts", "keys", "remove", "k1"), 1)
	nothingChanged(t, f)
	wantCode(t, f.run("", "accounts", "keys", "remove", "k1", "-yes"), 0)
	oneChange(t, f, "DELETE", "/v1/account/venue-keys/k1")
}

func TestCredentialsCheck(t *testing.T) {
	f := storedAccounts(t)
	f.on("POST /v1/account/credentials/{id}/check", func(w http.ResponseWriter, r *http.Request) {
		c := Credential{ID: r.PathValue("id"), ExchangeID: "bybit", Title: "T", Check: &KeyCheck{Status: KeyCheckOK, Warnings: []string{"This key can withdraw."}}}
		if c.ID == "cred-2" {
			c.Check = &KeyCheck{Status: "failed", Reason: "the venue did not accept the key"}
		}
		reply(w, http.StatusOK, c)
	})
	r := f.run("", "credentials", "check", "cred-1")
	wantCode(t, r, 0)
	mustContain(t, "stdout", r.stdout, "WARNING: This key can withdraw.", "withdraw not stated")
	r = f.run("", "credentials", "check")
	wantCode(t, r, 1)
	mustContain(t, "stdout", r.stdout, "cred-1", "failed: the venue did not accept the key")
	mustContain(t, "stderr", r.stderr, "1 key(s) did not pass")
}

func TestCredentialsUpdateSaysTheAccountIsTheSame(t *testing.T) {
	f := storedAccounts(t)
	wantCode(t, f.run(testKey+"\n"+testSecret+"\n", "credentials", "update", "cred-1", "-new-key", "-secrets-stdin", "-same-account"), 0)
	if got := decodeBody(t, changes(f)[0]); got["same_account"] != true {
		t.Errorf("sent %v", got)
	}
	wantCode(t, f.run("", "credentials", "update", "cred-1", "-title", "T", "-same-account"), 2)
}
