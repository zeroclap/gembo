package pnl

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

var t0 = time.Date(2026, 3, 10, 23, 0, 0, 0, time.UTC)

func dec(v string) decimal.Decimal { return decimal.RequireFromString(v) }

// ledger builds the orders and fills of one position.
type ledger struct {
	position *domain.Position
	offer    *domain.Offer // what the position's deal holds
	orders   []domain.ExchangeOrder
	fills    []domain.Fill
}

// newLedger is a closed position, long on bybit in whole units and short on okx
// in contracts of 0.01.
func newLedger() *ledger {
	opened, closed := t0, t0.Add(2*time.Hour)
	return &ledger{position: &domain.Position{
		ID: "pos-1", UserID: "user-1", Symbol: "BTC/USDT:USDT",
		Status: domain.PositionStatusClosed, ArbitrageType: domain.ArbitrageTypeFunding,
		LongExchangeID: "bybit", ShortExchangeID: "okx",
		LongContractSize: dec("1"), ShortContractSize: dec("0.01"),
		OpenedAt: &opened, ClosedAt: &closed,
	}}
}

// order records an order and one fill for each "qty@price/fee" part.
func (l *ledger) order(leg, action string, at time.Time, parts ...string) *domain.ExchangeOrder {
	venue, contractSize := l.position.LongExchangeID, l.position.LongContractSize
	if leg == "short" {
		venue, contractSize = l.position.ShortExchangeID, l.position.ShortContractSize
	}
	id := fmt.Sprintf("order-%d", len(l.orders)+1)
	o := domain.ExchangeOrder{
		ID: id, ExchangeID: venue, ExchangeOrderID: "venue-" + id, Leg: leg, Action: action,
		ContractSize: contractSize, Status: "closed", CreatedAt: at,
	}
	for i, part := range parts {
		qtyPrice, fee, _ := strings.Cut(part, "/")
		qty, price, _ := strings.Cut(qtyPrice, "@")
		l.fills = append(l.fills, domain.Fill{
			OrderID: id, ExchangeID: venue, TradeID: fmt.Sprintf("%s-%d", id, i), Leg: leg, Action: action,
			Price: dec(price), Qty: dec(qty), ContractSize: contractSize,
			FeeCost: dec(fee), FeeCurrency: "USDT", FilledAt: at.Add(time.Duration(i) * time.Second),
		})
		o.FilledQty = o.FilledQty.Add(dec(qty))
	}
	o.RequestedQty = o.FilledQty
	l.orders = append(l.orders, o)
	return &l.orders[len(l.orders)-1]
}

func (l *ledger) compute(funding ...domain.FundingPayment) domain.PositionPnL {
	return Compute(Input{
		Position: l.position, Offer: l.offer, Orders: l.orders, Fills: l.fills, Funding: funding,
		Now: t0.Add(9 * time.Hour),
	})
}

func payment(leg, amount string, at time.Time) domain.FundingPayment {
	return domain.FundingPayment{Leg: leg, Payment: dec(amount), FundedAt: at}
}

func equal(t *testing.T, what string, got decimal.Decimal, want string) {
	t.Helper()
	if !got.Equal(dec(want)) {
		t.Errorf("%s = %s, want %s", what, got, want)
	}
}

// Two steps in, partial fills, a partial close, contracts of 0.01 on one side
// and funding of both signs.
func TestComputeStepsPartialFillsContractSizesAndFunding(t *testing.T) {
	l := newLedger()
	l.order("long", "open", t0, "0.04@50000/1", "0.06@50100/1.5")
	l.order("short", "open", t0, "10@50300/2.5")
	l.order("long", "open", t0.Add(time.Minute), "0.1@50200/2.5")
	l.order("short", "open", t0.Add(time.Minute), "10@50400/2.5")
	l.order("long", "close", t0.Add(2*time.Hour), "0.05@50500/1.25", "0.15@50500/3.75")
	l.order("short", "close", t0.Add(2*time.Hour), "20@50450/5")

	got := l.compute(
		payment("long", "-1.5", t0.Add(time.Hour)),
		payment("short", "4", t0.Add(time.Hour)),
		payment("long", "0.5", t0.Add(90*time.Minute)),
	)

	if !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	if got.Currency != "USDT" || got.Strategy != domain.ArbitrageTypeFunding {
		t.Errorf("currency %q strategy %q", got.Currency, got.Strategy)
	}
	equal(t, "long opened", got.Long.OpenedBaseQty, "0.2")
	equal(t, "long entry", got.Long.EntryPrice, "50130")
	equal(t, "long exit", got.Long.ExitPrice, "50500")
	equal(t, "long price pnl", got.Long.PricePnL, "74")
	equal(t, "long funding", got.Long.Funding, "-1")
	equal(t, "long net", got.Long.Net, "63")
	equal(t, "short opened", got.Short.OpenedBaseQty, "0.2")
	equal(t, "short entry", got.Short.EntryPrice, "50350")
	equal(t, "short price pnl", got.Short.PricePnL, "-20")
	equal(t, "short net", got.Short.Net, "-26")
	equal(t, "price pnl", got.PricePnL, "54")
	equal(t, "funding", got.Funding, "3")
	equal(t, "fees", got.Fees, "20")
	equal(t, "net", got.Net, "37")

	var sum decimal.Decimal
	for _, e := range got.Entries {
		sum = sum.Add(e.Amount)
	}
	equal(t, "sum of entries", sum, "37")

	// The same stored data in another order gives the same answer.
	for i, j := 0, len(l.fills)-1; i < j; i, j = i+1, j-1 {
		l.fills[i], l.fills[j] = l.fills[j], l.fills[i]
	}
	equal(t, "net from reordered fills", l.compute().Net, "34")
}

