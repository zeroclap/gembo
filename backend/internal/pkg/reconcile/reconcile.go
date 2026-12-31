// Package reconcile compares Gembo's P&L with what each venue's own ledger says
// (issue #70). Gembo computes a position's P&L from the trades and funding
// payments it recorded; the venue keeps a separate ledger of what it charged and
// paid. The two can differ in ways Gembo's tests share, so this package matches
// the ledger's rows to positions and compares the sums, leg by leg.
//
// It reads nothing itself: the same stored rows always give the same answer.
//
// How a row is matched to a position, in this order:
//   - by trade ID, to a fill of the position on the same account and symbol;
//   - by order ID, to an order or fill of the position;
//   - a funding row, by account, symbol and the time the position held the
//     contract. When two positions could own it, neither does: the row is
//     reported as shared, and both positions are incomplete.
//
// Client order IDs (issue #67) would make the first two exact for an order sent
// by Gembo; until orders carry them, the venue's own IDs are used.
//
// A row that matches no position but is a deposit, withdrawal or transfer that the
// venue lists is moved (movements.go). Any other is unowned: a bonus, the fee of an
// order Gembo did not send. It is reported, never dropped, because the account's
// balance moved by it.
//
// Nothing is guessed. A comparison that cannot be judged, because Gembo's P&L is
// incomplete, the ledger was not read for the whole time, or a fill has no row,
// says so and gives no verdict.
package reconcile

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
)

var (
	// minTolerance is the smallest difference that counts, in the settle currency:
	// a tenth of a cent. Venues round a fee to eight places and a price to the
	// tick, so two honest computations differ by less than this.
	minTolerance = decimal.New(1, -3)
	// relTolerance is how much of the larger amount may differ: a tenth of a
	// percent. Both are a first guess, to be set against the test accounts (#74).
	relTolerance = decimal.New(1, -3)

	// clockSkew pads the span a leg held a contract, for a venue clock that is
	// not ours.
	clockSkew = time.Minute
)

// roundingTolerance is the smallest difference that counts in a currency that is
// not the settle currency, where a floor in dollars means nothing: a venue
// rounds a fee to eight places.
var roundingTolerance = decimal.New(1, -8)

// Tolerance is how far apart two amounts in the settle currency may be and still
// agree.
func Tolerance(a, b decimal.Decimal) decimal.Decimal {
	return toleranceWith(a, b, minTolerance)
}

func toleranceWith(a, b, floor decimal.Decimal) decimal.Decimal {
	larger := decimal.Max(a.Abs(), b.Abs())
	return decimal.Max(floor, larger.Mul(relTolerance))
}

// Input is everything stored about one position that matching and comparing
// need.
type Input struct {
	Position *domain.Position
	// PnL is the position's P&L computed from the same fills and funding payments.
	PnL    domain.PositionPnL
	Orders []domain.ExchangeOrder
	Fills  []domain.Fill
}

// leg is one side of a position on one account.
type leg struct {
	input      int // index in the inputs
	name       string
	credential string
	exchange   string
	symbol     string
	// from and to are the span the leg held the contract, padded for clock skew.
	// They are zero for a leg that never traded.
	from, to time.Time
}

func (l leg) traded() bool { return !l.from.IsZero() }

func (l leg) holds(at time.Time) bool {
	return l.traded() && !at.Before(l.from) && !at.After(l.to)
}

func final(p *domain.Position) bool {
	return p.Status == domain.PositionStatusClosed || p.Status == domain.PositionStatusFailed
}

// legsOf returns the two legs of an input.
func legsOf(index int, in Input, now time.Time) []leg {
	p := in.Position
	out := make([]leg, 0, 2)
	for _, name := range []string{"long", "short"} {
		l := leg{input: index, name: name, symbol: p.Symbol, credential: p.LongCredentialID, exchange: p.LongExchangeID}
		if name == "short" {
			l.credential, l.exchange = p.ShortCredentialID, p.ShortExchangeID
		}
		var first, last time.Time
		see := func(t time.Time) {
			if t.IsZero() {
				return
			}
			if first.IsZero() || t.Before(first) {
				first = t
			}
			if t.After(last) {
				last = t
			}
		}
		for _, f := range in.Fills {
			if f.Leg == name {
				see(f.FilledAt)
			}
		}
		for _, o := range in.Orders {
			if o.Leg == name && o.ExchangeOrderID != "" {
				see(o.CreatedAt)
			}
		}
		if !first.IsZero() {
			end := last
			if final(p) {
				if p.ClosedAt != nil && p.ClosedAt.After(end) {
					end = *p.ClosedAt
				}
			} else {
				end = now
			}
			l.from, l.to = first.Add(-clockSkew), end.Add(clockSkew)
		}
		out = append(out, l)
	}
	return out
}

