package reconcile_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/reconcile"
)

var (
	dec  = decimal.RequireFromString
	t0   = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	now  = t0.Add(24 * time.Hour)
	zero = decimal.Zero
)

const (
	symbol    = "BTC/USDT:USDT"
	longCred  = "cred-long"
	shortCred = "cred-short"
)

// position is a closed position: long on bybit, short on okx, each leg opened at
// t0 and closed an hour later. The long leg earned 3 on price, the short leg lost
// 2.5, and each paid 0.2 in fees; the long leg paid 0.0123 in funding.
func position(id string) reconcile.Input {
	closed := t0.Add(time.Hour)
	p := &domain.Position{
		ID: id, UserID: "u", Symbol: symbol, Status: domain.PositionStatusClosed, ClosedAt: &closed,
		LongExchangeID: "bybit", LongCredentialID: longCred,
		ShortExchangeID: "okx", ShortCredentialID: shortCred,
	}
	fill := func(leg, venue, trade, order, action string, at time.Time) domain.Fill {
		return domain.Fill{
			PositionID: id, ExchangeID: venue, ExchangeOrderID: order, TradeID: trade, Symbol: symbol,
			Leg: leg, Action: action, FeeCost: dec("0.1"), FeeCurrency: "USDT", FilledAt: at,
		}
	}
	fills := []domain.Fill{
		fill("long", "bybit", id+"-l1", id+"-lo1", "open", t0),
		fill("long", "bybit", id+"-l2", id+"-lo2", "close", closed),
		fill("short", "okx", id+"-s1", id+"-so1", "open", t0),
		fill("short", "okx", id+"-s2", id+"-so2", "close", closed),
	}
	orders := []domain.ExchangeOrder{
		{PositionID: id, ExchangeID: "bybit", ExchangeOrderID: id + "-lo1", Leg: "long", Action: "open", CreatedAt: t0},
		{PositionID: id, ExchangeID: "bybit", ExchangeOrderID: id + "-lo2", Leg: "long", Action: "close", CreatedAt: closed},
		{PositionID: id, ExchangeID: "okx", ExchangeOrderID: id + "-so1", Leg: "short", Action: "open", CreatedAt: t0},
		{PositionID: id, ExchangeID: "okx", ExchangeOrderID: id + "-so2", Leg: "short", Action: "close", CreatedAt: closed},
	}
	return reconcile.Input{
		Position: p, Orders: orders, Fills: fills,
		PnL: domain.PositionPnL{
			PositionID: id, Currency: "USDT", Complete: true,
			Long: domain.LegPnL{Leg: "long", ExchangeID: "bybit",
				PricePnL: dec("3"), Funding: dec("-0.0123"), Fees: dec("0.2")},
			Short: domain.LegPnL{Leg: "short", ExchangeID: "okx",
				PricePnL: dec("-2.5"), Funding: zero, Fees: dec("0.2")},
		},
	}
}

// row is one ledger row, signed as it moves the balance.
func row(cred, venue, key string, at time.Time, f func(*domain.LedgerEntry)) domain.LedgerEntry {
	e := domain.LedgerEntry{
		UserID: "u", CredentialID: cred, ExchangeID: venue, Key: key, Type: "TRADE",
		Symbol: symbol, Currency: "USDT", At: at,
	}
	f(&e)
	return e
}

// agreeing is the ledger of position(id) as the venues would state it.
func agreeing(id string) []domain.LedgerEntry {
	closed := t0.Add(time.Hour)
	return []domain.LedgerEntry{
		row(longCred, "bybit", id+"-b1", t0, func(e *domain.LedgerEntry) {
			e.TradeID, e.Fee, e.Change = id+"-l1", dec("-0.1"), dec("-0.1")
		}),
		row(longCred, "bybit", id+"-b2", closed, func(e *domain.LedgerEntry) {
			e.TradeID, e.PricePnL, e.Fee, e.Change = id+"-l2", dec("3"), dec("-0.1"), dec("2.9")
		}),
		row(longCred, "bybit", id+"-bf", t0.Add(30*time.Minute), func(e *domain.LedgerEntry) {
			e.Type, e.Funding, e.Change = "SETTLEMENT", dec("-0.0123"), dec("-0.0123")
		}),
		row(shortCred, "okx", id+"-o1", t0, func(e *domain.LedgerEntry) {
			e.OrderID, e.Fee, e.Change = id+"-so1", dec("-0.1"), dec("-0.1")
		}),
		row(shortCred, "okx", id+"-o2", closed, func(e *domain.LedgerEntry) {
			e.OrderID, e.PricePnL, e.Fee, e.Change = id+"-so2", dec("-2.5"), dec("-0.1"), dec("-2.6")
		}),
	}
}

