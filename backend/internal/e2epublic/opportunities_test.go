package e2epublic

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// The books of the rows below: the long (buy) venue quotes 100.0 / 100.1 and the
// short (sell) venue 100.3 / 100.4. Both midpoints, of the prices going in
// (100.3, 100.1) and of the prices coming out (100.4, 100.0), are 100.2, so the
// entry spread is 0.2 / 100.2 and the exit spread twice that.
const (
	rowEntry = "0.199600798403"  // 0.2 / 100.2 * 100
	rowExit  = "0.399201596806"  // 0.4 / 100.2 * 100
	rowRT    = "-0.199600798403" // entry less exit
)

func nul(s string) decimal.NullDecimal { return decimal.NewNullDecimal(dec(s)) }

// goodFunding is a funding opportunity between a (long) and b (short) whose
// figures are the ones their quotes give.
func goodFunding(symbol, a, b string) domain.Arbitrage {
	return domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding, Symbol: symbol, ExchangeA: a, ExchangeB: b,
		Funding: &domain.FundingArbitrage{
			Long:  domain.ArbitrageLeg{ExchangeID: a, Bid: dec("100.0"), Ask: dec("100.1")},
			Short: domain.ArbitrageLeg{ExchangeID: b, Bid: dec("100.3"), Ask: dec("100.4")},

			OpenSpread:       dec(rowEntry),
			ExitSpread:       nul(rowExit),
			BookRoundTripPct: nul(rowRT),
		},
	}
}

// goodSpread is the same for a spread opportunity: buy on a, sell on b.
func goodSpread(symbol, a, b string) domain.Arbitrage {
	return domain.Arbitrage{
		Type: domain.ArbitrageTypeSpread, Symbol: symbol, ExchangeA: a, ExchangeB: b,
		Spread: &domain.SpreadArbitrage{
			BuyExchangeID: a, SellExchangeID: b,
			BuyBid: dec("100.0"), BuyAsk: dec("100.1"), SellBid: dec("100.3"), SellAsk: dec("100.4"),

			SpreadPct:        dec(rowEntry),
			ExitSpreadPct:    nul(rowExit),
			BookRoundTripPct: nul(rowRT),
		},
	}
}

// fields point at the parts of an opportunity the checks read, whichever its
// kind, so that one table of faults serves both.
type fields struct {
	longVenue, shortVenue *string
	longBid, longAsk      *decimal.Decimal
	shortBid, shortAsk    *decimal.Decimal
	entry                 *decimal.Decimal
	exit, roundTrip       *decimal.NullDecimal
}

func fieldsOf(op *domain.Arbitrage) fields {
	if f := op.Funding; f != nil {
		return fields{&f.Long.ExchangeID, &f.Short.ExchangeID, &f.Long.Bid, &f.Long.Ask, &f.Short.Bid, &f.Short.Ask,
			&f.OpenSpread, &f.ExitSpread, &f.BookRoundTripPct}
	}
	s := op.Spread
	return fields{&s.BuyExchangeID, &s.SellExchangeID, &s.BuyBid, &s.BuyAsk, &s.SellBid, &s.SellAsk,
		&s.SpreadPct, &s.ExitSpreadPct, &s.BookRoundTripPct}
}

