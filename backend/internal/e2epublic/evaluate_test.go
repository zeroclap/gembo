package e2epublic

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// goodData is a clean run: both required symbols have a market, plenty of
// valid distinct tickers, and a known funding rate, and the readback agrees.
func goodData(spec Spec) Data {
	d := Data{
		Markets:      map[string]*domain.Market{},
		Tickers:      map[string][]TickerObs{},
		TickerMisses: map[string]int{},
		Funding:      map[string][]FundingObs{},
		FundingMiss:  map[string]int{},
		Polls:        40,
		History:      HistoryData{Symbols: map[string]HistoryObs{}},
		Stored: StoredHistory{
			Symbols: map[string]StoredObs{},
			Status: &HistoryStatusView{Reported: true, FundingHistoryStatus: domain.FundingHistoryStatus{
				ExchangeID: spec.Exchange, Tracked: 2, Complete: 2,
			}},
		},
		Totals: Totals{Markets: 2, Tickers: 2, TickersValid: 2, Funding: 2, FundingKnown: 2},
	}
	for _, sym := range spec.Symbols {
		d.Markets[sym] = goodMarket(sym)
		for i := 0; i < 8; i++ {
			at := t0.Add(time.Duration(i) * 250 * time.Millisecond)
			d.Tickers[sym] = append(d.Tickers[sym], goodTickerObs(sym, at))
		}
		d.Funding[sym] = []FundingObs{goodFundingObs(sym, t0)}
		d.History.Symbols[sym] = goodHistory(spec, sym)
		d.Stored.Symbols[sym] = goodStored(spec, sym)
		for _, kind := range []string{"market", "ticker", "funding"} {
			d.Readback = append(d.Readback, ReadbackResult{Kind: kind, Symbol: sym, Attempts: 1, Equal: true})
		}
	}
	return d
}

func TestEvaluatePassesCleanRun(t *testing.T) {
	spec := testSpec()
	rep := Evaluate(spec, goodData(spec))

	if !rep.Passed() {
		t.Fatalf("want pass, got %+v", rep.Violations)
	}
	if got := rep.Tickers[0].Valid; got != 8 {
		t.Errorf("valid distinct = %d, want 8", got)
	}
	if rep.Tickers[0].AgeAtAPI.Max != 300*time.Millisecond {
		t.Errorf("age max = %s, want 300ms", rep.Tickers[0].AgeAtAPI.Max)
	}
	if rep.Tickers[0].RecvLag.P50 != 40*time.Millisecond {
		t.Errorf("recv lag p50 = %s, want 40ms", rep.Tickers[0].RecvLag.P50)
	}
}