func coverage(from, to time.Time) []domain.LedgerCoverage {
	return []domain.LedgerCoverage{
		{CredentialID: longCred, ExchangeID: "bybit", From: from, To: to},
		{CredentialID: shortCred, ExchangeID: "okx", From: from, To: to},
	}
}

func fullCoverage() []domain.LedgerCoverage {
	return coverage(t0.Add(-24*time.Hour), now)
}

func compare(in reconcile.Input, rows []domain.LedgerEntry, cov []domain.LedgerCoverage) domain.PositionReconciliation {
	m := reconcile.Match([]reconcile.Input{in}, rows, now)
	return reconcile.Position(in, m.ByPosition[in.Position.ID], cov, m.Shared[in.Position.ID], now)
}

func part(t *testing.T, r domain.PositionReconciliation, leg, name string) domain.ReconcilePart {
	t.Helper()
	for _, l := range r.Legs {
		if l.Leg != leg {
			continue
		}
		for _, p := range l.Parts {
			if p.Part == name {
				return p
			}
		}
	}
	t.Fatalf("no %s part on the %s leg in %+v", name, leg, r.Legs)
	return domain.ReconcilePart{}
}

func hasIssue(r domain.PositionReconciliation, substr string) bool {
	return slices.ContainsFunc(r.Issues, func(s string) bool { return strings.Contains(s, substr) })
}

func TestTolerance(t *testing.T) {
	cases := []struct{ a, b, want string }{
		{"0", "0", "0.001"},
		{"0.5", "0.9", "0.001"},        // the floor
		{"100", "99.99", "0.1"},        // a tenth of a percent of the larger
		{"-100", "-99", "0.1"},         // by size, not sign
		{"0.0005", "-0.0001", "0.001"}, // below the floor
		{"2000", "1999.5", "2"},
		{"0.1", "0.2", "0.001"}, // small amounts keep the floor
		{"1000000", "999999", "1000"},
	}
	for _, c := range cases {
		got := reconcile.Tolerance(dec(c.a), dec(c.b))
		if !got.Equal(dec(c.want)) {
			t.Errorf("Tolerance(%s, %s) = %s, want %s", c.a, c.b, got, c.want)
		}
	}
}

func TestPositionMatchesALedgerThatAgrees(t *testing.T) {
	in := position("p1")
	r := compare(in, agreeing("p1"), fullCoverage())

	if r.Status != domain.ReconcileMatches || len(r.Issues) != 0 {
		t.Fatalf("status = %s, issues = %v; want matches", r.Status, r.Issues)
	}
	if len(r.Entries) != 5 {
		t.Errorf("entries = %d, want all 5", len(r.Entries))
	}
	by := map[string]int{}
	for _, e := range r.Entries {
		by[e.MatchedBy]++
	}
	if by["trade"] != 2 || by["order"] != 2 || by["funding"] != 1 {
		t.Errorf("matched by %v, want 2 by trade, 2 by order, 1 funding", by)
	}
	if p := part(t, r, "long", "price_pnl"); !p.Gembo.Equal(dec("3")) || !p.Ledger.Equal(dec("3")) || !p.Within {
		t.Errorf("long price = %+v", p)
	}
	if p := part(t, r, "long", "funding"); !p.Ledger.Equal(dec("-0.0123")) || !p.Within {
		t.Errorf("long funding = %+v", p)
	}
	if p := part(t, r, "long", "fees"); !p.Gembo.Equal(dec("-0.2")) || !p.Ledger.Equal(dec("-0.2")) {
		t.Errorf("long fees = %+v: Gembo and the ledger both state a fee paid as negative", p)
	}
	if !r.Net.Gembo.Equal(dec("0.0877")) || !r.Net.Ledger.Equal(dec("0.0877")) || !r.Net.Within {
		t.Errorf("net = %+v, want 3 - 0.0123 - 0.2 - 2.5 - 0.2 = 0.0877", r.Net)
	}
}