func kindsOf(vs []Violation) []string {
	var out []string
	for _, v := range vs {
		out = append(out, v.Kind)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestCheckOpportunityPassesWhatTheQuotesGive(t *testing.T) {
	for _, op := range []domain.Arbitrage{goodFunding(btc, "bybit", "okx"), goodSpread(btc, "bybit", "okx")} {
		if vs := CheckOpportunity(op); len(vs) != 0 {
			t.Errorf("%s: %v", op.Type, vs)
		}
	}
}

// Each fault is reported under its own kind and no other, for both kinds of
// opportunity: a check that fired for the wrong reason would not say what broke.
func TestCheckOpportunityNamesEachFault(t *testing.T) {
	entryOverMid := dec(rowEntry)
	tests := []struct {
		name   string
		mutate func(f fields)
		want   []string
	}{
		{"consistent", func(fields) {}, nil},
		{"exit equal to entry", func(f fields) {
			*f.exit, *f.roundTrip = decimal.NewNullDecimal(entryOverMid), nul("0")
		}, []string{KindExitNotWider, KindExitSpread}},
		{"exit below entry", func(f fields) {
			*f.exit, *f.roundTrip = nul("0.1"), nul("0.099600798403")
		}, []string{KindExitNotWider, KindExitSpread}},
		{"exit not served", func(f fields) {
			*f.exit, *f.roundTrip = decimal.NullDecimal{}, decimal.NullDecimal{}
		}, []string{KindExitSpreadMissing, KindBookRTMissing}},
		{"exit not served but a round trip is", func(f fields) {
			*f.exit = decimal.NullDecimal{}
		}, []string{KindExitSpreadMissing}},
		{"round trip not served", func(f fields) { *f.roundTrip = decimal.NullDecimal{} }, []string{KindBookRTMissing}},
		{"round trip is not entry less exit", func(f fields) { *f.roundTrip = nul("0.1") }, []string{KindBookRT}},
		{"exit is not what the quotes give", func(f fields) {
			*f.exit, *f.roundTrip = nul("0.5"), nul("-0.300399201597")
		}, []string{KindExitSpread}},
		{"entry is not what the quotes give", func(f fields) {
			*f.entry, *f.roundTrip = dec("0.1"), nul("-0.299201596806")
		}, []string{KindEntrySpread}},
		{"entry is off by a hair", func(f fields) {
			*f.entry, *f.roundTrip = dec("0.1996007985"), nul("-0.199600798306")
		}, nil},
		{"a crossed book", func(f fields) { *f.longBid = dec("100.2") }, []string{KindOpportunityQuote}},
		{"a zero bid", func(f fields) { *f.shortBid = decimal.Zero }, []string{KindOpportunityQuote}},
		{"a locked book", func(f fields) { *f.shortAsk = *f.shortBid }, []string{KindOpportunityQuote}},
		{"a leg of another venue", func(f fields) { *f.shortVenue = "gate" }, []string{KindOpportunityMalformed}},
	}
	for _, kind := range []string{"funding", "spread"} {
		for _, tt := range tests {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				op := goodFunding(btc, "bybit", "okx")
				if kind == "spread" {
					op = goodSpread(btc, "bybit", "okx")
				}
				tt.mutate(fieldsOf(&op))

				vs := CheckOpportunity(op)

				want := slices.Clone(tt.want)
				slices.Sort(want)
				if got := kindsOf(vs); !slices.Equal(got, want) {
					t.Fatalf("kinds = %v, want %v\n%v", got, want, vs)
				}
				for _, v := range vs {
					if v.Area != AreaOpportunities || v.Symbol != btc || !strings.Contains(v.Detail, "bybit/okx") {
						t.Errorf("violation %+v should say where it is", v)
					}
				}
			})
		}
	}
}

func TestCheckOpportunityRefusesWhatIsNotOne(t *testing.T) {
	notBefore := goodFunding(btc, "okx", "bybit")
	noBody := goodFunding(btc, "bybit", "okx")
	noBody.Funding = nil
	noSpread := goodSpread(btc, "bybit", "okx")
	noSpread.Spread = nil
	unknown := goodFunding(btc, "bybit", "okx")
	unknown.Type = "basis"

	for name, op := range map[string]domain.Arbitrage{
		"exchanges out of order": notBefore, "no funding body": noBody, "no spread body": noSpread, "an unknown type": unknown,
	} {
		t.Run(name, func(t *testing.T) {
			vs := CheckOpportunity(op)
			if got := kindsOf(vs); !slices.Equal(got, []string{KindOpportunityMalformed}) {
				t.Fatalf("kinds = %v, want only %s: %v", got, KindOpportunityMalformed, vs)
			}
		})
	}
}

func testOpportunitySpec() OpportunitySpec {
	s := DefaultOpportunitySpec([]string{"okx", "bybit", "gate"})
	s.Symbols = []string{btc, eth}
	s.MaxQuoteLag = 0 // what a row says of its quotes' times is tested apart
	return s
}