// A fee in another currency counts at its recorded price. Without one it is
// left out of net and named.
func TestComputeFeeInAnotherCurrency(t *testing.T) {
	l := newLedger()
	l.order("long", "open", t0, "1@100/0.001")
	l.order("short", "open", t0, "100@101/0.1")
	l.order("long", "close", t0.Add(time.Hour), "1@110/0.002")
	l.order("short", "close", t0.Add(time.Hour), "100@101/0.1")
	l.fills[0].FeeCurrency, l.fills[0].FeePrice = "BNB", dec("600")
	l.fills[2].FeeCurrency = "BNB"

	got := l.compute()

	if got.Complete {
		t.Fatal("complete with a fee nobody priced")
	}
	equal(t, "long fees", got.Long.Fees, "0.6")
	equal(t, "unconverted BNB", got.Long.UnconvertedFees["BNB"], "0.002")
	equal(t, "net", got.Net, "9.2") // 10 - 0.6 - 0.2
	if len(got.Issues) != 1 || !strings.Contains(got.Issues[0], "0.002 BNB") {
		t.Errorf("issues = %v", got.Issues)
	}

	l.fills[2].FeePrice = dec("500")
	got = l.compute()
	if !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	equal(t, "net once priced", got.Net, "8.2")
}

// A rebate raises net.
func TestComputeRebate(t *testing.T) {
	l := newLedger()
	l.order("long", "open", t0, "1@100/-0.5")
	l.order("short", "open", t0, "100@100/0.1")
	l.order("long", "close", t0.Add(time.Hour), "1@100/0")
	l.order("short", "close", t0.Add(time.Hour), "100@100/0.1")

	got := l.compute()

	if !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	equal(t, "net", got.Net, "0.3")
}

// The venue closed the long leg itself and Gembo then closed the short one. The
// venue's fill has no order of Gembo's.
func TestComputeAutoClose(t *testing.T) {
	l := newLedger()
	l.order("long", "open", t0, "1@100/0.1")
	l.order("short", "open", t0, "100@102/0.1")
	l.order("short", "close", t0.Add(time.Hour), "100@91/0.1")
	l.position.CloseReason = domain.CloseReasonAutoClose

	got := l.compute()
	if got.Complete {
		t.Fatal("complete without the venue's own close")
	}
	if want := "long leg: 1 contracts left the venue with no recorded fill"; len(got.Issues) != 1 || got.Issues[0] != want {
		t.Errorf("issues = %v, want %q", got.Issues, want)
	}

	l.fills = append(l.fills, domain.Fill{
		ExchangeID: "bybit", TradeID: "venue-close", Leg: "long", Action: "close",
		Price: dec("90"), Qty: dec("1"), ContractSize: dec("1"),
		FeeCost: dec("0.2"), FeeCurrency: "USDT", FilledAt: t0.Add(30 * time.Minute),
	})
	got = l.compute()
	if !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	equal(t, "long price pnl", got.Long.PricePnL, "-10")
	equal(t, "short price pnl", got.Short.PricePnL, "11")
	equal(t, "net", got.Net, "0.5") // -10 + 11 - 0.5
}