func TestPositionDiffersWhenALegDisagrees(t *testing.T) {
	in := position("p1")
	rows := agreeing("p1")
	// The venue charged twice the fee on the short leg's close.
	for i := range rows {
		if rows[i].Key == "p1-o2" {
			rows[i].Fee, rows[i].Change = dec("-0.2"), dec("-2.7")
		}
	}
	r := compare(in, rows, fullCoverage())

	if r.Status != domain.ReconcileDiffers {
		t.Fatalf("status = %s (issues %v), want differs", r.Status, r.Issues)
	}
	p := part(t, r, "short", "fees")
	if p.Within || !p.Difference.Equal(dec("0.1")) {
		t.Errorf("short fees = %+v, want a difference of 0.1 outside the tolerance", p)
	}
	if !part(t, r, "long", "fees").Within || !part(t, r, "short", "price_pnl").Within {
		t.Errorf("parts that agree were marked as differing")
	}
	if r.Net.Within || !r.Net.Difference.Equal(dec("0.1")) {
		t.Errorf("net = %+v, want it off by 0.1", r.Net)
	}
}

func TestADifferenceWithinTheToleranceMatches(t *testing.T) {
	in := position("p1")
	rows := agreeing("p1")
	for i := range rows {
		if rows[i].Key == "p1-b2" {
			rows[i].PricePnL = dec("3.0004") // under the 0.003 a tenth of a percent allows
			rows[i].Change = dec("2.9004")
		}
	}
	if r := compare(in, rows, fullCoverage()); r.Status != domain.ReconcileMatches {
		t.Errorf("status = %s (%v), want matches", r.Status, r.Issues)
	}
}

func TestAnEntryThatBelongsToNoPosition(t *testing.T) {
	in := position("p1")
	rows := agreeing("p1")
	transfer := domain.LedgerEntry{
		UserID: "u", CredentialID: longCred, ExchangeID: "bybit", Key: "t1", Type: "TRANSFER_IN",
		Currency: "USDT", Change: dec("100"), At: t0.Add(10 * time.Minute),
	}
	spot := row(longCred, "bybit", "spot1", t0, func(e *domain.LedgerEntry) {
		e.OrderID, e.TradeID, e.Fee, e.Change = "spot-order", "spot-exec", dec("-0.01"), dec("-0.01")
	})
	spot.Symbol = "BTC/USDT"
	otherAccount := row("cred-elsewhere", "bybit", "x1", t0, func(e *domain.LedgerEntry) {
		e.TradeID, e.Fee, e.Change = "p1-l1", dec("-5"), dec("-5") // the same trade ID on another account
	})
	later := row(longCred, "bybit", "late", t0.Add(3*time.Hour), func(e *domain.LedgerEntry) {
		e.Type, e.Funding, e.Change = "SETTLEMENT", dec("-0.5"), dec("-0.5") // after the position closed
	})
	rows = append(rows, transfer, spot, otherAccount, later)

	m := reconcile.Match([]reconcile.Input{in}, rows, now)
	if got := len(m.ByPosition["p1"]); got != 5 {
		t.Errorf("matched %d rows to the position, want its 5", got)
	}
	var unowned []string
	for _, e := range m.Unowned {
		unowned = append(unowned, e.Key)
	}
	slices.Sort(unowned)
	if want := []string{"late", "spot1", "t1", "x1"}; !slices.Equal(unowned, want) {
		t.Errorf("unowned = %v, want %v: a transfer, a spot trade, a trade ID of another account, funding after the close", unowned, want)
	}

	// The comparison of the position is not touched by rows that are not its own.
	r := reconcile.Position(in, m.ByPosition["p1"], fullCoverage(), m.Shared["p1"], now)
	if r.Status != domain.ReconcileMatches {
		t.Errorf("status = %s (%v), want matches", r.Status, r.Issues)
	}
}

func TestAFundingRowTwoPositionsCouldOwnBelongsToNeither(t *testing.T) {
	a, b := position("pa"), position("pb")
	rows := append(agreeing("pa"), agreeing("pb")...)
	// agreeing() gives each its own funding row at the same time on the same account
	// and symbol: with both positions holding the contract, neither can be shown to own it.
	m := reconcile.Match([]reconcile.Input{a, b}, rows, now)
	if len(m.Unowned) != 2 {
		t.Fatalf("unowned = %d, want the two funding rows", len(m.Unowned))
	}
	for _, e := range m.Unowned {
		if e.Funding.IsZero() {
			t.Errorf("a row that is not funding is unowned: %+v", e)
		}
	}
	if m.Shared["pa"] != 2 || m.Shared["pb"] != 2 {
		t.Errorf("shared = %v, want 2 for each position", m.Shared)
	}
	r := reconcile.Position(a, m.ByPosition["pa"], fullCoverage(), m.Shared["pa"], now)
	if r.Status != domain.ReconcileIncomplete || !hasIssue(r, "could belong to another position") {
		t.Errorf("status = %s, issues = %v: want incomplete, saying why", r.Status, r.Issues)
	}
}