// servedBy returns the opportunities a worker would store for the spec: one of
// each kind for each pair and symbol, all consistent.
func servedBy(spec OpportunitySpec) []domain.Arbitrage {
	var rows []domain.Arbitrage
	for _, key := range spec.expectedOpportunities() {
		if key.kind == domain.ArbitrageTypeFunding {
			rows = append(rows, goodFunding(key.symbol, key.a, key.b))
		} else {
			rows = append(rows, goodSpread(key.symbol, key.a, key.b))
		}
	}
	return rows
}

func TestExpectedOpportunitiesArePairsSymbolsAndKinds(t *testing.T) {
	spec := testOpportunitySpec()

	keys := spec.expectedOpportunities()

	// 3 pairs of 3 venues, 2 symbols, 2 kinds.
	if len(keys) != 12 {
		t.Fatalf("%d expected opportunities, want 12: %v", len(keys), keys)
	}
	for _, key := range keys {
		if key.a >= key.b {
			t.Errorf("%s: venues must be in the store's order", key)
		}
	}
	if keys[0].String() != "funding BTC/USDT:USDT bybit/gate" {
		t.Errorf("first = %q", keys[0])
	}
	if spec.Exchanges[0] != "okx" {
		t.Error("the spec's own order must not be disturbed")
	}
}

func TestEvaluateOpportunitiesPassesWhenEveryPairIsServed(t *testing.T) {
	spec := testOpportunitySpec()

	rep := EvaluateOpportunities(spec, OpportunityData{Rows: servedBy(spec), Polls: 9})

	if !rep.Passed() {
		t.Fatalf("violations: %v", rep.Violations)
	}
	if rep.Rows != 12 || rep.Polls != 9 || len(rep.Evidence) != 4 {
		t.Errorf("rows=%d polls=%d evidence=%d, want 12, 9 and one line per symbol and kind", rep.Rows, rep.Polls, len(rep.Evidence))
	}
	for _, ev := range rep.Evidence {
		if !ev.OK || ev.Expected != 3 || ev.Served != 3 {
			t.Errorf("%+v, want 3 of 3", ev)
		}
		if !ev.MinRT.Valid || !ev.MinRT.Decimal.Equal(dec(rowRT)) || !ev.MaxRT.Decimal.Equal(dec(rowRT)) {
			t.Errorf("round trip range = %v..%v, want %s", ev.MinRT, ev.MaxRT, rowRT)
		}
	}
}

func TestEvaluateOpportunitiesNamesAPairThatIsNotServed(t *testing.T) {
	spec := testOpportunitySpec()
	var rows []domain.Arbitrage
	for _, op := range servedBy(spec) {
		if op.Type == domain.ArbitrageTypeSpread && op.Symbol == eth && op.ExchangeA == "bybit" && op.ExchangeB == "okx" {
			continue
		}
		rows = append(rows, op)
	}

	rep := EvaluateOpportunities(spec, OpportunityData{Rows: rows})

	if len(rep.Violations) != 1 {
		t.Fatalf("violations = %v, want the one pair", rep.Violations)
	}
	v := rep.Violations[0]
	if v.Kind != KindOpportunityMissing || v.Symbol != eth || !strings.Contains(v.Detail, "spread") || !strings.Contains(v.Detail, "bybit and okx") {
		t.Errorf("violation = %+v, want the missing spread pair named", v)
	}
	for _, ev := range rep.Evidence {
		wrong := ev.Symbol == eth && ev.Kind == domain.ArbitrageTypeSpread
		if ev.OK == wrong {
			t.Errorf("%s %s: ok = %v", ev.Symbol, ev.Kind, ev.OK)
		}
		if wrong && ev.Served != 2 {
			t.Errorf("served = %d, want 2 of 3", ev.Served)
		}
	}
}

