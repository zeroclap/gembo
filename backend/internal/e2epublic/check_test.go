package e2epublic

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	btc = "BTC/USDT:USDT"
	eth = "ETH/USDT:USDT"
)

var t0 = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

func dec(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func testSpec() Spec {
	s := DefaultSpec("bybit")
	s.Window = time.Second
	return s
}

func goodMarket(symbol string) *domain.Market {
	base, quote, settle, _ := splitPerpSymbol(symbol)
	return &domain.Market{
		ExchangeID: "bybit", Symbol: symbol, BaseAsset: base, QuoteAsset: quote, SettleAsset: settle,
		MarketType: domain.MarketTypePerpetual, Active: true,
		TradingStatus: domain.TradingStatusTrading, NativeStatus: "Trading",
		TakerFee: dec("0.0006"), MakerFee: dec("0.0001"), ContractSize: dec("1"), AmountStep: dec("0.001"),
	}
}

// goodTickerObs is a fresh, valid reading taken at `at`.
func goodTickerObs(symbol string, at time.Time) TickerObs {
	src := at.Add(-300 * time.Millisecond)
	return TickerObs{Symbol: symbol, At: at, View: TickerView{
		Ticker: domain.Ticker{
			ExchangeID: "bybit", Symbol: symbol, Bid: dec("100.1"), Ask: dec("100.2"),
			SourceTime: src, ReceivedAt: src.Add(40 * time.Millisecond),
			Change24h: decimal.NewNullDecimal(dec("-1.25")),
			BidQty:    decimal.NewNullDecimal(dec("2.5")),
			AskQty:    decimal.NewNullDecimal(dec("4")),
		},
		AgeMs: 300, Valid: true, Usable: true,
	}}
}

func goodFundingObs(symbol string, at time.Time) FundingObs {
	fetched := at.Add(-5 * time.Second)
	return FundingObs{Symbol: symbol, At: at, View: FundingView{
		FundingRate: domain.FundingRate{
			ExchangeID: "bybit", Symbol: symbol, Rate: dec("0.0001"), IntervalHours: 8,
			NextFundingTime: at.Add(3 * time.Hour), FetchedAt: fetched, UpdatedAt: fetched,
		},
		AgeMs: 5000,
	}}
}

func kinds(vs []Violation) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.Kind
	}
	return out
}

func hasKind(vs []Violation, kind string) bool {
	for _, v := range vs {
		if v.Kind == kind {
			return true
		}
	}
	return false
}

func TestCheckMarket(t *testing.T) {
	spec := testSpec()
	tests := []struct {
		name   string
		mutate func(*domain.Market)
		nilMkt bool
		want   string // expected violation kind; empty = pass
	}{
		{name: "good"},
		{name: "missing", nilMkt: true, want: KindMarketMissing},
		{name: "inactive", mutate: func(m *domain.Market) { m.Active = false }, want: KindMarketInactive},
		{name: "pre-market", mutate: func(m *domain.Market) { m.TradingStatus = domain.TradingStatusPreMarket }, want: KindMarketState},
		{name: "settling", mutate: func(m *domain.Market) { m.TradingStatus = domain.TradingStatusNotTrading }, want: KindMarketState},
		{name: "no trading status", mutate: func(m *domain.Market) { m.TradingStatus = domain.TradingStatusUnknown }, want: KindMarketState},
		{name: "spot", mutate: func(m *domain.Market) { m.MarketType = domain.MarketTypeSpot }, want: KindMarketType},
		{name: "zero contract size", mutate: func(m *domain.Market) { m.ContractSize = decimal.Zero }, want: KindContractSize},
		{name: "zero amount step", mutate: func(m *domain.Market) { m.AmountStep = decimal.Zero }, want: KindAmountStep},
		{name: "zero taker fee", mutate: func(m *domain.Market) { m.TakerFee = decimal.Zero }, want: KindFees},
		{name: "zero maker fee", mutate: func(m *domain.Market) { m.MakerFee = decimal.Zero }, want: KindFees},
		// Gate's public maker fee is a rebate on every contract: present, so valid.
		{name: "negative maker fee is a rebate", mutate: func(m *domain.Market) { m.MakerFee = dec("-0.0001") }},
		{name: "negative taker fee", mutate: func(m *domain.Market) { m.TakerFee = dec("-0.0001") }, want: KindFees},
		{name: "wrong base asset", mutate: func(m *domain.Market) { m.BaseAsset = "ETH" }, want: KindIdentity},
		{name: "wrong exchange", mutate: func(m *domain.Market) { m.ExchangeID = "okx" }, want: KindIdentity},
		{name: "wrong symbol", mutate: func(m *domain.Market) { m.Symbol = eth }, want: KindIdentity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := goodMarket(btc)
			if tt.mutate != nil {
				tt.mutate(m)
			}
			if tt.nilMkt {
				m = nil
			}
			vs := CheckMarket(spec, btc, m)
			if tt.want == "" {
				if len(vs) != 0 {
					t.Fatalf("want pass, got %v", vs)
				}
				return
			}
			if !hasKind(vs, tt.want) {
				t.Fatalf("want kind %q, got %v", tt.want, kinds(vs))
			}
		})
	}
}