func TestMatchingByTradeBeforeOrder(t *testing.T) {
	a, b := position("pa"), position("pb")
	// A row names a trade of pa and an order of pb: the trade wins.
	e := row(longCred, "bybit", "k", t0, func(e *domain.LedgerEntry) {
		e.TradeID, e.OrderID, e.Fee, e.Change = "pa-l1", "pb-lo1", dec("-0.1"), dec("-0.1")
	})
	m := reconcile.Match([]reconcile.Input{a, b}, []domain.LedgerEntry{e}, now)
	if len(m.ByPosition["pa"]) != 1 || len(m.ByPosition["pb"]) != 0 || m.ByPosition["pa"][0].MatchedBy != "trade" {
		t.Errorf("by position = %+v", m.ByPosition)
	}
	if got := m.ByPosition["pa"][0].Leg; got != "long" {
		t.Errorf("leg = %q, want long", got)
	}
}

func TestAnOpenPositionIsNotJudged(t *testing.T) {
	in := position("p1")
	in.Position.Status, in.Position.ClosedAt = domain.PositionStatusOpen, nil
	r := compare(in, agreeing("p1"), fullCoverage())
	if r.Status != domain.ReconcileIncomplete || !hasIssue(r, "waits until it is closed") {
		t.Errorf("status = %s, issues = %v", r.Status, r.Issues)
	}
	// The sums are still there to read.
	if !part(t, r, "long", "price_pnl").Ledger.Equal(dec("3")) {
		t.Errorf("the ledger sum is missing from an open position's report")
	}
}

func TestAPositionNothingWasSentFor(t *testing.T) {
	in := position("p1")
	in.Orders, in.Fills = nil, nil
	r := compare(in, nil, nil)
	if r.Status != domain.ReconcileIncomplete || !hasIssue(r, "nothing to compare") {
		t.Errorf("status = %s, issues = %v", r.Status, r.Issues)
	}
	if hasIssue(r, "has not been read") {
		t.Errorf("asked for a ledger of an account the position never used: %v", r.Issues)
	}
}

func TestIncompleteGemboPnLGivesNoVerdict(t *testing.T) {
	in := position("p1")
	in.PnL.Complete, in.PnL.Issues = false, []string{"a fill is missing"}
	r := compare(in, agreeing("p1"), fullCoverage())
	if r.Status != domain.ReconcileIncomplete || !hasIssue(r, "Gembo's own P&L is incomplete") {
		t.Errorf("status = %s, issues = %v", r.Status, r.Issues)
	}
}

func TestAFillWithNoRowInTheLedger(t *testing.T) {
	in := position("p1")
	rows := slices.DeleteFunc(agreeing("p1"), func(e domain.LedgerEntry) bool { return e.Key == "p1-b1" })
	r := compare(in, rows, fullCoverage())
	if r.Status != domain.ReconcileIncomplete || !hasIssue(r, "fill p1-l1") {
		t.Errorf("status = %s, issues = %v, want incomplete naming the fill", r.Status, r.Issues)
	}
	// The fee that has no row shows as a difference too.
	if part(t, r, "long", "fees").Within {
		t.Errorf("a missing fee row is within the tolerance")
	}
}

func TestCoverage(t *testing.T) {
	in := position("p1")
	cases := []struct {
		name string
		cov  []domain.LedgerCoverage
		want string
	}{
		{"not read", nil, "has not been read"},
		{"read from too late", coverage(t0.Add(30*time.Minute), now), "was read from"},
		{"read to too early", coverage(t0.Add(-time.Hour), t0.Add(30*time.Minute)), "was read from"},
		{"one account only", fullCoverage()[:1], "has not been read"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := compare(in, agreeing("p1"), c.cov)
			if r.Status != domain.ReconcileIncomplete || !hasIssue(r, c.want) {
				t.Errorf("status = %s, issues = %v, want incomplete with %q", r.Status, r.Issues, c.want)
			}
		})
	}
}