// An open position has realized only its fees and funding.
func TestComputeOpenPosition(t *testing.T) {
	l := newLedger()
	l.position.Status, l.position.ClosedAt = domain.PositionStatusOpen, nil
	l.position.LongFilledQty, l.position.ShortFilledQty = dec("1"), dec("100")
	l.order("long", "open", t0, "1@100/0.1")
	l.order("short", "open", t0, "100@101/0.1")

	got := l.compute(payment("short", "0.3", t0.Add(time.Hour)))
	if !got.Complete {
		t.Fatalf("incomplete: %v", got.Issues)
	}
	equal(t, "price pnl", got.PricePnL, "0")
	equal(t, "net", got.Net, "0.1")

	l.position.LongFilledQty = dec("1.5")
	got = l.compute()
	if got.Complete || !strings.Contains(strings.Join(got.Issues, "; "), "long leg: 0.5 contracts are held that no recorded fill opened") {
		t.Errorf("issues = %v", got.Issues)
	}
}

func TestComputeWhatMakesAReportIncomplete(t *testing.T) {
	base := func() *ledger {
		l := newLedger()
		l.order("long", "open", t0, "1@100/0.1")
		l.order("short", "open", t0, "100@100/0.1")
		l.order("long", "close", t0.Add(time.Hour), "1@100/0.1")
		l.order("short", "close", t0.Add(time.Hour), "100@100/0.1")
		return l
	}
	for name, tc := range map[string]struct {
		change func(*ledger)
		want   string
	}{
		"an order with part of its fills missing": {
			func(l *ledger) { l.orders[0].FilledQty = dec("2") },
			"long open order venue-order-1 on bybit: no fill is recorded for 1 contracts",
		},
		"a fill that states no fee": {
			func(l *ledger) { l.fills[1].FeeCost, l.fills[1].FeeCurrency = decimal.Zero, "" },
			"short leg: 1 fills state no fee",
		},
		"a position still being closed": {
			func(l *ledger) { l.position.Status = domain.PositionStatusClosing },
			"the position is closing",
		},
		"an inverse contract": {
			func(l *ledger) { l.position.Symbol = "BTC/USD:BTC" },
			"inverse contract: price P&L is not computed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := base()
			tc.change(l)
			got := l.compute()
			if got.Complete || !strings.Contains(strings.Join(got.Issues, "; "), tc.want) {
				t.Errorf("issues = %v, want %q", got.Issues, tc.want)
			}
		})
	}
}

func TestMissing(t *testing.T) {
	fills := []domain.Fill{{OrderID: "o", Qty: dec("0.4")}, {OrderID: "other", Qty: dec("5")}}
	for name, tc := range map[string]struct {
		status, exchangeID, filled, want string
	}{
		"filled":                     {"closed", "v1", "1", "0.6"},
		"filled, size not stored":    {"closed", "v1", "0", "0.6"},
		"still unknown":              {"submitted", "v1", "0", "0.6"},
		"canceled after a part":      {"canceled", "v1", "0.4", "0"},
		"canceled with nothing":      {"canceled", "v1", "0", "0"},
		"never reached the venue":    {"failed", "", "0", "0"},
		"already closed at venue":    {"closed", "", "0", "0"},
		"recorded in a dry run only": {"dry_run", "v1", "0", "0"},
	} {
		o := domain.ExchangeOrder{
			ID: "o", ExchangeOrderID: tc.exchangeID, Status: tc.status,
			RequestedQty: dec("1"), FilledQty: dec(tc.filled),
		}
		equal(t, name, Missing(o, fills), tc.want)
	}
}

func TestSettleCurrency(t *testing.T) {
	for symbol, want := range map[string]string{
		"BTC/USDT:USDT":        "USDT",
		"BTC/USDC:USDC":        "USDC",
		"BTC/USD:BTC":          "BTC",
		"BTC/USDT:USDT-260327": "USDT",
		"BTC/USDT":             "USDT",
	} {
		if got := SettleCurrency("bybit", symbol); got != want {
			t.Errorf("SettleCurrency(%q) = %q, want %q", symbol, got, want)
		}
	}
	// Hyperliquid settles in USDC whatever the contract is priced in.
	for _, symbol := range []string{"BTC/USDT:USDT", "HYPE/USDC:USDC"} {
		if got := SettleCurrency("hyperliquid", symbol); got != "USDC" {
			t.Errorf("SettleCurrency(hyperliquid, %q) = %q, want USDC", symbol, got)
		}
	}
	for _, tc := range []struct{ long, short, want string }{
		{"bybit", "okx", "USDT"},
		{"bybit", "hyperliquid", "USDC+USDT"},
		{"hyperliquid", "bybit", "USDC+USDT"},
	} {
		if got := Currency("BTC/USDT:USDT", tc.long, tc.short); got != tc.want {
			t.Errorf("Currency(%s, %s) = %q, want %q", tc.long, tc.short, got, tc.want)
		}
	}
}