func TestEvaluateFailureModes(t *testing.T) {
	spec := testSpec()
	tests := []struct {
		name   string
		mutate func(*Data)
		want   string // "<area>/<kind>" that must be reported
	}{
		{name: "missing BTC market", mutate: func(d *Data) { d.Markets[btc] = nil }, want: "markets/" + KindMarketMissing},
		{name: "missing BTC ticker", mutate: func(d *Data) {
			d.Tickers[btc], d.TickerMisses[btc] = nil, 240
		}, want: "tickers/" + KindTickerMissing},
		{name: "missing BTC funding", mutate: func(d *Data) {
			d.Funding[btc], d.FundingMiss[btc] = nil, 30
		}, want: "funding/" + KindFundingMissing},
		{name: "too few ticker observations", mutate: func(d *Data) {
			d.Tickers[eth] = d.Tickers[eth][:3]
		}, want: "tickers/" + KindTickerTooFew},
		{name: "frozen feed repeats one exchange timestamp", mutate: func(d *Data) {
			frozen := d.Tickers[eth][0]
			for i := range d.Tickers[eth] {
				o := frozen
				o.At = t0.Add(time.Duration(i) * 250 * time.Millisecond) // age grows by 250ms each poll but stays < max
				d.Tickers[eth][i] = o
			}
		}, want: "tickers/" + KindTickerTooFew},
		{name: "stale feed", mutate: func(d *Data) {
			for i := range d.Tickers[btc] {
				d.Tickers[btc][i].View.SourceTime = d.Tickers[btc][i].At.Add(-5 * time.Minute)
				d.Tickers[btc][i].View.Stale, d.Tickers[btc][i].View.Usable = true, false
			}
		}, want: "tickers/" + KindStale},
		{name: "zero bid", mutate: func(d *Data) {
			o := &d.Tickers[btc][2]
			o.View.Bid = decimal.Zero
			o.View.Valid, o.View.Usable = false, false
		}, want: "tickers/" + KindBidNotPositive},
		{name: "change_24h never served", mutate: func(d *Data) {
			for i := range d.Tickers[eth] {
				d.Tickers[eth][i].View.Change24h = decimal.NullDecimal{}
			}
		}, want: "tickers/" + KindChangeMissing},
		{name: "unknown funding interval", mutate: func(d *Data) {
			d.Funding[eth][0].View.IntervalHours = 0
		}, want: "funding/" + KindIntervalUnknown},
		{name: "readback mismatch", mutate: func(d *Data) {
			d.Readback[1] = ReadbackResult{Kind: "ticker", Symbol: btc, Attempts: 20, Diff: []string{"bid: 1 != 2"}}
		}, want: "readback/" + KindReadbackMismatch},
		{name: "readback unavailable", mutate: func(d *Data) {
			d.Readback[0] = ReadbackResult{Kind: "market", Symbol: btc, Err: "redis down"}
		}, want: "readback/" + KindReadbackUnavailable},
		{name: "api errors", mutate: func(d *Data) {
			d.APIErrCount, d.APIErrors = 3, []string{"GET /x: connection refused"}
		}, want: "stack/" + KindAPIError},
		{name: "extra violation from the gatherer", mutate: func(d *Data) {
			d.Extra = []Violation{violation(AreaStack, "", KindProcessExited, "collector exited: status 1")}
		}, want: "stack/" + KindProcessExited},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := goodData(spec)
			tt.mutate(&d)

			rep := Evaluate(spec, d)

			if rep.Passed() {
				t.Fatal("want failure, run passed")
			}
			found := false
			for _, v := range rep.Violations {
				if v.Area+"/"+v.Kind == tt.want {
					found = true
				}
			}
			if !found {
				t.Fatalf("want %s, got %v", tt.want, rep.Violations)
			}
		})
	}
}

// The first ticker of a symbol can come from its book alone, before the price
// stream has reported the change.
func TestEvaluateAllowsAReadingWithoutChange24h(t *testing.T) {
	spec := testSpec()
	d := goodData(spec)
	d.Tickers[btc][0].View.Change24h = decimal.NullDecimal{}

	if rep := Evaluate(spec, d); !rep.Passed() {
		t.Fatalf("want pass, got %+v", rep.Violations)
	}
}

func TestEvaluateMergesIdenticalViolations(t *testing.T) {
	spec := testSpec()
	d := goodData(spec)
	for i := range d.Tickers[btc] {
		d.Tickers[btc][i].View.Bid = decimal.Zero
		d.Tickers[btc][i].View.Valid, d.Tickers[btc][i].View.Usable = false, false
	}

	rep := Evaluate(spec, d)

	var merged *Violation
	for i := range rep.Violations {
		if rep.Violations[i].Kind == KindBidNotPositive {
			merged = &rep.Violations[i]
		}
	}
	if merged == nil || merged.Count != 8 {
		t.Fatalf("want one merged bid_not_positive violation x8, got %+v", rep.Violations)
	}
}