func TestAFeeInAnotherCurrencyIsComparedInThatCurrency(t *testing.T) {
	in := position("p1")
	in.Position.LongExchangeID = "binance"
	// Binance charged the long leg's opening fee in BNB.
	for i := range in.Fills {
		if in.Fills[i].TradeID == "p1-l1" {
			in.Fills[i].FeeCost, in.Fills[i].FeeCurrency = dec("0.0002"), "BNB"
		}
	}
	in.PnL.Long.Fees = dec("0.1") // what is left in USDT
	rows := agreeing("p1")
	for i := range rows {
		if rows[i].Key == "p1-b1" {
			rows[i].Currency, rows[i].Fee, rows[i].Change = "BNB", dec("-0.0002"), dec("-0.0002")
		}
	}
	r := compare(in, rows, fullCoverage())

	bnb := part(t, r, "long", "fees_BNB")
	if !bnb.Gembo.Equal(dec("-0.0002")) || !bnb.Ledger.Equal(dec("-0.0002")) || !bnb.Within {
		t.Errorf("BNB fees = %+v", bnb)
	}
	if usdt := part(t, r, "long", "fees"); !usdt.Gembo.Equal(dec("-0.1")) || !usdt.Ledger.Equal(dec("-0.1")) || !usdt.Within {
		t.Errorf("USDT fees = %+v, want only the fee charged in USDT", usdt)
	}
	if len(r.Notes) != 1 || !strings.Contains(r.Notes[0], "paid fees in BNB") {
		t.Errorf("notes = %v, want one saying the BNB fees are compared apart and are not in the net", r.Notes)
	}
	if r.Status != domain.ReconcileMatches || len(r.Issues) != 0 {
		t.Errorf("status = %s, issues = %v, want matches: every part agrees, in its own currency", r.Status, r.Issues)
	}

	// A BNB fee the ledger does not state is a difference, not a note.
	for i := range rows {
		if rows[i].Key == "p1-b1" {
			rows[i].Fee, rows[i].Change = dec("-0.0001"), dec("-0.0001")
		}
	}
	if r := compare(in, rows, fullCoverage()); r.Status != domain.ReconcileDiffers {
		t.Errorf("status = %s (%v), want differs for a BNB fee of 0.0002 against 0.0001", r.Status, r.Issues)
	}
}

func TestARowThatIsNeitherPnLNorFundingNorFee(t *testing.T) {
	in := position("p1")
	rows := agreeing("p1")
	for i := range rows {
		if rows[i].Key == "p1-b2" {
			rows[i].Change = dec("3.4") // 0.5 more than price P&L and fee explain
		}
	}
	r := compare(in, rows, fullCoverage())
	if r.Status != domain.ReconcileIncomplete || !hasIssue(r, "neither price P&L, funding nor a fee") {
		t.Errorf("status = %s, issues = %v", r.Status, r.Issues)
	}
}

func TestPositionResultIsDeterministic(t *testing.T) {
	in := position("p1")
	rows := agreeing("p1")
	first := compare(in, rows, fullCoverage())
	slices.Reverse(rows)
	second := compare(in, rows, fullCoverage())
	if first.Status != second.Status || !first.Net.Ledger.Equal(second.Net.Ledger) {
		t.Errorf("the order of rows changed the answer: %+v vs %+v", first.Net, second.Net)
	}
}

// snapshot is an equity snapshot of an account.
func snapshot(cred, venue string, at time.Time, total string, open int) *domain.EquitySnapshot {
	return &domain.EquitySnapshot{
		CredentialID: cred, ExchangeID: venue, TakenAt: at, Currency: "USDT",
		Total: dec(total), OpenPositions: open, Reason: domain.EquityReasonPeriodic,
	}
}

// withEntries gives a position's P&L its dated entries: 2.7877 on the long leg's
// account and -2.7 on the short leg's.
func withEntries(in reconcile.Input) reconcile.Input {
	closed := t0.Add(time.Hour)
	entry := func(at time.Time, leg string, kind domain.PnLKind, amount string) domain.PnLEntry {
		return domain.PnLEntry{At: at, Leg: leg, Kind: kind, Amount: dec(amount)}
	}
	in.PnL.Entries = []domain.PnLEntry{
		entry(t0, "long", domain.PnLKindFee, "-0.1"),
		entry(t0.Add(30*time.Minute), "long", domain.PnLKindFunding, "-0.0123"),
		entry(closed, "long", domain.PnLKindPrice, "3"),
		entry(closed, "long", domain.PnLKindFee, "-0.1"),
		entry(t0, "short", domain.PnLKindFee, "-0.1"),
		entry(closed, "short", domain.PnLKindPrice, "-2.5"),
		entry(closed, "short", domain.PnLKindFee, "-0.1"),
	}
	return in
}