// typed is the offer of a position made since offers were typed (issue #209).
func typed(a domain.Arbitrage) *domain.Offer {
	return &domain.Offer{Schema: domain.OfferSchemaV1, Arbitrage: &a}
}

// untyped is the offer of a position made before then, as its deal holds it: the
// opportunity as it was served.
func untyped(t *testing.T, a domain.Arbitrage) *domain.Offer {
	t.Helper()
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	return &domain.Offer{Schema: domain.OfferSchemaLegacy, Legacy: b}
}

func fundingOffer() domain.Arbitrage {
	return domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding,
		Funding: &domain.FundingArbitrage{
			Long: domain.ArbitrageLeg{
				ExchangeID: "bybit", Ask: dec("50000"), TakerFeePct: dec("0.055"),
				FundingRate: dec("-0.0001"), IntervalHours: 8, NextFundingAt: t0.Add(time.Hour),
			},
			Short: domain.ArbitrageLeg{
				ExchangeID: "okx", Bid: dec("50200"), TakerFeePct: dec("0.05"),
				FundingRate: dec("0.0002"), IntervalHours: 4, NextFundingAt: t0.Add(time.Hour),
			},
			OpenSpread: dec("0.399"),
		},
	}
}

func TestExpectedAgainstFilled(t *testing.T) {
	l := newLedger()
	opened := t0.Add(time.Second * 30)
	l.position.Status, l.position.OpenedAt, l.position.ClosedAt = domain.PositionStatusOpen, &opened, nil
	l.offer = untyped(t, fundingOffer())
	l.position.LongFilledQty, l.position.ShortFilledQty = dec("0.2"), dec("20")
	l.order("long", "open", t0, "0.1@50010/0")
	l.order("short", "open", t0, "10@50190/0")
	// A later size increase is not part of the entry the offer is about.
	l.order("long", "open", t0.Add(time.Hour), "0.1@60000/0")
	l.order("short", "open", t0.Add(time.Hour), "10@60000/0")

	got := l.compute(payment("short", "1", t0.Add(time.Hour)))

	e := got.Expected
	if e == nil {
		t.Fatalf("no expected P&L: %s", got.ExpectedNote)
	}
	// The offer here is from before offers were typed, and is said to be.
	if got.ExpectedNote != untypedNote {
		t.Errorf("note = %q, want %q", got.ExpectedNote, untypedNote)
	}
	equal(t, "offered spread", e.EntrySpreadPct, "0.399")
	equal(t, "filled spread", e.FilledEntrySpreadPct.Round(4), "0.3593") // 180 / 50100
	equal(t, "long filled", e.Long.FilledPrice, "50010")
	equal(t, "long slippage", e.Long.SlippagePct, "0.02")
	equal(t, "long slippage cost", e.Long.SlippageCost, "1")
	equal(t, "long base quantity", e.Long.BaseQty, "0.1") // not the later 0.1
	equal(t, "short base quantity", e.Short.BaseQty, "0.1")
	equal(t, "short filled", e.Short.FilledPrice, "50190")
	equal(t, "short slippage cost", e.Short.SlippageCost, "1")
	if !e.Short.SlippagePct.IsPositive() {
		t.Errorf("selling below the bid is worse, got %s", e.Short.SlippagePct)
	}
	// Held from t0 to t0+9h: the long leg settles at +1h and +9h and is paid at
	// a negative rate, the short one at +1h, +5h and +9h.
	if e.Funding == nil || e.FundingSettlements != 5 || e.FundingRecorded != 1 {
		t.Fatalf("funding = %v settlements = %d recorded = %d", e.Funding, e.FundingSettlements, e.FundingRecorded)
	}
	equal(t, "expected funding", *e.Funding, "4.0116") // 3*0.0002*5019 + 2*0.0001*5001
	// Taker rates on all that was traded: 11001 and 11019.
	equal(t, "expected fees", e.Fees, "11.56005")
}