func TestEvaluateAPIErrorCountIsReported(t *testing.T) {
	spec := testSpec()
	d := goodData(spec)
	d.APIErrCount, d.APIErrors = 7, []string{"a", "b"}

	rep := Evaluate(spec, d)

	for _, v := range rep.Violations {
		if v.Kind == KindAPIError {
			if v.Count != 7 {
				t.Fatalf("count = %d, want 7", v.Count)
			}
			return
		}
	}
	t.Fatal("api_error violation missing")
}

func TestDistOf(t *testing.T) {
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	d := distOf([]time.Duration{ms(50), ms(10), ms(30), ms(20), ms(40)})
	if d.N != 5 || d.P50 != ms(30) || d.P90 != ms(50) || d.P95 != ms(50) || d.P99 != ms(50) || d.Max != ms(50) {
		t.Fatalf("dist = %+v", d)
	}
	if (distOf(nil) != Dist{}) {
		t.Fatal("empty input must give the zero Dist")
	}
}

func TestWriteSummary(t *testing.T) {
	spec := testSpec()

	t.Run("pass", func(t *testing.T) {
		rep := Evaluate(spec, goodData(spec))
		rep.Mode, rep.Commit = "replay", "abc1234"
		var buf bytes.Buffer
		rep.WriteSummary(&buf)
		out := buf.String()
		for _, want := range []string{"=== e2e-public evidence ===", "mode=replay", "commit=abc1234", btc, eth, "RESULT: PASS", "readback"} {
			if !strings.Contains(out, want) {
				t.Errorf("summary lacks %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "FAIL") {
			t.Errorf("a passing summary must not say FAIL:\n%s", out)
		}
	})

	t.Run("fail lists violations", func(t *testing.T) {
		d := goodData(spec)
		d.Markets[btc] = nil
		rep := Evaluate(spec, d)
		var buf bytes.Buffer
		rep.WriteSummary(&buf)
		out := buf.String()
		for _, want := range []string{"RESULT: FAIL", KindMarketMissing, "[markets " + btc + "]"} {
			if !strings.Contains(out, want) {
				t.Errorf("summary lacks %q:\n%s", want, out)
			}
		}
	})
}

func TestSpecValidate(t *testing.T) {
	if err := DefaultSpec("bybit").Validate(); err != nil {
		t.Fatalf("default spec invalid: %v", err)
	}
	bad := map[string]func(*Spec){
		"no exchange":    func(s *Spec) { s.Exchange = "" },
		"no symbols":     func(s *Spec) { s.Symbols = nil },
		"bad symbol":     func(s *Spec) { s.Symbols = []string{"BTCUSDT"} },
		"no window":      func(s *Spec) { s.Window = 0 },
		"no poll":        func(s *Spec) { s.PollInterval = 0 },
		"no min tickers": func(s *Spec) { s.MinTickers = 0 },
		"no max age":     func(s *Spec) { s.MaxTickerAge = 0 },
		"negative skew":  func(s *Spec) { s.MaxFutureSkew = -1 },
	}
	for name, mutate := range bad {
		t.Run(name, func(t *testing.T) {
			s := DefaultSpec("bybit")
			mutate(&s)
			if err := s.Validate(); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

// A venue whose 24 h change is not verified serves none, and none is missing
// (KuCoin, issue #242); a verified one that serves none fails.
func TestChange24hIsRequiredOnlyOfAVerifiedVenue(t *testing.T) {
	for _, tc := range []struct {
		exchange string
		missing  bool
	}{{"kucoin", false}, {"bybit", true}} {
		spec := testSpec()
		spec.Exchange = tc.exchange
		d := goodData(spec)
		for _, sym := range spec.Symbols {
			for i := range d.Tickers[sym] {
				d.Tickers[sym][i].View.Change24h = decimal.NullDecimal{}
			}
		}
		rep := Evaluate(spec, d)
		if got := hasKind(rep.Violations, KindChangeMissing); got != tc.missing {
			t.Errorf("%s: change_24h_missing = %v, want %v (%v)", tc.exchange, got, tc.missing, kinds(rep.Violations))
		}
	}
}