func TestAccountEquityChangeIsExplainedByPositionsAndUnownedRows(t *testing.T) {
	in := withEntries(position("p1"))
	transfer := domain.LedgerEntry{
		CredentialID: longCred, ExchangeID: "bybit", Key: "t1", Type: "TRANSFER_IN",
		Currency: "USDT", Change: dec("100"), At: t0.Add(10 * time.Minute),
	}
	// 5000 -> 5102.7877: the long leg's 2.7877 earned, plus the 100 deposited.
	a := reconcile.Account(reconcile.AccountInput{
		CredentialID: longCred, ExchangeID: "bybit", Currency: "USDT",
		From:   snapshot(longCred, "bybit", t0.Add(-time.Hour), "5000", 0),
		To:     snapshot(longCred, "bybit", t0.Add(2*time.Hour), "5102.7877", 0),
		Inputs: []reconcile.Input{in}, Unowned: []domain.LedgerEntry{transfer},
		Coverage: fullCoverage(),
	})
	if a.Status != domain.ReconcileMatches || !a.Judged || len(a.Issues) != 0 {
		t.Fatalf("status = %s, judged = %v, issues = %v; want matches", a.Status, a.Judged, a.Issues)
	}
	if !a.EquityChange.Equal(dec("102.7877")) || !a.PositionNet.Equal(dec("2.7877")) || !a.Unowned.Equal(dec("100")) || !a.Unexplained.IsZero() {
		t.Errorf("equity %s = positions %s + unowned %s + unexplained %s",
			a.EquityChange, a.PositionNet, a.Unowned, a.Unexplained)
	}
	if len(a.UnownedEntries) != 1 || a.UnownedEntries[0].Key != "t1" {
		t.Errorf("unowned entries = %+v", a.UnownedEntries)
	}
}

func TestAccountEquityChangeThatNothingExplains(t *testing.T) {
	in := withEntries(position("p1"))
	a := reconcile.Account(reconcile.AccountInput{
		CredentialID: longCred, ExchangeID: "bybit", Currency: "USDT",
		From:   snapshot(longCred, "bybit", t0.Add(-time.Hour), "5000", 0),
		To:     snapshot(longCred, "bybit", t0.Add(2*time.Hour), "5001.5", 0), // the leg earned 2.7877, not 1.5
		Inputs: []reconcile.Input{in}, Coverage: fullCoverage(),
	})
	if a.Status != domain.ReconcileDiffers || !a.Judged {
		t.Fatalf("status = %s, issues = %v; want differs", a.Status, a.Issues)
	}
	if !a.Unexplained.Equal(dec("-1.2877")) {
		t.Errorf("unexplained = %s, want -1.2877", a.Unexplained)
	}
}

func TestAccountPositionsOfOtherAccountsAreNotCounted(t *testing.T) {
	in := withEntries(position("p1"))
	// The short leg's account: it lost 2.7, and the long leg's 2.7877 is not its own.
	a := reconcile.Account(reconcile.AccountInput{
		CredentialID: shortCred, ExchangeID: "okx", Currency: "USDT",
		From:   snapshot(shortCred, "okx", t0.Add(-time.Hour), "3000", 0),
		To:     snapshot(shortCred, "okx", t0.Add(2*time.Hour), "2997.3", 0),
		Inputs: []reconcile.Input{in}, Coverage: fullCoverage(),
	})
	if !a.PositionNet.Equal(dec("-2.7")) || a.Status != domain.ReconcileMatches {
		t.Errorf("position net = %s, status = %s (%v)", a.PositionNet, a.Status, a.Issues)
	}
}