func TestCheckTicker(t *testing.T) {
	spec := testSpec()
	tests := []struct {
		name   string
		mutate func(*TickerObs)
		want   string // expected violation kind; empty = pass
	}{
		{name: "good"},
		{name: "zero bid", mutate: func(o *TickerObs) {
			o.View.Bid = decimal.Zero
			o.View.Valid, o.View.Usable = false, false
		}, want: KindBidNotPositive},
		{name: "zero ask", mutate: func(o *TickerObs) {
			o.View.Ask = decimal.Zero
			o.View.Valid, o.View.Usable = false, false
		}, want: KindAskNotPositive},
		{name: "crossed", mutate: func(o *TickerObs) {
			o.View.Bid, o.View.Ask = dec("101"), dec("100")
			o.View.Valid, o.View.Usable = false, false
		}, want: KindCrossed},
		{name: "locked", mutate: func(o *TickerObs) {
			o.View.Bid, o.View.Ask = dec("100"), dec("100")
			o.View.Valid, o.View.Usable = false, false
		}, want: KindCrossed},
		{name: "no source time", mutate: func(o *TickerObs) {
			o.View.SourceTime = time.Time{}
			o.View.Valid, o.View.Usable = false, false
		}, want: KindNoSourceTime},
		{name: "source time in future", mutate: func(o *TickerObs) {
			o.View.SourceTime = o.At.Add(time.Minute)
			o.View.Valid, o.View.Usable = false, false
		}, want: KindSourceFuture},
		{name: "stale feed", mutate: func(o *TickerObs) {
			o.View.SourceTime = o.At.Add(-5 * time.Minute)
			o.View.Stale, o.View.Usable = true, false
		}, want: KindStale},
		{name: "wrong symbol", mutate: func(o *TickerObs) { o.View.Symbol = eth }, want: KindIdentity},
		{name: "wrong exchange", mutate: func(o *TickerObs) { o.View.ExchangeID = "okx" }, want: KindIdentity},
		{name: "api calls a stale quote fresh", mutate: func(o *TickerObs) {
			o.View.SourceTime = o.At.Add(-5 * time.Minute)
			o.View.Stale, o.View.Usable = false, true // API lies
		}, want: KindFlagMismatch},
		{name: "api calls a zero bid valid", mutate: func(o *TickerObs) {
			o.View.Bid = decimal.Zero // flags left valid/usable
		}, want: KindFlagMismatch},
		{name: "api refuses a good quote", mutate: func(o *TickerObs) {
			o.View.Valid, o.View.Usable = false, false
		}, want: KindFlagMismatch},
		// A ticker whose price stream has not reported yet has none.
		{name: "no change_24h on one reading", mutate: func(o *TickerObs) {
			o.View.Change24h = decimal.NullDecimal{}
		}},
		{name: "change_24h on the baseline's other unit", mutate: func(o *TickerObs) {
			o.View.Change24h = decimal.NewNullDecimal(dec("370.1"))
		}, want: KindChangeBounds},
		{name: "change_24h implausibly negative", mutate: func(o *TickerObs) {
			o.View.Change24h = decimal.NewNullDecimal(dec("-50.5"))
		}, want: KindChangeBounds},
		{name: "no bid size", mutate: func(o *TickerObs) {
			o.View.BidQty = decimal.NullDecimal{}
		}, want: KindSizeMissing},
		{name: "zero ask size", mutate: func(o *TickerObs) {
			o.View.AskQty = decimal.NewNullDecimal(decimal.Zero)
		}, want: KindSizeMissing},
		// 2.5 BTC served as the 25,000 Gate contracts it is, at 47,800.
		{name: "size in contracts", mutate: func(o *TickerObs) {
			o.View.BidQty = decimal.NewNullDecimal(dec("25000"))
			o.View.Bid, o.View.Ask = dec("47800"), dec("47801")
		}, want: KindSizeBounds},
		{name: "size worth nothing", mutate: func(o *TickerObs) {
			o.View.AskQty = decimal.NewNullDecimal(dec("0.000001"))
		}, want: KindSizeBounds},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := goodTickerObs(btc, t0)
			if tt.mutate != nil {
				tt.mutate(&o)
			}
			vs := CheckTicker(spec, o)
			if tt.want == "" {
				if len(vs) != 0 {
					t.Fatalf("want pass, got %v", vs)
				}
				return
			}
			if !hasKind(vs, tt.want) {
				t.Fatalf("want kind %q, got %v", tt.want, kinds(vs))
			}
		})
	}
}

