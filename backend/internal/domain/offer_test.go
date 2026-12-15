package domain

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// pinnedOpportunity is a funding opportunity with every kind of field set. It is
// fixed: TestContentVersionIsPinned holds its hash.
func pinnedOpportunity() Arbitrage {
	d := decimal.RequireFromString
	at := time.Date(2026, 1, 2, 3, 4, 5, 6000000, time.UTC)
	quote := QuoteTimes{SourceTime: at.Add(-time.Second), ReceivedAt: at.Add(-500 * time.Millisecond)}
	leg := func(exchange, rate, bid, ask string) ArbitrageLeg {
		return ArbitrageLeg{
			ExchangeID: exchange, FundingRate: d(rate), IntervalHours: 8, Rate8h: d(rate),
			NextFundingAt: at.Add(3 * time.Hour), NextFundingRate: d(rate), Price: d(bid), Bid: d(bid), Ask: d(ask),
			MarkPrice: d(ask), IndexPrice: d(bid), Volume24h: d("1234567.89"), MakerFeePct: d("0.02"), TakerFeePct: d("0.055"),
			ContractSize: d("0.001"), Quote: quote, FundingFetchedAt: at.Add(-20 * time.Second),
		}
	}
	against, buckets := 3, 21
	return Arbitrage{
		Type: ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT", ExchangeA: "bybit", ExchangeB: "okx", UpdatedAt: at,
		Funding: &FundingArbitrage{
			Long: leg("bybit", "0.00005", "61000.1", "61000.5"), Short: leg("okx", "0.00015", "61020", "61020.4"),
			NetRate8h: d("0.0001"), APR: d("10.95"), OpenSpread: d("0.0319"),
			EntryTopUSD: decimal.NewNullDecimal(d("38512.5")),
			Fees: ArbitrageFees{
				OpenFeesPct: d("0.11"), CloseFeesPct: d("0.11"), RoundTripFeesPct: d("0.22"), NetAPRAfterFees: d("10.73"),
			},
			NextPayment: NextPaymentInfo{
				ExchangeID: "both", Side: PositionSideLong, Rate: d("0.0001"), PaymentPct: d("0.0001"),
				At: at.Add(3 * time.Hour), TimeUntilSecs: 10800,
			},
			FullLoop: FullLoopInfo{
				DurationHours: 8, NetPctPerLoop: d("0.0001"),
				Payments: []LoopPayment{{ExchangeID: "okx", Side: PositionSideShort, Rate: d("0.00015"), PaymentPct: d("0.00015"), AtHour: 8, Cumulative: d("0.00015")}},
			},
			History: &FundingPaid{
				PaidAPR24h: decimal.NewNullDecimal(d("12.5")),
				Window24h:  FundingWindow{Complete: true, Missing: []FundingMissing{}},
				Window7d: FundingWindow{Missing: []FundingMissing{
					{ExchangeID: "okx", Side: PositionSideShort, Reason: FundingGap},
				}},
				AgainstBuckets7d: &against, Buckets7d: &buckets,
			},
		},
	}
}

func version(t *testing.T, a Arbitrage) string {
	t.Helper()
	v, err := a.ContentVersion()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A change here means a change to what a version is computed from, so that the
// same terms get another version. Where that is meant, bump offerVersionScheme.
func TestContentVersionIsPinned(t *testing.T) {
	const want = "v1:973d1d43bb157303"
	if got := version(t, pinnedOpportunity()); got != want {
		t.Errorf("ContentVersion() = %q, want %q", got, want)
	}
}

func TestContentVersionLeavesOutWhatChangesWithoutTheTerms(t *testing.T) {
	want := version(t, pinnedOpportunity())
	for name, change := range map[string]func(*Arbitrage){
		"the recompute time":            func(a *Arbitrage) { a.UpdatedAt = a.UpdatedAt.Add(2 * time.Second) },
		"the seconds until the payment": func(a *Arbitrage) { a.Funding.NextPayment.TimeUntilSecs = 1 },
		"recommended":                   func(a *Arbitrage) { a.Funding.Recommended = true },
		"the identity itself":           func(a *Arbitrage) { a.OfferKey, a.Version = "k", "v1:old" },
	} {
		a := pinnedOpportunity()
		change(&a)
		if got := version(t, a); got != want {
			t.Errorf("%s changed the version: %s, want %s", name, got, want)
		}
	}
}

func TestContentVersionChangesWithTheTerms(t *testing.T) {
	was := version(t, pinnedOpportunity())
	for name, change := range map[string]func(*Arbitrage){
		"a rate":            func(a *Arbitrage) { a.Funding.Long.FundingRate = decimal.RequireFromString("0.00006") },
		"a quote":           func(a *Arbitrage) { a.Funding.Short.Bid = decimal.RequireFromString("61021") },
		"a quote's time":    func(a *Arbitrage) { a.Funding.Short.Quote.SourceTime = a.UpdatedAt },
		"a fee":             func(a *Arbitrage) { a.Funding.Fees.NetAPRAfterFees = decimal.RequireFromString("10.74") },
		"the next payment":  func(a *Arbitrage) { a.Funding.NextPayment.At = a.Funding.NextPayment.At.Add(time.Hour) },
		"what was paid":     func(a *Arbitrage) { a.Funding.History.PaidAPR24h = decimal.NullDecimal{} },
		"the direction":     func(a *Arbitrage) { a.Funding.Long, a.Funding.Short = a.Funding.Short, a.Funding.Long },
		"the other version": func(a *Arbitrage) { a.Symbol = "ETH/USDT:USDT" },
	} {
		a := pinnedOpportunity()
		change(&a)
		if got := version(t, a); got == was {
			t.Errorf("%s did not change the version %s", name, got)
		}
	}
}

// Hashing zeroes what it leaves out, and must do so on its own copy.
func TestIdentifySetsTheKeyAndVersionAndChangesNothingElse(t *testing.T) {
	a := pinnedOpportunity()
	a.Funding.Recommended = true
	before, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	want := version(t, a)
	if err := a.Identify(); err != nil {
		t.Fatal(err)
	}
	if a.OfferKey != "funding|BTC/USDT:USDT|bybit|okx" || a.Version != want {
		t.Errorf("key %q version %q, want funding|BTC/USDT:USDT|bybit|okx and %q", a.OfferKey, a.Version, want)
	}
	a.OfferKey, a.Version = "", ""
	after, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("Identify changed the opportunity:\n%s\nwas\n%s", after, before)
	}
}

