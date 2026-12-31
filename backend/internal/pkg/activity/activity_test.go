package activity

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var at = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func fees(s string) decimal.NullDecimal { return decimal.NewNullDecimal(dec(s)) }

const txHash = "0x8f2c4a1b9d3e5f7a0c2e4b6d8f1a3c5e7b9d0f2a4c6e8b1d3f5a7c9e0b2d4f6a"

// withdrawal of 100 USDT from bybit with a fee of 1, and deposit of it at okx.
func withdrawal(id string, edit ...func(*domain.Movement)) domain.Movement {
	m := domain.Movement{
		ID: id, AccountID: "bybit-1", ExchangeID: "bybit", Kind: domain.MovementWithdrawal, VenueID: "v-" + id, Coin: "USDT",
		Amount: dec("100"), Fee: fees("1"), FeeCoin: "USDT", FromWallet: domain.WalletFunding, Chain: "APTOS", Address: "0xAbc",
		TxID: txHash, Status: domain.MovementDone, At: at,
	}
	for _, e := range edit {
		e(&m)
	}
	return m
}

func deposit(id string, edit ...func(*domain.Movement)) domain.Movement {
	m := domain.Movement{
		ID: id, AccountID: "okx-1", ExchangeID: "okx", Kind: domain.MovementDeposit, VenueID: "v-" + id, Coin: "USDT",
		Amount: dec("100"), ToWallet: domain.WalletFunding, Chain: "USDT-Aptos", Address: "0xabc",
		TxID: strings.ToUpper(txHash[2:]), Status: domain.MovementDone, At: at.Add(3 * time.Minute),
	}
	for _, e := range edit {
		e(&m)
	}
	return m
}

func noTx(m *domain.Movement) { m.TxID = "" }