func TestCheckTickerStaleBoundaryDoesNotFlapFlags(t *testing.T) {
	spec := testSpec()
	// Age is 200 ms past the threshold by our clock; the API sampled its clock
	// slightly earlier and says "not stale yet". That is clock skew between two
	// reads, not an API bug.
	o := goodTickerObs(btc, t0)
	o.View.SourceTime = o.At.Add(-spec.MaxTickerAge - 200*time.Millisecond)
	o.View.Stale, o.View.Usable = false, true

	vs := CheckTicker(spec, o)

	if !hasKind(vs, KindStale) {
		t.Fatalf("want the ticker reported stale, got %v", kinds(vs))
	}
	if hasKind(vs, KindFlagMismatch) {
		t.Fatalf("boundary sampling must not raise %s: %v", KindFlagMismatch, vs)
	}
}

func TestCheckFunding(t *testing.T) {
	spec := testSpec()
	tests := []struct {
		name   string
		mutate func(*FundingObs)
		want   string
	}{
		{name: "good"},
		{name: "unknown interval", mutate: func(o *FundingObs) { o.View.IntervalHours = 0 }, want: KindIntervalUnknown},
		{name: "unknown next time", mutate: func(o *FundingObs) { o.View.NextFundingTime = time.Time{} }, want: KindNextTimeMissing},
		{name: "next time before fetch", mutate: func(o *FundingObs) {
			o.View.NextFundingTime = o.View.FetchedAt.Add(-time.Minute)
		}, want: KindNextTimePast},
		{name: "next time beyond interval", mutate: func(o *FundingObs) {
			o.View.NextFundingTime = o.View.FetchedAt.Add(20 * time.Hour)
		}, want: KindNextBeyond},
		{name: "stale fetch", mutate: func(o *FundingObs) {
			o.View.FetchedAt = o.At.Add(-10 * time.Minute)
			o.View.NextFundingTime = o.At.Add(time.Hour)
		}, want: KindFundingStale},
		{name: "fetched in the future", mutate: func(o *FundingObs) {
			o.View.FetchedAt = o.At.Add(time.Hour)
		}, want: KindFundingFuture},
		{name: "rate unit corruption", mutate: func(o *FundingObs) { o.View.Rate = dec("4") }, want: KindRateOutOfBounds},
		{name: "wrong symbol", mutate: func(o *FundingObs) { o.View.Symbol = eth }, want: KindIdentity},
		{name: "legacy row without fetched_at uses updated_at", mutate: func(o *FundingObs) {
			o.View.FetchedAt = time.Time{}
		}},
		{name: "no fetch time at all", mutate: func(o *FundingObs) {
			o.View.FetchedAt, o.View.UpdatedAt = time.Time{}, time.Time{}
		}, want: KindFundingStale},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := goodFundingObs(btc, t0)
			if tt.mutate != nil {
				tt.mutate(&o)
			}
			vs := CheckFunding(spec, o)
			if tt.want == "" {
				if len(vs) != 0 {
					t.Fatalf("want pass, got %v", vs)
				}
				return
			}
			if !hasKind(vs, tt.want) {
				t.Fatalf("want kind %q, got %v", tt.want, kinds(vs))
			}
		})
	}
}