// Matching says which position each ledger row belongs to.
type Matching struct {
	// ByPosition holds the rows matched to each position, by position ID.
	ByPosition map[string][]domain.MatchedEntry
	// Unowned are the rows that match no position.
	Unowned []domain.LedgerEntry
	// Shared counts, per position, the funding rows another position on the same
	// account and symbol could equally own.
	Shared map[string]int
}

type owner struct {
	input int
	leg   string
}

func tradeKey(credential, symbol, id string) string { return credential + "|" + symbol + "|" + id }

// Match assigns every row to a position, or to none.
func Match(inputs []Input, entries []domain.LedgerEntry, now time.Time) Matching {
	byTrade, byOrder := map[string]owner{}, map[string]owner{}
	var legs []leg
	for i, in := range inputs {
		legs = append(legs, legsOf(i, in, now)...)
		p := in.Position
		credentialOf := func(name string) string {
			if name == "short" {
				return p.ShortCredentialID
			}
			return p.LongCredentialID
		}
		claim := func(index map[string]owner, key string, o owner) {
			if _, taken := index[key]; !taken {
				index[key] = o
			}
		}
		for _, f := range in.Fills {
			o := owner{input: i, leg: f.Leg}
			if f.TradeID != "" {
				claim(byTrade, tradeKey(credentialOf(f.Leg), p.Symbol, f.TradeID), o)
			}
			if f.ExchangeOrderID != "" {
				claim(byOrder, tradeKey(credentialOf(f.Leg), p.Symbol, f.ExchangeOrderID), o)
			}
		}
		for _, ord := range in.Orders {
			if ord.ExchangeOrderID != "" {
				claim(byOrder, tradeKey(credentialOf(ord.Leg), p.Symbol, ord.ExchangeOrderID), owner{input: i, leg: ord.Leg})
			}
		}
	}

	m := Matching{ByPosition: map[string][]domain.MatchedEntry{}, Shared: map[string]int{}}
	assign := func(e domain.LedgerEntry, o owner, how string) {
		id := inputs[o.input].Position.ID
		m.ByPosition[id] = append(m.ByPosition[id], domain.MatchedEntry{LedgerEntry: e, MatchedBy: how, Leg: o.leg})
	}
	for _, e := range entries {
		if e.Symbol != "" {
			if o, ok := byTrade[tradeKey(e.CredentialID, e.Symbol, e.TradeID)]; ok && e.TradeID != "" {
				assign(e, o, "trade")
				continue
			}
			if o, ok := byOrder[tradeKey(e.CredentialID, e.Symbol, e.OrderID)]; ok && e.OrderID != "" {
				assign(e, o, "order")
				continue
			}
		}
		if !e.Funding.IsZero() && e.Symbol != "" {
			var holders []leg
			for _, l := range legs {
				if l.credential == e.CredentialID && l.symbol == e.Symbol && l.holds(e.At) {
					holders = append(holders, l)
				}
			}
			switch len(holders) {
			case 0:
			case 1:
				assign(e, owner{input: holders[0].input, leg: holders[0].name}, "funding")
				continue
			default:
				for _, l := range holders {
					m.Shared[inputs[l.input].Position.ID]++
				}
			}
		}
		m.Unowned = append(m.Unowned, e)
	}
	return m
}

// part compares one amount of Gembo's with the ledger's, in the settle currency.
func part(name string, gembo, ledger decimal.Decimal) domain.ReconcilePart {
	return partWith(name, gembo, ledger, minTolerance)
}

func partWith(name string, gembo, ledger, floor decimal.Decimal) domain.ReconcilePart {
	diff := gembo.Sub(ledger)
	tol := toleranceWith(gembo, ledger, floor)
	return domain.ReconcilePart{
		Part: name, Gembo: gembo, Ledger: ledger, Difference: diff, Tolerance: tol,
		Within: diff.Abs().LessThanOrEqual(tol),
	}
}

