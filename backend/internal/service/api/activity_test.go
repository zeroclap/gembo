package api

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// activityWorld is a user with a bybit and an okx account, a transfer between
// them, a deposit, and what a day's funding did on bybit.
type activityWorld struct {
	*accountsWorld
	day                    time.Time // three days ago, the day of everything
	bybit, okx, stranger   string    // accounts
	sent, arrived, outside string    // movements
	theirs                 string
}

func newActivityWorld(t *testing.T) *activityWorld {
	t.Helper()
	w := &activityWorld{accountsWorld: newAccountsWorld(t), day: time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3)}
	ledger := &mockLedgerStore{}
	WithLedgerStore(ledger)(w.h)
	ctx := context.Background()
	account := func(user, exchange, uid string) string {
		a, err := w.stored.SaveVenueAccount(ctx, domain.VenueAccount{UserID: user, ExchangeID: exchange, VenueUID: uid})
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	w.bybit, w.okx = account("test-user-id", "bybit", uidA), account("test-user-id", "okx", uidB)
	w.stranger = account("other", "bybit", "900000000001")
	w.users.credsByUser["test-user-id"] = []domain.ExchangeCredential{
		{ID: "cred-bybit", UserID: "test-user-id", ExchangeID: "bybit", Title: "B", VenueAccountID: w.bybit},
		{ID: "cred-okx", UserID: "test-user-id", ExchangeID: "okx", Title: "O", VenueAccountID: w.okx},
	}

	save := func(m domain.Movement) string {
		if m.Coin == "" {
			m.Coin = "USDT"
		}
		m.Status = domain.MovementDone
		if err := w.stored.SaveMovements(ctx, []domain.Movement{m}); err != nil {
			t.Fatal(err)
		}
		all, _ := w.stored.ListMovements(ctx, m.UserID, domain.MovementFilter{})
		i := slices.IndexFunc(all, func(o domain.Movement) bool { return o.VenueID == m.VenueID })
		return all[i].ID
	}
	const tx = "0x8f2c4a1b9d3e5f7a0c2e4b6d8f1a3c5e7b9d0f2a4c6e8b1d3f5a7c9e0b2d4f6a"
	w.sent = save(domain.Movement{UserID: "test-user-id", AccountID: w.bybit, ExchangeID: "bybit", Kind: domain.MovementWithdrawal, VenueID: "w1",
		Amount: decimal.NewFromInt(100), Fee: decimal.NewNullDecimal(decimal.NewFromInt(1)), FeeCoin: "USDT", FromWallet: "funding", TxID: tx, At: w.day.Add(2 * time.Hour)})
	w.arrived = save(domain.Movement{UserID: "test-user-id", AccountID: w.okx, ExchangeID: "okx", Kind: domain.MovementDeposit, VenueID: "d1",
		Amount: decimal.NewFromInt(100), ToWallet: "funding", TxID: tx, At: w.day.Add(3 * time.Hour)})
	w.outside = save(domain.Movement{UserID: "test-user-id", AccountID: w.bybit, ExchangeID: "bybit", Kind: domain.MovementDeposit, VenueID: "d2", Coin: "BTC",
		Amount: decimal.RequireFromString("0.5"), ToWallet: "funding", At: w.day.Add(time.Hour)})
	w.theirs = save(domain.Movement{UserID: "other", AccountID: w.stranger, ExchangeID: "bybit", Kind: domain.MovementDeposit, VenueID: "d3",
		Amount: decimal.NewFromInt(7777), ToWallet: "funding", At: w.day.Add(time.Hour)})

	entry := func(user, cred string, funding int64) domain.LedgerEntry {
		d := decimal.NewFromInt(funding)
		return domain.LedgerEntry{UserID: user, CredentialID: cred, ExchangeID: "bybit", Key: "f-" + cred, Type: "SETTLEMENT", Symbol: "BTC/USDT:USDT",
			Currency: "USDT", Change: d, Funding: d, At: w.day.Add(8 * time.Hour)}
	}
	ledger.entries = []domain.LedgerEntry{entry("test-user-id", "cred-bybit", 4), entry("other", "cred-theirs", 7777)}
	now := time.Now().UTC()
	ledger.coverage = []domain.LedgerCoverage{{UserID: "test-user-id", CredentialID: "cred-bybit", From: w.day.AddDate(0, 0, -40), To: now}}
	for _, kind := range domain.MovementKinds {
		if err := w.stored.AddMovementSpan(ctx, domain.MovementSpan{AccountID: w.bybit, Kind: kind, From: w.day.AddDate(0, 0, -40), To: now}); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.stored.SetAccountSnapshot(ctx, domain.AccountSnapshot{AccountID: w.okx, ExchangeID: "okx",
		MovementProblems: map[domain.MovementKind]string{domain.MovementWithdrawal: "the key may not read this"}})
	return w
}

func (w *activityWorld) list(query string) activityView {
	w.t.Helper()
	out := read[activityView](w.accountsWorld, 200, "GET", "/v1/wallets/activity?"+query, "")
	for _, row := range out.Rows {
		if row.Amount.Equal(decimal.NewFromInt(7777)) {
			w.t.Errorf("%q serves another user's row: %+v", query, row)
		}
	}
	return out
}

func rowNames(v activityView) string {
	var out []string
	for _, r := range v.Rows {
		out = append(out, string(r.Kind)+" "+r.Coin+" "+r.Amount.String())
	}
	return strings.Join(out, ", ")
}

func TestTheActivityList(t *testing.T) {
	w := newActivityWorld(t)

	all := w.list("")
	if got := rowNames(all); got != "trading USDT 4, account USDT 100, deposit BTC 0.5" {
		t.Fatalf("rows = %s", got)
	}
	trading, moved, deposit := all.Rows[0], all.Rows[1], all.Rows[2]
	if trading.Trading == nil || trading.Trading.AccountID != w.bybit || !trading.Trading.Whole || trading.ValueUSD.Decimal.String() != "4" {
		t.Errorf("trading = %+v", trading)
	}
	if moved.ID != w.sent || moved.From.AccountID != w.bybit || moved.To.AccountID != w.okx || len(moved.Movements) != 2 ||
		moved.Fee.Decimal.String() != "1" || moved.Origin != domain.OriginExchange {
		t.Errorf("move = %+v", moved)
	}
	if deposit.ValueUSD.Valid || deposit.Fee.Valid || deposit.From != nil {
		t.Errorf("a coin with no price and an unstated fee are not zero: %+v", deposit)
	}
	if all.More || all.From == "" || all.To != time.Now().UTC().Format(time.DateOnly) {
		t.Errorf("list = %+v", all)
	}

	// What was not read is said, by account: all of okx's, none of bybit's.
	for _, g := range all.Gaps {
		if g.AccountID != w.okx {
			t.Errorf("gap = %+v", g)
		}
	}
	var sources []domain.ActivityKind
	reasons := map[string]bool{}
	for _, g := range all.Gaps {
		sources, reasons[g.Reason] = append(sources, g.Sources...), true
	}
	if len(sources) != 5 || !reasons["the key may not read this"] {
		t.Errorf("gaps = %+v", all.Gaps)
	}

	for query, want := range map[string]string{
		"account=" + w.okx:   "account USDT 100",
		"account=" + w.bybit: "trading USDT 4, account USDT 100, deposit BTC 0.5",
		"kind=deposit":       "deposit BTC 0.5",
		"kind=account":       "account USDT 100",
		"kind=trading":       "trading USDT 4",
		"coin=btc":           "deposit BTC 0.5",
		"from=" + w.day.Format("2006-01-02") + "&to=" + w.day.Format("2006-01-02"): "trading USDT 4, account USDT 100, deposit BTC 0.5",
		"to=" + w.day.AddDate(0, 0, -1).Format("2006-01-02"):                       "",
	} {
		if got := rowNames(w.list(query)); got != want {
			t.Errorf("%s = %q, want %q", query, got, want)
		}
	}
	if one := w.list("limit=1"); len(one.Rows) != 1 || !one.More {
		t.Errorf("one = %+v", one)
	}
	if got := w.list("kind=withdrawal").Gaps; len(got) != 1 || !slices.Equal(got[0].Sources, []domain.ActivityKind{domain.ActivityWithdrawal}) {
		t.Errorf("gaps of withdrawals = %+v", got)
	}

	w.refused(404, "not_found", "GET", "/v1/wallets/activity?account="+w.stranger, "")
	for _, q := range []string{"kind=x", "limit=0", "limit=1001", "from=x", "to=x", "from=2026-12-02&to=2026-12-01", "from=2024-01-01&to=2026-01-01"} {
		w.refused(400, "invalid_query", "GET", "/v1/wallets/activity?"+q, "")
	}
}

// A key whose account is not known has its trading listed, and its moves are said
// to be unread.
func TestActivityOfAKeyWithNoAccount(t *testing.T) {
	w := newActivityWorld(t)
	w.users.credsByUser["test-user-id"] = []domain.ExchangeCredential{{ID: "cred-bybit", UserID: "test-user-id", ExchangeID: "whitebit", Title: "W"}}
	all := w.list("kind=trading")
	if len(all.Rows) != 1 || all.Rows[0].Trading.CredentialID != "cred-bybit" || all.Rows[0].Trading.AccountID != "" {
		t.Fatalf("rows = %+v", all.Rows)
	}
	all = w.list("")
	i := slices.IndexFunc(all.Gaps, func(g domain.ActivityGap) bool { return g.CredentialID == "cred-bybit" })
	if i < 0 || all.Gaps[i].Reason != "Gembo does not read the moves of this venue" || len(all.Gaps[i].Sources) != 4 {
		t.Errorf("gaps = %+v", all.Gaps)
	}
}

func TestAMovesPurpose(t *testing.T) {
	w := newActivityWorld(t)
	path := func(id string) string { return "/v1/wallets/activity/" + id + "/purpose" }

	// Named by either side, it is kept on both.
	row := read[domain.Activity](w.accountsWorld, 200, "PUT", path(w.arrived), `{"purpose":"  margin for the hedge "}`)
	if row.ID != w.sent || row.Purpose != "margin for the hedge" || len(row.Movements) != 2 || row.Movements[1].Purpose != row.Purpose {
		t.Errorf("row = %+v", row)
	}
	moved := w.list("kind=account").Rows[0]
	if moved.Purpose != "margin for the hedge" || moved.Movements[0].Purpose != moved.Purpose || moved.Movements[1].Purpose != moved.Purpose {
		t.Errorf("listed = %+v", moved)
	}
	if got := read[domain.Activity](w.accountsWorld, 200, "PUT", path(w.sent), `{"purpose":""}`); got.Purpose != "" || w.list("kind=account").Rows[0].Purpose != "" {
		t.Errorf("cleared = %+v", got)
	}

	for _, id := range []string{w.theirs, "nothing"} {
		w.refused(404, "not_found", "PUT", path(id), `{"purpose":"x"}`)
	}
	if theirs, _ := w.stored.GetMovement(context.Background(), "other", w.theirs); theirs.Purpose != "" {
		t.Errorf("another user's move was written: %+v", theirs)
	}
	for _, body := range []string{"", "{}", "x", `{"purpose":1}`} {
		w.refused(400, "invalid_body", "PUT", path(w.sent), body)
	}
	for _, body := range []string{`{"purpose":"two\nlines"}`, `{"purpose":"` + strings.Repeat("a", maxPurpose+1) + `"}`} {
		w.refused(400, "invalid_purpose", "PUT", path(w.sent), body)
	}
	read[domain.Activity](w.accountsWorld, 200, "PUT", path(w.sent), `{"purpose":"`+strings.Repeat("é", maxPurpose)+`"}`)
}