// A run that straddles a funding timestamp sees a row whose next funding time
// passed seconds ago but which was fetched before it. That is poll lag inside
// the staleness allowance, not a data fault.
func TestCheckFundingNextTimeJustPassedAfterFetchIsFine(t *testing.T) {
	spec := testSpec()
	o := goodFundingObs(btc, t0)
	o.View.FetchedAt = t0.Add(-40 * time.Second)
	o.View.UpdatedAt = o.View.FetchedAt
	o.View.NextFundingTime = t0.Add(-10 * time.Second) // passed, but after the fetch

	if vs := CheckFunding(spec, o); len(vs) != 0 {
		t.Fatalf("want pass, got %v", vs)
	}
}

func TestTotalsClassification(t *testing.T) {
	spec := testSpec()
	var tot Totals
	good := goodTickerObs(btc, t0).View.Ticker
	stale := good
	stale.SourceTime = t0.Add(-time.Hour)
	zero := good
	zero.Bid = decimal.Zero

	for _, tk := range []domain.Ticker{good, stale, zero} {
		tot.classifyTicker(spec, tk, t0)
	}
	if tot.Tickers != 3 || tot.TickersValid != 1 || tot.TickersStale != 1 || tot.TickersInvalid != 1 {
		t.Fatalf("totals = %+v", tot)
	}
	// The ages are those of the fresh and the stale ticker, not the invalid one.
	if want := []time.Duration{300 * time.Millisecond, time.Hour}; !slices.Equal(tot.TickerAges, want) {
		t.Errorf("ages = %v, want %v", tot.TickerAges, want)
	}
	if want := map[string]int{KindBidNotPositive: 1}; !maps.Equal(tot.TickerFaults, want) {
		t.Errorf("faults = %v, want %v", tot.TickerFaults, want)
	}

	var out strings.Builder
	Report{Spec: spec, Totals: tot}.WriteSummary(&out)
	for _, line := range []string{
		"ticker age at that reading (2 valid or stale) p50=300ms p90=3600000ms p95=3600000ms p99=3600000ms max=3600000ms",
		"invalid tickers by fault: bid_not_positive=1",
	} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("summary lacks %q:\n%s", line, out.String())
		}
	}

	known := goodFundingObs(btc, t0).View.FundingRate
	unknown := known
	unknown.IntervalHours = 0
	half := known
	half.NextFundingTime = time.Time{}

	perp := &domain.Market{MarketType: domain.MarketTypePerpetual, Active: true}
	if v := tot.classifyFunding(known, perp); v != nil {
		t.Fatalf("known row flagged: %v", v)
	}
	if v := tot.classifyFunding(unknown, perp); v != nil {
		t.Fatalf("explicitly unknown interval must be allowed outside required symbols: %v", v)
	}
	v := tot.classifyFunding(half, perp)
	if v == nil || v.Kind != KindHalfKnown || !strings.Contains(v.Detail, "8h") {
		t.Fatalf("half-known row must be flagged, got %v", v)
	}
	if tot.Funding != 3 || tot.FundingKnown != 1 || tot.FundingUnknown != 1 || tot.FundingHalfKnown != 1 {
		t.Fatalf("totals = %+v", tot)
	}
}

func TestUnknownIntervalsAreSplitByMarket(t *testing.T) {
	unknown := goodFundingObs(btc, t0).View.FundingRate
	unknown.IntervalHours = 0

	var tot Totals
	for _, market := range []*domain.Market{
		{MarketType: domain.MarketTypePerpetual, Active: true},
		{MarketType: domain.MarketTypePerpetual, Active: false},
		{MarketType: domain.MarketTypeFutures, Active: true},
		nil,
		nil,
	} {
		tot.classifyFunding(unknown, market)
	}
	if tot.FundingUnknown != 5 || tot.FundingUnknownActive != 1 || tot.FundingUnknownUnlisted != 2 ||
		len(tot.UnknownActiveSymbols) != 1 || tot.UnknownActiveSymbols[0] != btc {
		t.Fatalf("totals = %+v", tot)
	}

	for range maxExamples + 3 {
		tot.classifyFunding(unknown, &domain.Market{MarketType: domain.MarketTypePerpetual, Active: true})
	}
	if len(tot.UnknownActiveSymbols) != maxExamples {
		t.Errorf("examples = %d, want %d", len(tot.UnknownActiveSymbols), maxExamples)
	}

	var out strings.Builder
	Report{Spec: testSpec(), Totals: tot}.WriteSummary(&out)
	want := "unknown_interval by market: active_perpetual=9, e.g. " + btc
	if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "dated_or_inactive=2 unlisted=2") {
		t.Errorf("summary does not split the unknown rows:\n%s", out.String())
	}
}