func coverageOf(coverage []domain.LedgerCoverage, credential string) (domain.LedgerCoverage, bool) {
	for _, c := range coverage {
		if c.CredentialID == credential {
			return c, true
		}
	}
	return domain.LedgerCoverage{}, false
}

func clock(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Position compares one position with the rows matched to it. It gives a verdict
// only for a position that is closed or failed, since an open one still earns.
func Position(in Input, matched []domain.MatchedEntry, coverage []domain.LedgerCoverage, shared int, now time.Time) domain.PositionReconciliation {
	p := in.Position
	out := domain.PositionReconciliation{
		PositionID: p.ID, Symbol: p.Symbol,
		Currency: pnl.Currency(p.Symbol, p.LongExchangeID, p.ShortExchangeID), ComputedAt: now,
		Entries: slices.Clone(matched),
	}
	if out.Entries == nil {
		out.Entries = []domain.MatchedEntry{}
	}
	var issues, notes []string

	switch {
	case !pnl.Sent(in.Orders):
		issues = append(issues, "no order of this position was accepted by a venue, so there is nothing to compare")
	case !final(p):
		issues = append(issues, fmt.Sprintf("the position is %s: a comparison with the ledger waits until it is closed", p.Status))
	}
	if !in.PnL.Complete {
		issues = append(issues, fmt.Sprintf("Gembo's own P&L is incomplete (%d issue(s); gembo pnl show says what)", len(in.PnL.Issues)))
	}
	if shared > 0 {
		issues = append(issues, fmt.Sprintf("%d funding row(s) could belong to another position on the same account and symbol, so no position takes them", shared))
	}

	var netGembo, netLedger decimal.Decimal
	for _, l := range legsOf(0, in, now) {
		settle := pnl.SettleCurrency(l.exchange, p.Symbol)
		lr := domain.LegReconciliation{Leg: l.name, ExchangeID: l.exchange, CredentialID: l.credential, Currency: settle, Parts: []domain.ReconcilePart{}}
		gembo := in.PnL.Long
		if l.name == "short" {
			gembo = in.PnL.Short
		}

		var rows []domain.MatchedEntry
		for _, e := range matched {
			if e.Leg == l.name {
				rows = append(rows, e)
			}
		}
		lr.Entries = len(rows)

		// What the ledger says, in the settle currency and in any other the venue
		// charged in.
		var lPrice, lFunding, lFee decimal.Decimal
		foreignLedger := map[string]decimal.Decimal{}
		seenTrade, seenOrderOnly := map[string]bool{}, map[string]bool{}
		for _, e := range rows {
			if e.TradeID != "" {
				seenTrade[e.TradeID] = true
			} else if e.OrderID != "" {
				seenOrderOnly[e.OrderID] = true
			}
			if other := e.Other(); !other.IsZero() {
				issues = append(issues, fmt.Sprintf("%s %s row %s moves %s %s that is neither price P&L, funding nor a fee",
					l.exchange, e.Type, e.Key, other, e.Currency))
			}
			if e.Currency == settle {
				lPrice, lFunding, lFee = lPrice.Add(e.PricePnL), lFunding.Add(e.Funding), lFee.Add(e.Fee)
				continue
			}
			foreignLedger[e.Currency] = foreignLedger[e.Currency].Add(e.Fee)
			if !e.PricePnL.IsZero() || !e.Funding.IsZero() {
				issues = append(issues, fmt.Sprintf("%s row %s has P&L or funding in %s, not %s, which cannot be compared", l.exchange, e.Key, e.Currency, settle))
			}
		}

		// What Gembo recorded, from the fills: fees in the settle currency here,
		// and in the others by currency, because Gembo's net converts them at a
		// price the venue's ledger does not state.
		var gFee decimal.Decimal
		foreignGembo := map[string]decimal.Decimal{}
		for _, f := range in.Fills {
			if f.Leg != l.name {
				continue
			}
			if f.FeeCurrency == "" || f.FeeCurrency == settle {
				gFee = gFee.Sub(f.FeeCost)
			} else {
				foreignGembo[f.FeeCurrency] = foreignGembo[f.FeeCurrency].Sub(f.FeeCost)
			}
			if f.TradeID != "" && seenTrade[f.TradeID] {
				continue
			}
			if f.TradeID == "" || !seenOrderOnly[f.ExchangeOrderID] {
				issues = append(issues, fmt.Sprintf("the %s leg's fill %s (order %s) has no row in the %s ledger", l.name, f.TradeID, f.ExchangeOrderID, l.exchange))
			}
		}

		lr.Parts = append(lr.Parts,
			part("price_pnl", gembo.PricePnL, lPrice),
			part("funding", gembo.Funding, lFunding),
			part("fees", gFee, lFee),
		)
		currencies := make([]string, 0, len(foreignGembo)+len(foreignLedger))
		for c := range foreignGembo {
			currencies = append(currencies, c)
		}
		for c := range foreignLedger {
			if _, both := foreignGembo[c]; !both {
				currencies = append(currencies, c)
			}
		}
		sort.Strings(currencies)
		for _, c := range currencies {
			// In the currency it was charged in: no price is needed to compare it.
			lr.Parts = append(lr.Parts, partWith("fees_"+c, foreignGembo[c], foreignLedger[c], roundingTolerance))
		}
		legNetGembo := gembo.PricePnL.Add(gembo.Funding).Add(gFee)
		legNetLedger := lPrice.Add(lFunding).Add(lFee)
		lr.Parts = append(lr.Parts, part("net", legNetGembo, legNetLedger))
		netGembo, netLedger = netGembo.Add(legNetGembo), netLedger.Add(legNetLedger)
		if len(currencies) > 0 {
			notes = append(notes, fmt.Sprintf("the %s leg paid fees in %s: they are compared in that currency and are not in the net, which is in %s",
				l.name, strings.Join(currencies, ", "), settle))
		}

		if l.traded() {
			c, ok := coverageOf(coverage, l.credential)
			switch {
			case !ok:
				issues = append(issues, fmt.Sprintf("the %s ledger of the %s leg's account has not been read", l.exchange, l.name))
			case !c.Covers(l.from, l.to):
				issues = append(issues, fmt.Sprintf("the %s ledger was read from %s to %s only, and the %s leg held its contract from %s to %s",
					l.exchange, clock(c.From), clock(c.To), l.name, clock(l.from), clock(l.to)))
			}
		}
		out.Legs = append(out.Legs, lr)
	}
	out.Net = part("net", netGembo, netLedger)
	if len(out.Legs) == 2 && out.Legs[0].Currency != out.Legs[1].Currency {
		notes = append(notes, fmt.Sprintf("the %s leg settles in %s and the %s leg in %s: the net counts 1 %s as 1 %s",
			out.Legs[0].Leg, out.Legs[0].Currency, out.Legs[1].Leg, out.Legs[1].Currency, out.Legs[0].Currency, out.Legs[1].Currency))
	}
	out.Issues, out.Notes = dedupe(issues), dedupe(notes)

	out.Status = domain.ReconcileMatches
	for _, lr := range out.Legs {
		for _, pt := range lr.Parts {
			if !pt.Within {
				out.Status = domain.ReconcileDiffers
			}
		}
	}
	if len(out.Issues) > 0 {
		out.Status = domain.ReconcileIncomplete
	}
	return out
}

func dedupe(items []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range items {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// AccountInput is what the comparison of one account over a period needs.
type AccountInput struct {
	CredentialID string
	ExchangeID   string
	// Currency is the settle currency compared.
	Currency string
	// From and To are the equity snapshots the change is taken between; either is
	// nil when the period holds fewer than two.
	From, To *domain.EquitySnapshot
	// Inputs are the positions with a leg on this account.
	Inputs []Input
	// Unowned are the account's rows that no position owns; those dated after the
	// first snapshot and up to the second count.
	Unowned  []domain.LedgerEntry
	Coverage []domain.LedgerCoverage
	// Movements are the deposits, withdrawals and transfers of the account that the
	// venue lists. An unowned row that is one of them counts as moved instead.
	Movements []domain.Movement
}

// Account compares how the balance of an account moved between two snapshots
// with what Gembo's positions earned on it. What no position owns, the ledger
// shows, so the equity change is explained by both and what is left is
// unexplained.
func Account(in AccountInput) domain.AccountReconciliation {
	out := domain.AccountReconciliation{
		CredentialID: in.CredentialID, ExchangeID: in.ExchangeID, Currency: in.Currency,
		From: in.From, To: in.To, UnownedEntries: []domain.LedgerEntry{}, MovedEntries: []domain.MovedEntry{},
		Status: domain.ReconcileIncomplete,
	}
	if in.From == nil || in.To == nil {
		out.Issues = []string{"the period holds fewer than two equity snapshots of this account"}
		return out
	}
	from, to := in.From.TakenAt, in.To.TakenAt
	out.EquityChange = in.To.Total.Sub(in.From.Total)

	for _, pos := range in.Inputs {
		for _, e := range pos.PnL.Entries {
			if !e.At.After(from) || e.At.After(to) {
				continue
			}
			credential := pos.Position.LongCredentialID
			if e.Leg == "short" {
				credential = pos.Position.ShortCredentialID
			}
			if credential == in.CredentialID {
				out.PositionNet = out.PositionNet.Add(e.Amount)
			}
		}
	}
	foreign := 0
	counts := func(e domain.LedgerEntry) bool {
		if !e.At.After(from) || e.At.After(to) {
			return false
		}
		if e.Currency != in.Currency {
			foreign++
			return false
		}
		return true
	}
	moved, unowned := SplitMoved(in.Unowned, in.Movements)
	for _, e := range moved {
		if counts(e.LedgerEntry) {
			out.Moved = out.Moved.Add(e.Change)
			out.MovedEntries = append(out.MovedEntries, e)
		}
	}
	for _, e := range unowned {
		if counts(e) {
			out.Unowned = out.Unowned.Add(e.Change)
			out.UnownedEntries = append(out.UnownedEntries, e)
		}
	}
	// The verdict is the same whether a row is moved or unowned: which it is only
	// says what is known of it.
	out.Unexplained = out.EquityChange.Sub(out.PositionNet).Sub(out.Moved).Sub(out.Unowned)
	out.Tolerance = Tolerance(out.EquityChange, out.PositionNet.Abs().Add(out.Moved.Add(out.Unowned).Abs()))

	var issues []string
	if in.From.Currency != in.Currency || in.To.Currency != in.Currency {
		issues = append(issues, "the snapshots are not in "+in.Currency)
	}
	for _, s := range []*domain.EquitySnapshot{in.From, in.To} {
		if s.OpenPositions > 0 {
			issues = append(issues, fmt.Sprintf("%d position(s) were open at %s, and a venue may count their unrealized P&L in the balance", s.OpenPositions, clock(s.TakenAt)))
		}
	}
	if c, ok := coverageOf(in.Coverage, in.CredentialID); !ok {
		issues = append(issues, "the ledger of this account has not been read")
	} else if !c.Covers(from, to) {
		issues = append(issues, fmt.Sprintf("the ledger was read from %s to %s only, and the snapshots are %s apart", clock(c.From), clock(c.To), clock(to)))
	}
	if foreign > 0 {
		issues = append(issues, fmt.Sprintf("%d row(s) of no position are in another currency than %s, and are left out", foreign, in.Currency))
	}
	out.Issues = issues
	out.Judged = len(issues) == 0
	switch {
	case !out.Judged:
		out.Status = domain.ReconcileIncomplete
	case out.Unexplained.Abs().LessThanOrEqual(out.Tolerance):
		out.Status = domain.ReconcileMatches
	default:
		out.Status = domain.ReconcileDiffers
	}
	return out
}

// Window is the span a position was active, padded for a venue clock that is not
// ours: the ledger rows that can belong to it fall within it. ok is false for a
// position that never traded.
func Window(in Input, now time.Time) (from, to time.Time, ok bool) {
	for _, l := range legsOf(0, in, now) {
		if !l.traded() {
			continue
		}
		if !ok || l.from.Before(from) {
			from = l.from
		}
		if !ok || l.to.After(to) {
			to = l.to
		}
		ok = true
	}
	return from, to, ok
}

// endOf is when a position that is over ended.
func endOf(p *domain.Position) time.Time {
	if p.ClosedAt != nil {
		return *p.ClosedAt
	}
	return p.UpdatedAt
}

// PeriodInput is what a report on a period needs. Inputs are every position of
// the user that may have a row in the ledger, and Entries every row of the
// ledger of their accounts from the first of them to the end of the period.
type PeriodInput struct {
	// From and To bound the period: From <= time < To.
	From, To  time.Time
	Inputs    []Input
	Entries   []domain.LedgerEntry
	Snapshots []domain.EquitySnapshot // taken within the period
	Coverage  []domain.LedgerCoverage
	// Movements are those of the account behind each credential, by its id.
	Movements map[string][]domain.Movement
}

type accountKey struct{ credential, currency string }

// Period compares, for every position closed in the period, its P&L with its
// ledger; and, for every account that traded or was recorded in it, the change
// of its equity with what the positions earned on it.
func Period(in PeriodInput, now time.Time) domain.LedgerReconciliation {
	m := Match(in.Inputs, in.Entries, now)
	out := domain.LedgerReconciliation{
		Accounts: []domain.AccountReconciliation{}, Positions: []domain.PositionReconciliation{}, ComputedAt: now,
	}

	exchanges := map[accountKey]string{}
	traded := map[accountKey]bool{}
	for _, input := range in.Inputs {
		p := input.Position
		if !final(p) || !pnl.Sent(input.Orders) {
			continue
		}
		if end := endOf(p); end.Before(in.From) || !end.Before(in.To) {
			continue
		}
		r := Position(input, m.ByPosition[p.ID], in.Coverage, m.Shared[p.ID], now)
		switch r.Status {
		case domain.ReconcileMatches:
			out.Matching++
			continue
		case domain.ReconcileDiffers:
			out.Differing++
		default:
			out.Incomplete++
		}
		out.Positions = append(out.Positions, r)
	}
	for _, input := range in.Inputs {
		p := input.Position
		if !pnl.Sent(input.Orders) {
			continue
		}
		for _, l := range legsOf(0, input, now) {
			if l.traded() && l.to.After(in.From) && l.from.Before(in.To) {
				settle := pnl.SettleCurrency(l.exchange, p.Symbol)
				key := accountKey{p.LongCredentialID, settle}
				if l.name == "short" {
					key = accountKey{p.ShortCredentialID, settle}
				}
				traded[key] = true
				exchanges[key] = l.exchange
			}
		}
	}
	sort.Slice(out.Positions, func(i, j int) bool { return out.Positions[i].PositionID < out.Positions[j].PositionID })

	// The two snapshots an account's change is taken between: the earliest and the
	// latest at which no position of Gembo's held exposure on it, which a venue
	// cannot have counted the unrealized P&L of; when there are not two such, the
	// earliest and the latest, and the comparison says why it is not judged.
	grouped := map[accountKey][]domain.EquitySnapshot{}
	for _, s := range in.Snapshots {
		key := accountKey{s.CredentialID, s.Currency}
		grouped[key] = append(grouped[key], s)
		exchanges[key] = s.ExchangeID
	}
	keys := make([]accountKey, 0, len(exchanges))
	for key := range exchanges {
		if _, has := grouped[key]; has || traded[key] {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].credential != keys[j].credential {
			return keys[i].credential < keys[j].credential
		}
		return keys[i].currency < keys[j].currency
	})
	for _, key := range keys {
		snaps := grouped[key]
		sort.SliceStable(snaps, func(i, j int) bool { return snaps[i].TakenAt.Before(snaps[j].TakenAt) })
		pick := snaps
		if flat := slices.DeleteFunc(slices.Clone(snaps), func(s domain.EquitySnapshot) bool { return s.OpenPositions > 0 }); len(flat) >= 2 {
			pick = flat
		}
		ai := AccountInput{
			CredentialID: key.credential, ExchangeID: exchanges[key], Currency: key.currency,
			Inputs: in.Inputs, Coverage: in.Coverage, Movements: in.Movements[key.credential],
		}
		if len(pick) >= 2 {
			first, last := pick[0], pick[len(pick)-1]
			ai.From, ai.To = &first, &last
		}
		for _, e := range m.Unowned {
			if e.CredentialID == key.credential {
				ai.Unowned = append(ai.Unowned, e)
			}
		}
		out.Accounts = append(out.Accounts, Account(ai))
	}
	return out
}