// Every row of the lists is checked, whatever its symbol, which is where the
// figures of the markets nobody required get their coverage.
func TestEvaluateOpportunitiesChecksRowsOfOtherSymbolsToo(t *testing.T) {
	spec := testOpportunitySpec()
	other := goodSpread("SOL/USDT:USDT", "bybit", "okx")
	*fieldsOf(&other).exit = nul("0.1")
	rows := append(servedBy(spec), other)

	rep := EvaluateOpportunities(spec, OpportunityData{Rows: rows})

	if rep.Passed() {
		t.Fatal("a wrong row of any symbol must fail the run")
	}
	for _, v := range rep.Violations {
		if v.Symbol != "SOL/USDT:USDT" {
			t.Errorf("violation %+v is not about the row that was wrong", v)
		}
	}
	for _, ev := range rep.Evidence {
		if !ev.OK {
			t.Errorf("%s %s is required and fine, but marked as failing", ev.Symbol, ev.Kind)
		}
	}
}

// What a poll found wrong stays found when the final read is right: a row can
// be wrong for one recompute and not the next.
func TestEvaluateOpportunitiesKeepsWhatThePollsFound(t *testing.T) {
	spec := testOpportunitySpec()
	bad := goodFunding(btc, "bybit", "okx")
	*fieldsOf(&bad).roundTrip = nul("0.3")
	faults := []OpportunityFault{}
	for _, v := range CheckOpportunity(bad) {
		faults = append(faults, OpportunityFault{Kind: bad.Type, Violation: v})
	}

	rep := EvaluateOpportunities(spec, OpportunityData{Rows: servedBy(spec), Faults: faults})

	if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindBookRT}) {
		t.Fatalf("kinds = %v, want the fault the poll saw", got)
	}
	for _, ev := range rep.Evidence {
		wrong := ev.Symbol == btc && ev.Kind == domain.ArbitrageTypeFunding
		if ev.OK == wrong {
			t.Errorf("%s %s: ok = %v", ev.Symbol, ev.Kind, ev.OK)
		}
	}
}

// A list that could not be read says so once: it must not also report every
// pair as missing, which would bury the reason.
func TestEvaluateOpportunitiesReportsAListItCouldNotRead(t *testing.T) {
	spec := testOpportunitySpec()
	data := OpportunityData{
		ListErr: "spread list: timeout",
		Extra:   []Violation{violation(AreaStack, "", KindAPIError, "%v", errors.New("timeout"))},
	}

	rep := EvaluateOpportunities(spec, data)

	if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindAPIError}) {
		t.Fatalf("kinds = %v, want only the failed request", got)
	}
	for _, ev := range rep.Evidence {
		if ev.OK {
			t.Errorf("%s %s cannot be ok when the list was not read", ev.Symbol, ev.Kind)
		}
	}
}

func TestEvaluateOpportunitiesFailsOnAProcessThatExited(t *testing.T) {
	spec := testOpportunitySpec()
	exit := violation(AreaStack, "", KindProcessExited, "arbitrage-worker exited: exit status 1")

	t.Run("after it served everything", func(t *testing.T) {
		rep := EvaluateOpportunities(spec, OpportunityData{Rows: servedBy(spec), Extra: []Violation{exit}})

		if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindProcessExited}) {
			t.Fatalf("kinds = %v, want only the exit", got)
		}
	})

	// With nothing read the exit is the finding: the pairs it kept from being
	// served would bury it, so they are not listed.
	t.Run("before it served anything", func(t *testing.T) {
		rep := EvaluateOpportunities(spec, OpportunityData{Extra: []Violation{exit}})

		if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindProcessExited}) {
			t.Fatalf("kinds = %v, want only the exit: %v", got, rep.Violations)
		}
		for _, ev := range rep.Evidence {
			if ev.OK {
				t.Errorf("%s %s cannot be ok when a process died", ev.Symbol, ev.Kind)
			}
		}
	})
}