func TestAccountOnlyCountsWhatHappenedBetweenTheSnapshots(t *testing.T) {
	in := withEntries(position("p1"))
	before := domain.LedgerEntry{CredentialID: longCred, Key: "before", Type: "TRANSFER_IN", Currency: "USDT", Change: dec("50"), At: t0.Add(-2 * time.Hour)}
	atFirst := domain.LedgerEntry{CredentialID: longCred, Key: "at-first", Type: "TRANSFER_IN", Currency: "USDT", Change: dec("7"), At: t0.Add(-time.Hour)}
	atLast := domain.LedgerEntry{CredentialID: longCred, Key: "at-last", Type: "TRANSFER_IN", Currency: "USDT", Change: dec("11"), At: t0.Add(2 * time.Hour)}
	after := domain.LedgerEntry{CredentialID: longCred, Key: "after", Type: "TRANSFER_IN", Currency: "USDT", Change: dec("13"), At: t0.Add(3 * time.Hour)}
	a := reconcile.Account(reconcile.AccountInput{
		CredentialID: longCred, ExchangeID: "bybit", Currency: "USDT",
		From:   snapshot(longCred, "bybit", t0.Add(-time.Hour), "5000", 0),
		To:     snapshot(longCred, "bybit", t0.Add(2*time.Hour), "5013.7877", 0),
		Inputs: []reconcile.Input{in}, Unowned: []domain.LedgerEntry{before, atFirst, atLast, after},
		Coverage: fullCoverage(),
	})
	// Rows after the first snapshot and up to the second: only at-last.
	if !a.Unowned.Equal(dec("11")) || a.Status != domain.ReconcileMatches {
		t.Errorf("unowned = %s, status = %s (%v), want 11 and matches", a.Unowned, a.Status, a.Issues)
	}
}

func TestAccountIsNotJudgedWhenItCannotBe(t *testing.T) {
	in := withEntries(position("p1"))
	base := func() reconcile.AccountInput {
		return reconcile.AccountInput{
			CredentialID: longCred, ExchangeID: "bybit", Currency: "USDT",
			From:   snapshot(longCred, "bybit", t0.Add(-time.Hour), "5000", 0),
			To:     snapshot(longCred, "bybit", t0.Add(2*time.Hour), "5002.7877", 0),
			Inputs: []reconcile.Input{in}, Coverage: fullCoverage(),
		}
	}
	if a := reconcile.Account(base()); a.Status != domain.ReconcileMatches {
		t.Fatalf("the control is %s (%v), want matches", a.Status, a.Issues)
	}

	cases := []struct {
		name   string
		change func(*reconcile.AccountInput)
		want   string
	}{
		{"no first snapshot", func(a *reconcile.AccountInput) { a.From = nil }, "fewer than two"},
		{"no second snapshot", func(a *reconcile.AccountInput) { a.To = nil }, "fewer than two"},
		{"a position open at the start", func(a *reconcile.AccountInput) { a.From.OpenPositions = 1 }, "were open at"},
		{"a position open at the end", func(a *reconcile.AccountInput) { a.To.OpenPositions = 2 }, "were open at"},
		{"ledger not read", func(a *reconcile.AccountInput) { a.Coverage = nil }, "has not been read"},
		{"ledger read for part of the span", func(a *reconcile.AccountInput) { a.Coverage = coverage(t0, now) }, "was read from"},
		{"another currency", func(a *reconcile.AccountInput) { a.To.Currency = "USDC" }, "not in USDT"},
		{"an unowned row in another currency", func(a *reconcile.AccountInput) {
			a.Unowned = []domain.LedgerEntry{{CredentialID: longCred, Key: "bnb", Currency: "BNB", Change: dec("1"), At: t0}}
		}, "another currency"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base()
			c.change(&in)
			a := reconcile.Account(in)
			if a.Status != domain.ReconcileIncomplete || a.Judged {
				t.Errorf("status = %s, judged = %v, want incomplete and not judged", a.Status, a.Judged)
			}
			if !slices.ContainsFunc(a.Issues, func(s string) bool { return strings.Contains(s, c.want) }) {
				t.Errorf("issues = %v, want one with %q", a.Issues, c.want)
			}
		})
	}
}

// onSymbol moves a position and its ledger rows to another market, so that two
// positions on the same accounts do not share a funding window.
func onSymbol(in reconcile.Input, rows []domain.LedgerEntry, sym string) (reconcile.Input, []domain.LedgerEntry) {
	in.Position.Symbol = sym
	for i := range in.Fills {
		in.Fills[i].Symbol = sym
	}
	for i := range rows {
		rows[i].Symbol = sym
	}
	return in, rows
}