func TestKeyNamesTheStrategySymbolAndDirection(t *testing.T) {
	spread := Arbitrage{Type: ArbitrageTypeSpread, Symbol: "BTC/USDT:USDT", ExchangeA: "bybit", ExchangeB: "okx",
		Spread: &SpreadArbitrage{BuyExchangeID: "okx", SellExchangeID: "bybit"}}
	if got, want := spread.Key(), "spread|BTC/USDT:USDT|okx|bybit"; got != want {
		t.Errorf("Key() = %q, want %q", got, want)
	}
	if got := (Arbitrage{Type: ArbitrageTypeFunding, Symbol: "BTC/USDT:USDT"}).Key(); got != "" {
		t.Errorf("Key() of an opportunity with no body = %q, want none", got)
	}
}

func TestOldestQuoteAgeIsOfTheOlderQuote(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	spread := func(buy, sell time.Time) Arbitrage {
		return Arbitrage{Type: ArbitrageTypeSpread, Spread: &SpreadArbitrage{
			BuyQuote: QuoteTimes{SourceTime: buy}, SellQuote: QuoteTimes{SourceTime: sell},
		}}
	}
	for name, tc := range map[string]struct {
		a     Arbitrage
		want  time.Duration
		known bool
	}{
		"the older of the two":        {spread(now.Add(-time.Second), now.Add(-3*time.Second)), 3 * time.Second, true},
		"ahead of the clock":          {spread(now.Add(time.Second), now.Add(time.Second)), 0, true},
		"one quote without a time":    {spread(now, time.Time{}), 0, false},
		"no body of its type at all":  {Arbitrage{Type: ArbitrageTypeFunding}, 0, false},
		"the body of the other type ": {Arbitrage{Type: ArbitrageTypeFunding, Spread: &SpreadArbitrage{}}, 0, false},
	} {
		if got, known := tc.a.OldestQuoteAge(now); got != tc.want || known != tc.known {
			t.Errorf("%s: OldestQuoteAge = %s, %v; want %s, %v", name, got, known, tc.want, tc.known)
		}
	}
}

func TestOfferAbsenceOfReadsAnOfferRecordAndTheOlderForm(t *testing.T) {
	record, err := json.Marshal(OfferRecord{Offer: Offer{Schema: OfferSchemaV1, Absent: OfferGone}})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []json.RawMessage{record, json.RawMessage(`{"absent":"gone"}`)} {
		if got := OfferAbsenceOf(raw); got != OfferGone {
			t.Errorf("OfferAbsenceOf(%s) = %q, want gone", raw, got)
		}
	}
	opportunity, err := json.Marshal(pinnedOpportunity())
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]json.RawMessage{
		"nothing":       nil,
		"empty":         json.RawMessage(`{}`),
		"an offer":      opportunity,
		"not an object": json.RawMessage(`"gone"`),
		"not JSON":      json.RawMessage(`gone`),
	} {
		if got := OfferAbsenceOf(raw); got != "" {
			t.Errorf("%s: OfferAbsenceOf(%s) = %q, want none", name, raw, got)
		}
	}
}