func TestOpportunitySpecValidate(t *testing.T) {
	good := testOpportunitySpec()
	if err := good.Validate(); err != nil {
		t.Fatalf("a good spec: %v", err)
	}
	tests := map[string]func(s *OpportunitySpec){
		"one exchange":         func(s *OpportunitySpec) { s.Exchanges = []string{"bybit"} },
		"a repeated one":       func(s *OpportunitySpec) { s.Exchanges = []string{"bybit", "bybit"} },
		"an empty one":         func(s *OpportunitySpec) { s.Exchanges = []string{"bybit", ""} },
		"no symbols":           func(s *OpportunitySpec) { s.Symbols = nil },
		"a bad symbol":         func(s *OpportunitySpec) { s.Symbols = []string{"BTCUSDT"} },
		"no window":            func(s *OpportunitySpec) { s.Window = 0 },
		"no poll":              func(s *OpportunitySpec) { s.PollInterval = 0 },
		"no ticker age":        func(s *OpportunitySpec) { s.MaxTickerAge = 0 },
		"a negative skew":      func(s *OpportunitySpec) { s.MaxFutureSkew = -time.Second },
		"no funding age":       func(s *OpportunitySpec) { s.MaxFundingAge = 0 },
		"nothing to pair":      func(s *OpportunitySpec) { s.Exchanges = nil },
		"a negative poll":      func(s *OpportunitySpec) { s.PollInterval = -time.Second },
		"a negative quote lag": func(s *OpportunitySpec) { s.MaxQuoteLag = -time.Second },
		"a quote lag with no changes to see": func(s *OpportunitySpec) {
			s.MaxQuoteLag, s.MinQuoteChanges = time.Second, 0
		},
		"a poll too slow to tell": func(s *OpportunitySpec) {
			s.MaxQuoteLag, s.MinQuoteChanges, s.PollInterval = 500*time.Millisecond, 10, 300*time.Millisecond
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			s := testOpportunitySpec()
			mutate(&s)
			if err := s.Validate(); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestOpportunitySpecPolicyIsTheOneItWasGiven(t *testing.T) {
	s := testOpportunitySpec()
	s.MaxTickerAge, s.MaxFundingAge, s.MaxFutureSkew = 3*time.Second, 4*time.Minute, time.Second

	p := s.Policy()

	if p.MaxTickerAge != 3*time.Second || p.MaxFundingAge != 4*time.Minute || p.MaxFutureSkew != time.Second {
		t.Fatalf("policy = %+v", p)
	}
}

// quoteSpec is a spec that judges how far behind the collector the quotes are.
func quoteSpec() OpportunitySpec {
	s := testOpportunitySpec()
	s.MaxQuoteLag, s.MinQuoteChanges = 500*time.Millisecond, 5
	return s
}

func lags(ms ...int) []time.Duration {
	var out []time.Duration
	for _, m := range ms {
		out = append(out, time.Duration(m)*time.Millisecond)
	}
	return out
}

func TestQuoteLagOfIsThePercentilesOfWhatWasSeen(t *testing.T) {
	if got := quoteLagOf(nil); got != (QuoteLagEvidence{}) {
		t.Errorf("of nothing = %+v", got)
	}
	var ms []int
	for i := 1; i <= 100; i++ {
		ms = append(ms, i*10)
	}
	got := quoteLagOf(lags(ms...))
	if got.Samples != 100 || got.P50 != 500*time.Millisecond || got.P95 != 950*time.Millisecond || got.Max != time.Second {
		t.Errorf("of 10 ms to 1 s = %+v, want 100 samples, p50 500 ms, p95 950 ms, max 1 s", got)
	}
	in := lags(300, 100, 200)
	quoteLagOf(in)
	if in[0] != 300*time.Millisecond {
		t.Error("the observations were sorted in place")
	}
}

func TestEvaluateOpportunitiesJudgesHowFarBehindTheCollectorTheQuotesAre(t *testing.T) {
	spec := quoteSpec()
	data := func(ms ...int) OpportunityData {
		return OpportunityData{Rows: servedBy(spec), Polls: 9, QuoteLags: lags(ms...), QuoteChanges: 40}
	}

	t.Run("quick changes pass", func(t *testing.T) {
		rep := EvaluateOpportunities(spec, data(40, 60, 80, 120, 200, 90))
		if !rep.Passed() {
			t.Fatalf("violations: %v", rep.Violations)
		}
		if rep.QuoteLag.Samples != 6 || rep.QuoteLag.Max != 200*time.Millisecond || rep.QuoteChanges != 40 {
			t.Errorf("evidence = %+v after %d changes", rep.QuoteLag, rep.QuoteChanges)
		}
	})

	t.Run("a slow tail fails at the 95th percentile", func(t *testing.T) {
		slow := make([]int, 0, 100)
		for range 90 {
			slow = append(slow, 50)
		}
		for range 10 {
			slow = append(slow, 1800) // a worker that serves what it gathered two seconds ago
		}
		rep := EvaluateOpportunities(spec, data(slow...))
		if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindQuoteLag}) {
			t.Fatalf("kinds = %v, want only %s: %v", got, KindQuoteLag, rep.Violations)
		}
		if msg := rep.Violations[0].Detail; !strings.Contains(msg, "1.8s") || !strings.Contains(msg, "500ms") {
			t.Errorf("the violation does not say how far behind the quotes were and what the limit is: %s", msg)
		}
	})

	t.Run("one slow change in a hundred does not", func(t *testing.T) {
		mixed := make([]int, 0, 100)
		for range 99 {
			mixed = append(mixed, 100)
		}
		mixed = append(mixed, 3000)
		if rep := EvaluateOpportunities(spec, data(mixed...)); !rep.Passed() {
			t.Fatalf("violations: %v", rep.Violations)
		}
	})

	t.Run("too few changes say nothing", func(t *testing.T) {
		d := data(40, 60, 80, 120, 200, 90)
		d.QuoteChanges = 2 // quotes that hardly moved are quotes that are never behind
		rep := EvaluateOpportunities(spec, d)
		if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindQuoteLagUnmeasured}) {
			t.Fatalf("kinds = %v, want only %s: %v", got, KindQuoteLagUnmeasured, rep.Violations)
		}
	})

	t.Run("none were seen", func(t *testing.T) {
		d := data()
		d.QuoteChanges = 0
		rep := EvaluateOpportunities(spec, d)
		if got := kindsOf(rep.Violations); !slices.Equal(got, []string{KindQuoteLagUnmeasured}) {
			t.Fatalf("kinds = %v, want only %s: %v", got, KindQuoteLagUnmeasured, rep.Violations)
		}
	})

	t.Run("a run that does not ask is not judged", func(t *testing.T) {
		off := spec
		off.MaxQuoteLag = 0
		d := data(5000, 6000)
		rep := EvaluateOpportunities(off, d)
		if !rep.Passed() {
			t.Fatalf("violations: %v", rep.Violations)
		}
	})

	t.Run("a process that died is the finding, not the lag", func(t *testing.T) {
		d := data()
		d.QuoteChanges = 0
		d.Extra = []Violation{violation(AreaStack, "", KindProcessExited, "arbitrage-worker exited")}
		rep := EvaluateOpportunities(spec, d)
		for _, v := range rep.Violations {
			if v.Kind == KindQuoteLagUnmeasured || v.Kind == KindQuoteLag {
				t.Errorf("a dead process is also reported as %s", v.Kind)
			}
		}
	})
}

func TestTheReportSaysHowFarBehindTheQuotesWere(t *testing.T) {
	spec := quoteSpec()
	rep := EvaluateOpportunities(spec, OpportunityData{Rows: servedBy(spec), QuoteLags: lags(40, 60, 80, 120, 200, 90), QuoteChanges: 12})
	var out strings.Builder
	rep.WriteSummary(&out)
	if !strings.Contains(out.String(), "readings=6 changes=12 p50=80ms p95=120ms max=200ms limit=500ms") {
		t.Errorf("the summary lacks the lag line:\n%s", out.String())
	}

	spec.MaxQuoteLag = 0
	out.Reset()
	EvaluateOpportunities(spec, OpportunityData{Rows: servedBy(spec)}).WriteSummary(&out)
	if strings.Contains(out.String(), "quote lag") {
		t.Errorf("a run that does not look reports it:\n%s", out.String())
	}
}