func TestExpectedFromASpreadOfferAndWhenThereIsNone(t *testing.T) {
	l := newLedger()
	l.position.ArbitrageType = domain.ArbitrageTypeSpread
	l.order("long", "open", t0.Add(-time.Second), "1@100/0")
	l.order("short", "open", t0.Add(-time.Second), "100@101/0")

	spread := domain.Arbitrage{Type: domain.ArbitrageTypeSpread, Spread: &domain.SpreadArbitrage{
		BuyExchangeID: "bybit", SellExchangeID: "okx", BuyAsk: dec("100"), SellBid: dec("101"),
		SpreadPct: dec("0.995"),
		Fees:      domain.SpreadArbitrageFees{BuyTakerFeePct: dec("0.1"), SellTakerFeePct: dec("0.2")},
	}}
	for name, tc := range map[string]struct {
		offer *domain.Offer
		note  string
	}{
		"a typed offer": {typed(spread), ""},
		"untyped":       {untyped(t, spread), untypedNote},
	} {
		l.offer = tc.offer
		got := l.compute()
		if got.Expected == nil || got.Expected.Funding != nil || got.ExpectedNote != tc.note {
			t.Fatalf("%s: expected = %+v note %q, want note %q", name, got.Expected, got.ExpectedNote, tc.note)
		}
		equal(t, "long slippage", got.Expected.Long.SlippagePct, "0")
		equal(t, "expected fees", got.Expected.Fees, "0.302")
	}

	for note, offer := range map[string]*domain.Offer{
		"no opportunity snapshot was taken at open": nil,
		"the snapshot is of the opposite direction": typed(domain.Arbitrage{Spread: &domain.SpreadArbitrage{
			BuyExchangeID: "okx", SellExchangeID: "bybit",
		}}),
		"the snapshot holds no quote": typed(domain.Arbitrage{Spread: &domain.SpreadArbitrage{
			BuyExchangeID: "bybit", SellExchangeID: "okx",
		}}),
		"the snapshot is of offer schema 2, which this version does not read": {Schema: 2, Arbitrage: &spread},
	} {
		l.offer = offer
		if got := l.compute(); got.Expected != nil || got.ExpectedNote != note {
			t.Errorf("note = %q, want %q", got.ExpectedNote, note)
		}
	}
}

// An offer holds an opportunity, or says why it holds none (issue #207).
func TestExpectedSaysWhyThereIsNoOffer(t *testing.T) {
	const none = "no opportunity snapshot was taken at open"
	for name, tc := range map[string]struct {
		offer *domain.Offer
		note  string
	}{
		"no deal":                {nil, none},
		"nothing, from before":   {&domain.Offer{Absent: domain.OfferLegacyEmpty}, none},
		"gone":                   {&domain.Offer{Schema: domain.OfferSchemaV1, Absent: domain.OfferGone}, "no opportunity was listed for the pair when the position was created"},
		"the lookup failed":      {&domain.Offer{Schema: domain.OfferSchemaV1, Absent: domain.OfferLookupFailed}, "the opportunity could not be read when the position was created"},
		"gone, from before":      {&domain.Offer{Absent: domain.OfferGone}, "no opportunity was listed for the pair when the position was created"},
		"a reason not known":     {&domain.Offer{Absent: "later_reason"}, none},
		"untyped, not an object": {&domain.Offer{Legacy: json.RawMessage(`"gone"`)}, none},
		"typed, with no body":    {&domain.Offer{Schema: domain.OfferSchemaV1}, none},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLedger()
			l.offer = tc.offer
			if got := l.compute(); got.Expected != nil || got.ExpectedNote != tc.note {
				t.Errorf("expected = %+v, note %q; want none and %q", got.Expected, got.ExpectedNote, tc.note)
			}
		})
	}
}

