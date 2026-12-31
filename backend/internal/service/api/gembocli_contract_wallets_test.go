package api

// The gembo commands about accounts and wallets (issue #374), run as the built
// CLI against the real handlers.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestGemboCLIAccountsAndWallets(t *testing.T) {
	w := newAccountsWorld(t)
	srv := gemboServer(t, w.h)
	cli := func(stdin string, args ...string) cliRun {
		t.Helper()
		r := runGembo(t, srv.URL, stdin, args...)
		for _, s := range []string{uidA, uidB, "contract-secret"} {
			if strings.Contains(r.stdout+r.stderr, s) {
				t.Errorf("gembo %v prints %q", args, s)
			}
		}
		return r
	}
	ctx := context.Background()
	trades, other, reads := domainKey("trades"), domainKey("other"), domainKey("reads")
	secrets := func(key string) string { return key + "\ncontract-secret\n" }
	withdraws := tradingKey(uidA)
	withdraws.Withdraw = boolPtr(true)
	w.keys[trades], w.keys[other], w.keys[reads] = withdraws, tradingKey(uidB), readingKey(uidA)

	cli(secrets(trades), "credentials", "add", "-exchange", "bybit", "-title", "main", "-secrets-stdin").want(t, 0, "WARNING", "can withdraw")
	cred := w.users.credsByUser["test-user-id"][0]
	cli("", "credentials", "check").want(t, 0, "withdraw yes", "WARNING")
	cli("", "credentials", "list").want(t, 0, "CHECK", "ok")
	cli(secrets(other), "credentials", "update", "-new-key", "-secrets-stdin", "-same-account", cred.ID).want(t, 1, "another_account")

	cli("", "accounts", "list").want(t, 0, "bybit ********1234", "kind master", "credential main", "CAN")
	cli("", "accounts", "set", cred.VenueAccountID, "-label", "main-account").want(t, 0, "bybit main-account")
	cli("", "accounts", "set", cred.VenueAccountID, "-kind", "sub").want(t, 1, "stated_by_venue")
	cli(secrets(trades), "accounts", "keys", "add", "-exchange", "bybit", "-title", "r", "-secrets-stdin").want(t, 1, "key_not_read_only")
	cli(secrets(reads), "accounts", "keys", "add", "-exchange", "bybit", "-title", "r", "-secrets-stdin").want(t, 0, "Stored read key", "trade no")
	keys, _ := w.stored.ListVenueAccountKeys(ctx, "test-user-id")
	if len(keys) != 1 {
		t.Fatalf("read keys = %+v", keys)
	}

	now := time.Now().UTC()
	const tron = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	wallet := domain.Wallet{Name: domain.WalletTrading, ReadAt: &now, Amounts: []domain.WalletAmount{{Coin: "USDT", Total: decimal.NewFromInt(41)}}}
	snapshot := domain.AccountSnapshot{AccountID: cred.VenueAccountID, ExchangeID: "bybit", Wallets: []domain.Wallet{wallet}, AddressesReadAt: &now,
		Addresses: []domain.DepositAddress{{Coin: "USDT", Chain: "TRX", Contract: tron, Address: "Tdeposit"}}}
	_ = w.stored.SetAccountSnapshot(ctx, snapshot)
	cli("", "wallets").want(t, 0, "main-account", "trading", "41", "not stated", "Totals:")
	snapshot.Wallets[0].Problem, snapshot.Wallets[0].ReadAt = "refused", nil
	_ = w.stored.SetAccountSnapshot(ctx, snapshot)
	cli("", "wallets").want(t, 1, "UNKNOWN", "NOT of everything")

	_ = w.stored.SaveMovements(ctx, []domain.Movement{{UserID: "test-user-id", AccountID: cred.VenueAccountID, Kind: domain.MovementDeposit, VenueID: "d1",
		Coin: "USDT", Amount: decimal.NewFromInt(17), ToWallet: domain.WalletFunding, Status: domain.MovementDone, At: now}})
	cli("", "wallets", "history", "-kind", "deposit", "-coin", "USDT").want(t, 0, "17", "funding", "on the exchange", "Not read", "deposits")
	cli("", "wallets", "history", "-kind", "gift").want(t, 1, "invalid_query")

	paid := decimal.RequireFromString("2.5")
	WithLedgerStore(&mockLedgerStore{entries: []domain.LedgerEntry{{UserID: "test-user-id", CredentialID: cred.ID, ExchangeID: "bybit", Key: "1", Type: "SETTLEMENT",
		Symbol: "BTC/USDT:USDT", Currency: "USDT", Change: paid, Funding: paid, At: now}}})(w.h)
	cli("", "wallets", "history").want(t, 0, "bybit main-account", "trading", "+2.5", "funding +2.5", "partial")

	moved, _ := w.stored.ListMovements(ctx, "test-user-id", domain.MovementFilter{})
	cli("", "wallets", "purpose", moved[0].ID, "margin for the hedge").want(t, 0, "deposit of 17 USDT", "is for: margin for the hedge")
	cli("", "wallets", "history", "-kind", "deposit").want(t, 0, "for: margin for the hedge")
	oneJSON[any](t, cli("", "-json", "wallets", "purpose", moved[0].ID, "-clear"))
	cli("", "wallets", "purpose", "nothing", "x").want(t, 1, "not_found")

	for _, venue := range []string{"bybit", "binance"} {
		_ = w.stored.SetVenueNetworks(ctx, domain.VenueNetworks{ExchangeID: venue, ReadAt: now, Networks: []domain.CoinNetwork{
			{Coin: "USDT", Chain: "TRX", Contract: tron, Deposit: true, Withdraw: true, WithdrawFee: decimal.NewNullDecimal(decimal.NewFromInt(1))}}})
	}
	cli("", "wallets", "networks", "USDT").want(t, 0, "cheapest", "okx: its networks have not been read")
	cli("", "wallets", "addresses", "USDT").want(t, 0, "Tdeposit")
	for _, args := range [][]string{{"credentials", "check"}, {"accounts", "list"}, {"wallets", "history"}, {"wallets", "networks"}, {"wallets", "addresses"}} {
		oneJSON[any](t, cli("", append([]string{"-json"}, args...)...))
	}

	cli("", "accounts", "keys", "remove", "-yes", keys[0].ID).want(t, 0, "Removed read key")
}