// shape says each row as "kind id[+id][?id,id]", sorted.
func shape(rows []domain.Activity) []string {
	var out []string
	for _, r := range rows {
		s := string(r.Kind) + " " + r.ID
		if len(r.Movements) == 2 {
			s += "+" + r.Movements[1].ID
		}
		if len(r.PossibleMatches) > 0 {
			s += " ?" + strings.Join(r.PossibleMatches, ",")
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func TestMovesJoinTheTwoSidesOfATransfer(t *testing.T) {
	account := func(id, accountID string, sent bool, edit ...func(*domain.Movement)) domain.Movement {
		m := domain.Movement{
			ID: id, AccountID: accountID, ExchangeID: "bybit", Kind: domain.MovementAccount, VenueID: "transfer-1", Coin: "USDT",
			Amount: dec("50"), Fee: fees("0"), Status: domain.MovementDone, At: at,
		}
		if sent {
			m.FromWallet = domain.WalletTrading
		} else {
			m.ToWallet = domain.WalletTrading
		}
		for _, e := range edit {
			e(&m)
		}
		return m
	}
	okx := func(billID string, after time.Duration) func(*domain.Movement) {
		return func(m *domain.Movement) { m.ExchangeID, m.VenueID, m.At = "okx", billID, at.Add(after) }
	}
	for _, c := range []struct {
		name string
		in   []domain.Movement
		want []string
	}{
		{"one transaction", []domain.Movement{withdrawal("w"), deposit("d")}, []string{"account w+d"}},
		{"another transaction", []domain.Movement{withdrawal("w"), deposit("d", func(m *domain.Movement) { m.TxID = "0x" + strings.Repeat("1", 64) })},
			[]string{"deposit d", "withdrawal w"}},
		{"a transaction that sends to another address too", []domain.Movement{withdrawal("w"), deposit("d", func(m *domain.Movement) { m.Address = "0xdef" })},
			[]string{"deposit d", "withdrawal w"}},
		{"more arrived than was sent", []domain.Movement{withdrawal("w"), deposit("d", func(m *domain.Movement) { m.Amount = dec("101") })},
			[]string{"deposit d", "withdrawal w"}},
		{"another coin", []domain.Movement{withdrawal("w"), deposit("d", func(m *domain.Movement) { m.Coin = "USDC" })},
			[]string{"deposit d", "withdrawal w"}},
		{"a failed withdrawal", []domain.Movement{withdrawal("w", func(m *domain.Movement) { m.Status = domain.MovementFailed }), deposit("d")},
			[]string{"deposit d", "withdrawal w"}},
		{"two withdrawals fit one deposit", []domain.Movement{withdrawal("w1"), withdrawal("w2"), deposit("d")},
			[]string{"deposit d ?w1,w2", "withdrawal w1 ?d", "withdrawal w2 ?d"}},
		{"two deposits fit one withdrawal", []domain.Movement{withdrawal("w"), deposit("d1"), deposit("d2")},
			[]string{"deposit d1 ?w", "deposit d2 ?w", "withdrawal w ?d1,d2"}},

		{"no transaction, the same address", []domain.Movement{withdrawal("w", noTx), deposit("d")}, []string{"account w+d"}},
		{"no transaction, the amount less the fee", []domain.Movement{withdrawal("w", noTx), deposit("d", func(m *domain.Movement) { m.Amount = dec("99") })},
			[]string{"account w+d"}},
		{"no transaction, another amount", []domain.Movement{withdrawal("w", noTx), deposit("d", func(m *domain.Movement) { m.Amount = dec("98") })},
			[]string{"deposit d", "withdrawal w"}},
		{"no transaction and no address", []domain.Movement{
			withdrawal("w", noTx, func(m *domain.Movement) { m.Address = "" }), deposit("d", func(m *domain.Movement) { m.Address = "" })},
			[]string{"deposit d", "withdrawal w"}},
		{"no transaction, another tag", []domain.Movement{withdrawal("w", noTx, func(m *domain.Movement) { m.Tag = "7" }), deposit("d")},
			[]string{"deposit d", "withdrawal w"}},
		{"no transaction, another network", []domain.Movement{withdrawal("w", noTx), deposit("d", func(m *domain.Movement) { m.Chain = "USDT-TRC20" })},
			[]string{"deposit d", "withdrawal w"}},
		{"no transaction, a day later", []domain.Movement{withdrawal("w", noTx), deposit("d", func(m *domain.Movement) { m.At = at.Add(25 * time.Hour) })},
			[]string{"deposit d", "withdrawal w"}},
		{"no transaction, before it was sent", []domain.Movement{withdrawal("w", noTx), deposit("d", func(m *domain.Movement) { m.At = at.Add(-time.Hour) })},
			[]string{"deposit d", "withdrawal w"}},
		// The deposit the transaction names is not the other withdrawal's too.
		{"a transaction outweighs an address", []domain.Movement{withdrawal("w1"), withdrawal("w2", noTx), deposit("d")},
			[]string{"account w1+d", "withdrawal w2"}},

		{"between accounts, by the venue's id", []domain.Movement{account("out", "main", true), account("in", "sub", false)}, []string{"account out+in"}},
		{"between accounts, one side known", []domain.Movement{account("out", "main", true)}, []string{"account out"}},
		{"between accounts, two ids", []domain.Movement{account("out", "main", true),
			account("in", "sub", false, func(m *domain.Movement) { m.VenueID = "transfer-2" })}, []string{"account in", "account out"}},
		{"okx numbers each side", []domain.Movement{account("out", "main", true, okx("1", 0)), account("in", "sub", false, okx("2", time.Second))},
			[]string{"account out+in"}},
		{"okx, a while apart", []domain.Movement{account("out", "main", true, okx("1", 0)), account("in", "sub", false, okx("2", time.Hour))},
			[]string{"account in", "account out"}},
		{"okx, two alike", []domain.Movement{account("out", "main", true, okx("1", 0)),
			account("in1", "sub", false, okx("2", 0)), account("in2", "other", false, okx("3", 0))},
			[]string{"account in1 ?out", "account in2 ?out", "account out ?in1,in2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := shape(Moves(c.in)); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestAJoinedRowSaysWhereWhatItCostAndWhatItWasFor(t *testing.T) {
	w := withdrawal("w", func(m *domain.Movement) { m.Purpose = "margin" })
	d := deposit("d", func(m *domain.Movement) {
		m.Status, m.Fee, m.FeeCoin, m.Amount = domain.MovementPending, fees("0.5"), "USDT", dec("99")
	})
	rows := Moves([]domain.Movement{d, w})
	if len(rows) != 1 {
		t.Fatalf("rows: %+v", rows)
	}
	r := rows[0]
	if r.From == nil || *r.From != (domain.ActivityEnd{AccountID: "bybit-1", ExchangeID: "bybit", Wallet: "funding"}) ||
		r.To == nil || *r.To != (domain.ActivityEnd{AccountID: "okx-1", ExchangeID: "okx", Wallet: "funding"}) {
		t.Errorf("ends: %+v -> %+v", r.From, r.To)
	}
	if r.Kind != domain.ActivityAccount || r.Status != domain.MovementPending || r.Origin != domain.OriginExchange || r.Purpose != "margin" || !r.At.Equal(at) {
		t.Errorf("row: %+v", r)
	}
	if !r.Amount.Equal(dec("100")) || !r.ValueUSD.Valid || !r.ValueUSD.Decimal.Equal(dec("100")) || !r.Fee.Valid || !r.Fee.Decimal.Equal(dec("1.5")) {
		t.Errorf("figures: amount %s value %v fee %v", r.Amount, r.ValueUSD, r.Fee)
	}
}

func TestWhatIsNotKnownIsNotZero(t *testing.T) {
	btc := withdrawal("w", noTx, func(m *domain.Movement) { m.Coin, m.FeeCoin, m.Fee = "BTC", "", decimal.NullDecimal{} })
	other := deposit("d", noTx, func(m *domain.Movement) { m.Coin, m.Address = "BTC", "" })
	for _, r := range Moves([]domain.Movement{btc, other}) {
		if r.ValueUSD.Valid || r.Fee.Valid {
			t.Errorf("%s: value %v, fee %v", r.ID, r.ValueUSD, r.Fee)
		}
	}
	// A fee in another coin than the sender's cannot be added to it.
	w := withdrawal("w")
	d := deposit("d", func(m *domain.Movement) { m.Fee, m.FeeCoin, m.Amount = fees("0.1"), "APT", dec("99") })
	if r := Moves([]domain.Movement{w, d})[0]; r.Fee.Valid {
		t.Errorf("fee %v %s", r.Fee, r.FeeCoin)
	}
}

func row(cred, key, kind, symbol, currency string, when time.Time, change, pnl, funding, fee string) domain.LedgerEntry {
	return domain.LedgerEntry{
		CredentialID: cred, ExchangeID: "bybit", Key: key, Type: kind, Symbol: symbol, Currency: currency, At: when,
		Change: dec(change), PricePnL: dec(pnl), Funding: dec(funding), Fee: dec(fee),
	}
}

func TestTradingIsADayOfALedger(t *testing.T) {
	day := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	books := Books{
		AccountOf: map[string]string{"key-a": "bybit-1", "key-b": "bybit-1"},
		Entries: []domain.LedgerEntry{
			row("key-a", "1", "TRADE", "BTC/USDT:USDT", "USDT", day.Add(time.Hour), "-0.5", "0", "0", "-0.5"),
			row("key-a", "2", "SETTLEMENT", "BTC/USDT:USDT", "USDT", day.Add(9*time.Hour), "2", "0", "2", "0"),
			row("key-a", "3", "TRADE", "BTC/USDT:USDT", "USDT", day.Add(10*time.Hour), "9.5", "10", "0", "-0.5"),
			// A second key of the account reads the same rows.
			row("key-b", "1", "TRADE", "BTC/USDT:USDT", "USDT", day.Add(time.Hour), "-0.5", "0", "0", "-0.5"),
			// A listed move is its own row, not trading's.
			row("key-a", "4", "TRANSFER_IN", "", "USDT", day.Add(11*time.Hour), "500", "0", "0", "0"),
			// One that no listed move explains is said, apart from the result.
			row("key-a", "5", "TRANSFER_IN", "", "USDT", day.Add(12*time.Hour), "7", "0", "0", "0"),
			// Another coin, another row; no price is known for it.
			row("key-a", "6", "TRADE", "BTC/USDT:USDT", "BNB", day.Add(time.Hour), "-0.01", "0", "0", "-0.01"),
			// A key whose account is not known keeps its own rows.
			row("key-c", "1", "funding", "BTC/USDT:USDT", "USDT", day.Add(25*time.Hour), "-3", "0", "-3", "0"),
		},
		Movements: []domain.Movement{{
			ID: "m", AccountID: "bybit-1", ExchangeID: "bybit", Kind: domain.MovementWallet, Coin: "USDT", Amount: dec("500"),
			FromWallet: domain.WalletFunding, ToWallet: domain.WalletTrading, Status: domain.MovementDone, At: day.Add(11 * time.Hour),
		}},
		Coverage: []domain.LedgerCoverage{{CredentialID: "key-a", From: day.Add(-time.Hour), To: day.Add(47 * time.Hour)}},
	}
	rows := Select(Trading(books, day.Add(30*time.Hour)), Query{})
	if len(rows) != 3 {
		t.Fatalf("rows: %+v", rows)
	}
	later, bnb, usdt := rows[0], rows[1], rows[2]
	if bnb.Coin != "BNB" {
		bnb, usdt = usdt, bnb
	}
	tr := usdt.Trading
	if usdt.Kind != domain.ActivityTrading || usdt.ID != "" || tr.AccountID != "bybit-1" || tr.Day != "2026-12-19" || !tr.Whole ||
		!usdt.At.Equal(day.Add(12*time.Hour)) || usdt.Status != domain.MovementDone || usdt.Origin != "" {
		t.Errorf("usdt row: %+v %+v", usdt, tr)
	}
	if !usdt.Amount.Equal(dec("11")) || !tr.PricePnL.Equal(dec("10")) || !tr.Funding.Equal(dec("2")) || !tr.Fee.Equal(dec("-1")) || !tr.Other.Equal(dec("7")) ||
		!usdt.ValueUSD.Decimal.Equal(dec("11")) {
		t.Errorf("usdt figures: amount %s %+v", usdt.Amount, tr)
	}
	if bnb.ValueUSD.Valid || !bnb.Amount.Equal(dec("-0.01")) {
		t.Errorf("bnb row: %+v", bnb)
	}
	if l := later.Trading; l.AccountID != "" || l.CredentialID != "key-c" || l.Day != "2026-12-20" || l.Whole || !later.Amount.Equal(dec("-3")) {
		t.Errorf("row of an unknown account: %+v %+v", later, l)
	}
}

func TestADayIsWholeOnlyWhenOverAndRead(t *testing.T) {
	day := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	entry := row("k", "1", "funding", "BTC/USDT:USDT", "USDT", day.Add(time.Hour), "1", "0", "1", "0")
	for name, c := range map[string]struct {
		from, to, now time.Time
		whole         bool
	}{
		"over and read":    {day, day.Add(24 * time.Hour), day.Add(25 * time.Hour), true},
		"still running":    {day, day.Add(20 * time.Hour), day.Add(20 * time.Hour), false},
		"read from midday": {day.Add(12 * time.Hour), day.Add(48 * time.Hour), day.Add(48 * time.Hour), false},
		"read to midday":   {day.Add(-time.Hour), day.Add(12 * time.Hour), day.Add(48 * time.Hour), false},
	} {
		rows := Trading(Books{Entries: []domain.LedgerEntry{entry}, Coverage: []domain.LedgerCoverage{{CredentialID: "k", From: c.from, To: c.to}}}, c.now)
		if len(rows) != 1 || rows[0].Trading.Whole != c.whole {
			t.Errorf("%s: %+v", name, rows)
		}
	}
}

func TestGapsNameWhatWasNotRead(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := from.AddDate(0, 0, 10)
	day := func(n int) time.Time { return from.AddDate(0, 0, n) }
	gaps := Gaps([]Source{
		{AccountID: "a", ExchangeID: "bybit", Kind: domain.ActivityDeposit, Spans: []Span{{day(2), day(4)}, {day(5), now.Add(-time.Minute)}}},
		{AccountID: "a", ExchangeID: "bybit", Kind: domain.ActivityWithdrawal, Spans: []Span{{day(5), now}, {day(2), day(4)}}},
		{AccountID: "a", ExchangeID: "bybit", Kind: domain.ActivityWallet, Spans: []Span{{day(-5), day(8)}}, LastProblem: "the key may not read this"},
		{AccountID: "b", ExchangeID: "okx", Kind: domain.ActivityTrading, Reason: "no trading key of it is stored"},
	}, from, now.AddDate(0, 0, 1), now)
	var got []string
	for _, g := range gaps {
		var kinds []string
		for _, k := range g.Sources {
			kinds = append(kinds, string(k))
		}
		got = append(got, g.AccountID+" "+strings.Join(kinds, ",")+" "+g.From.Format("02T15:04")+" "+g.To.Format("02T15:04")+" "+g.Reason)
	}
	want := []string{
		"a deposit,withdrawal 01T00:00 03T00:00 ",
		"a deposit,withdrawal 05T00:00 06T00:00 ",
		"a wallet 09T00:00 11T00:00 the key may not read this",
		"b trading 01T00:00 11T00:00 no trading key of it is stored",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
	// A period that is over has no present to lag behind.
	past := Gaps([]Source{{AccountID: "a", Kind: domain.ActivityDeposit, Spans: []Span{{from, day(1).Add(-5 * time.Minute)}}, LastProblem: "x"}}, from, day(1), now)
	if len(past) != 1 || past[0].Reason != "" {
		t.Errorf("past: %+v", past)
	}
}

func TestSelectFindsARowByEitherOfItsAccounts(t *testing.T) {
	rows := Moves([]domain.Movement{
		withdrawal("w"), deposit("d"),
		deposit("old", func(m *domain.Movement) { m.TxID, m.At, m.Coin = "", at.Add(-48*time.Hour), "USDC" }),
	})
	rows = append(rows, domain.Activity{Kind: domain.ActivityTrading, Coin: "USDT", At: at.Add(time.Hour), Trading: &domain.TradingDay{AccountID: "okx-1"}})
	ids := func(q Query) string {
		var out []string
		for _, r := range Select(rows, q) {
			out = append(out, string(r.Kind)+":"+r.ID)
		}
		return strings.Join(out, " ")
	}
	for name, c := range map[string]struct {
		q    Query
		want string
	}{
		"all, newest first": {Query{}, "trading: account:w deposit:old"},
		"the sender":        {Query{AccountID: "bybit-1"}, "account:w"},
		"the receiver":      {Query{AccountID: "okx-1"}, "trading: account:w deposit:old"},
		"a coin":            {Query{Coin: "USDC"}, "deposit:old"},
		"a kind":            {Query{Kind: domain.ActivityAccount}, "account:w"},
		"a period":          {Query{From: at.Add(-time.Hour), To: at.Add(time.Minute)}, "account:w"},
	} {
		if got := ids(c.q); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}