func TestSummarize(t *testing.T) {
	// Opened on 10 March at 23:00 UTC, closed on 11 March.
	funding := newLedger()
	funding.order("long", "open", t0, "1@100/0.5")
	funding.order("short", "open", t0, "100@100/0.5")
	funding.order("long", "close", t0.Add(2*time.Hour), "1@110/0.5")
	funding.order("short", "close", t0.Add(2*time.Hour), "100@104/0.5")

	spread := newLedger()
	spread.position.ID, spread.position.ArbitrageType = "pos-2", domain.ArbitrageTypeSpread
	spread.position.Status = domain.PositionStatusClosing
	spread.order("long", "open", t0.Add(2*time.Hour), "1@100/1")

	reports := []domain.PositionPnL{
		funding.compute(payment("short", "2", t0.Add(2*time.Hour))),
		spread.compute(),
	}

	all := Summarize(reports, nil, "", "")
	line := func(list []domain.PnLTotal) string {
		var out []string
		for _, s := range list {
			out = append(out, fmt.Sprintf("%s %s price=%s funding=%s fees=%s net=%s",
				s.Key, s.Currency, s.PricePnL, s.Funding, s.Fees, s.Net))
		}
		return strings.Join(out, "\n")
	}
	for name, got := range map[string][2]string{
		"total": {line(all.Total), " USDT price=6 funding=2 fees=3 net=5"},
		"day": {line(all.ByDay), "2026-03-10 USDT price=0 funding=0 fees=1 net=-1\n" +
			"2026-03-11 USDT price=6 funding=2 fees=2 net=6"},
		"venue": {line(all.ByVenue), "bybit USDT price=10 funding=0 fees=2 net=8\n" +
			"okx USDT price=-4 funding=2 fees=1 net=-3"},
		"strategy": {line(all.ByStrategy), "funding USDT price=6 funding=2 fees=2 net=6\n" +
			"spread USDT price=0 funding=0 fees=1 net=-1"},
	} {
		if got[0] != got[1] {
			t.Errorf("by %s:\n%s\nwant:\n%s", name, got[0], got[1])
		}
	}
	if len(all.Incomplete) != 1 || all.Incomplete[0] != "pos-2" {
		t.Errorf("incomplete = %v", all.Incomplete)
	}

	first := Summarize(reports, nil, "2026-03-10", "2026-03-10")
	if got, want := line(first.Total), " USDT price=0 funding=0 fees=1 net=-1"; got != want {
		t.Errorf("one day = %q, want %q", got, want)
	}
	if len(first.Incomplete) != 0 {
		t.Errorf("a position outside the days is not named: %v", first.Incomplete)
	}
}

// The quoted and predicted prices of each open order, weighted by what it filled,
// beside the fills' average (issue #177).
func TestPredictedAgainstFilled(t *testing.T) {
	predicted := func(o *domain.ExchangeOrder, quoted, price string) {
		o.QuotedPrice, o.PredictedPrice = decimal.NewNullDecimal(dec(quoted)), decimal.NewNullDecimal(dec(price))
	}
	l := newLedger()
	// Two portions: 0.1 then 0.3 on the long side.
	predicted(l.order("long", "open", t0, "0.04@50000/1", "0.06@50100/1"), "50000", "50040")
	predicted(l.order("long", "open", t0.Add(time.Minute), "0.3@50200/1"), "50100", "50200")
	// 0.1 in contracts of 0.01.
	predicted(l.order("short", "open", t0, "10@50300/1"), "50310", "50305")
	// A later increase with no prediction, and a close, are not in it.
	l.order("short", "open", t0.Add(time.Hour), "10@50900/1")
	l.order("long", "close", t0.Add(2*time.Hour), "0.4@50500/1")
	l.order("short", "close", t0.Add(2*time.Hour), "20@50450/1")

	got := l.compute().Predicted

	if got == nil || got.Long == nil || got.Short == nil {
		t.Fatalf("predicted = %+v", got)
	}
	equal(t, "long quantity", got.Long.BaseQty, "0.4")
	equal(t, "long quoted", got.Long.QuotedPrice, "50075")       // (50000*0.1 + 50100*0.3) / 0.4
	equal(t, "long predicted", got.Long.PredictedPrice, "50160") // (50040*0.1 + 50200*0.3) / 0.4
	equal(t, "long filled", got.Long.FilledPrice, "50165")       // (2000 + 3006 + 15060) / 0.4
	equal(t, "short quantity", got.Short.BaseQty, "0.1")
	equal(t, "short quoted", got.Short.QuotedPrice, "50310")
	equal(t, "short predicted", got.Short.PredictedPrice, "50305")
	equal(t, "short filled", got.Short.FilledPrice, "50300")
}

// A position with no max impact has no prediction, and neither does an order
// whose fills are not stored.
func TestNoPredictionWithoutABook(t *testing.T) {
	l := newLedger()
	l.order("long", "open", t0, "0.1@50000/1")
	l.order("short", "open", t0, "10@50300/1")
	if got := l.compute().Predicted; got != nil {
		t.Errorf("predicted = %+v, want none", got)
	}

	o := l.order("long", "open", t0, "0.1@50000/1")
	o.QuotedPrice, o.PredictedPrice = decimal.NewNullDecimal(dec("50000")), decimal.NewNullDecimal(dec("50001"))
	l.fills = l.fills[:len(l.fills)-1]
	if got := l.compute().Predicted; got != nil {
		t.Errorf("predicted without fills = %+v, want none", got)
	}
}