func TestPeriodReportsPositionsAndAccounts(t *testing.T) {
	good, goodRows := onSymbol(withEntries(position("good")), agreeing("good"), "ETH/USDT:USDT")
	bad, badRows := onSymbol(withEntries(position("bad")), agreeing("bad"), "SOL/USDT:USDT")
	for i := range badRows {
		if badRows[i].Key == "bad-o2" {
			badRows[i].Fee, badRows[i].Change = dec("-0.2"), dec("-2.7") // charged twice
		}
	}
	old, oldRows := onSymbol(position("old"), agreeing("old"), "XRP/USDT:USDT")
	closedLong := t0.Add(-72 * time.Hour)
	old.Position.ClosedAt = &closedLong // before the period
	open := position("open")
	open.Position.Status, open.Position.ClosedAt = domain.PositionStatusOpen, nil

	transfer := domain.LedgerEntry{
		UserID: "u", CredentialID: longCred, ExchangeID: "bybit", Key: "t1", Type: "TRANSFER_IN",
		Currency: "USDT", Change: dec("100"), At: t0.Add(10 * time.Minute),
	}
	rows := slices.Concat(goodRows, badRows, oldRows, []domain.LedgerEntry{transfer})

	snap := func(cred, venue string, at time.Time, total string, open int) domain.EquitySnapshot {
		return *snapshot(cred, venue, at, total, open)
	}
	got := reconcile.Period(reconcile.PeriodInput{
		From: t0.Add(-24 * time.Hour), To: t0.Add(24 * time.Hour),
		Inputs:  []reconcile.Input{good, bad, old, open},
		Entries: rows,
		Snapshots: []domain.EquitySnapshot{
			// The long account: two quiet snapshots around a snapshot with a position
			// open, which the comparison leaves out.
			snap(longCred, "bybit", t0.Add(-time.Hour), "5000", 0),
			snap(longCred, "bybit", t0.Add(30*time.Minute), "5090", 1),
			snap(longCred, "bybit", t0.Add(2*time.Hour), "5105.5754", 0),
			// The short account has only one.
			snap(shortCred, "okx", t0.Add(2*time.Hour), "3000", 0),
		},
		Coverage: fullCoverage(),
	}, now)

	if got.Matching != 1 || got.Differing != 1 || got.Incomplete != 0 {
		t.Errorf("matching %d differing %d incomplete %d, want 1, 1, 0 (the old one is outside the period, the open one is not over)",
			got.Matching, got.Differing, got.Incomplete)
	}
	if len(got.Positions) != 1 || got.Positions[0].PositionID != "bad" || got.Positions[0].Status != domain.ReconcileDiffers {
		t.Fatalf("positions = %+v, want only the one that differs", got.Positions)
	}

	if len(got.Accounts) != 2 {
		t.Fatalf("accounts = %+v", got.Accounts)
	}
	long, short := got.Accounts[0], got.Accounts[1]
	if long.CredentialID != longCred { // sorted by credential ID
		long, short = short, long
	}
	// Two positions earned 2 * 2.7877 on the long account, and 100 was deposited.
	if long.From == nil || !long.From.TakenAt.Equal(t0.Add(-time.Hour)) || !long.To.TakenAt.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("long account compared %+v to %+v, want the quiet snapshots", long.From, long.To)
	}
	if long.Status != domain.ReconcileMatches || !long.Judged || !long.Unowned.Equal(dec("100")) {
		t.Errorf("long account = %s (%v), unowned %s, unexplained %s", long.Status, long.Issues, long.Unowned, long.Unexplained)
	}
	if short.Judged || short.Status != domain.ReconcileIncomplete {
		t.Errorf("short account = %s judged %v, want it not judged with one snapshot", short.Status, short.Judged)
	}
}

func TestPeriodWithNothingInIt(t *testing.T) {
	got := reconcile.Period(reconcile.PeriodInput{From: t0, To: t0.Add(time.Hour)}, now)
	if len(got.Accounts) != 0 || len(got.Positions) != 0 || got.Matching != 0 {
		t.Errorf("report = %+v", got)
	}
	// A report with nothing in it still lists nothing rather than nulls.
	if got.Accounts == nil || got.Positions == nil {
		t.Error("empty lists are null")
	}
}

func TestWindow(t *testing.T) {
	in := position("p1")
	from, to, ok := reconcile.Window(in, now)
	if !ok || !from.Equal(t0.Add(-time.Minute)) || !to.Equal(t0.Add(time.Hour+time.Minute)) {
		t.Errorf("window = %s to %s (%v)", from, to, ok)
	}
	in.Fills, in.Orders = nil, nil
	if _, _, ok := reconcile.Window(in, now); ok {
		t.Error("a position that never traded has a window")
	}
}
