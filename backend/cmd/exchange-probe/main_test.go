package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

func TestParseCSV(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "empty",
			in:   "",
			want: nil,
		},
		{
			name: "simple",
			in:   "bybit,okx",
			want: []string{"bybit", "okx"},
		},
		{
			name: "trim and dedupe",
			in:   " bybit , okx,bybit, ,okx ",
			want: []string{"bybit", "okx"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseCSV(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("len mismatch: got %d want %d", len(got), len(tt.want))
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("item %d mismatch: got %q want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestFetchEgressCountry(t *testing.T) {
	t.Run("trims and uppercases a plain-text body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(" fr \n"))
		}))
		defer srv.Close()

		got, err := fetchEgressCountry(context.Background(), srv.URL, time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "FR" {
			t.Fatalf("got %q, want %q", got, "FR")
		}
	})

	t.Run("errors on a non-200 status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		if _, err := fetchEgressCountry(context.Background(), srv.URL, time.Second); err == nil {
			t.Fatal("expected an error, got nil")
		}
	})
}

func TestAgePercentiles(t *testing.T) {
	ages := make([]time.Duration, 0, 100)
	for i := 100; i >= 1; i-- {
		ages = append(ages, time.Duration(i)*time.Millisecond)
	}
	p50, p95, maxAge := agePercentiles(ages)
	if p50 != 50*time.Millisecond || p95 != 95*time.Millisecond || maxAge != 100*time.Millisecond {
		t.Fatalf("p50=%s p95=%s max=%s", p50, p95, maxAge)
	}
	if ages[0] != 100*time.Millisecond {
		t.Fatal("input must not be reordered")
	}
	one, _, _ := agePercentiles([]time.Duration{7 * time.Millisecond})
	if one != 7*time.Millisecond {
		t.Fatalf("single sample p50 = %s", one)
	}
}

func TestTickerResult(t *testing.T) {
	tk := domain.Ticker{Symbol: "BTC/USDT:USDT"}
	ages := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}

	if r := tickerResult(3, tk, ages, 0, ""); !r.ok || !strings.Contains(r.detail, "p95=") {
		t.Errorf("healthy result = %+v", r)
	}
	if r := tickerResult(3, tk, ages, 1, ""); r.ok || !strings.Contains(r.detail, "without source time") {
		t.Errorf("missing source time must fail, got %+v", r)
	}
	if r := tickerResult(0, domain.Ticker{}, nil, 0, "no ticker before timeout"); r.ok {
		t.Errorf("no tickers must fail, got %+v", r)
	}
}

// fakeFunding is a base.Exchange whose funding stream is a fixed list of rows.
// With closeAfter the stream ends after the last row; otherwise it stays open
// and silent, like a poller waiting for its next interval.
type fakeFunding struct {
	rows       []domain.FundingRate
	closeAfter bool
	err        error
}

func (f *fakeFunding) ID() string                { return "fake" }
func (f *fakeFunding) Run(context.Context) error { return nil }
func (f *fakeFunding) Markets(context.Context) ([]domain.Market, error) {
	return nil, nil
}
func (f *fakeFunding) Tickers(context.Context, []string) (<-chan domain.Ticker, error) {
	return nil, nil
}

func (f *fakeFunding) FundingRates(context.Context) (<-chan domain.FundingRate, error) {
	if f.err != nil {
		return nil, f.err
	}
	ch := make(chan domain.FundingRate, len(f.rows))
	for _, r := range f.rows {
		ch <- r
	}
	if f.closeAfter {
		close(ch)
	}
	return ch, nil
}

func fundingRow(symbol, rate string, intervalHours int) domain.FundingRate {
	return domain.FundingRate{
		ExchangeID:    "fake",
		Symbol:        symbol,
		Rate:          decimal.RequireFromString(rate),
		IntervalHours: intervalHours,
	}
}

// otherRows returns n funding rows for symbols nobody asked for.
func otherRows(n int) []domain.FundingRate {
	rows := make([]domain.FundingRate, 0, n)
	for i := 0; i < n; i++ {
		rows = append(rows, fundingRow(fmt.Sprintf("ALT%d/USDT:USDT", i), "0.0001", 8))
	}
	return rows
}

func TestCheckFunding_WantedSymbolsBehindOtherRows(t *testing.T) {
	// The first rows are for other symbols, as on a real exchange. Reading only
	// the first funding-sample rows would pass without ever seeing BTC or ETH.
	rows := append(otherRows(30), fundingRow("BTC/USDT:USDT", "0.0001", 8), fundingRow("ETH/USDT:USDT", "-0.00025", 4))
	ex := &fakeFunding{rows: rows}

	r := checkFunding(ex, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}, time.Second, 5)

	if !r.ok {
		t.Fatalf("both symbols were seen, got %+v", r)
	}
	for _, want := range []string{
		"BTC/USDT:USDT rate=0.0001 interval=8h",
		"ETH/USDT:USDT rate=-0.00025 interval=4h",
		"rows=32",
	} {
		if !strings.Contains(r.detail, want) {
			t.Errorf("detail %q does not contain %q", r.detail, want)
		}
	}
}

func TestCheckFunding_ReportsRequestedOrderNotArrivalOrder(t *testing.T) {
	// Rows arrive BTC then ETH; ETH is asked for first, so it is reported first.
	ex := &fakeFunding{rows: []domain.FundingRate{fundingRow("BTC/USDT:USDT", "0.0001", 8), fundingRow("ETH/USDT:USDT", "0.0002", 8)}}

	r := checkFunding(ex, []string{"ETH/USDT:USDT", "BTC/USDT:USDT"}, time.Second, 5)

	if !r.ok {
		t.Fatalf("got %+v", r)
	}
	if strings.Index(r.detail, "ETH/USDT:USDT") > strings.Index(r.detail, "BTC/USDT:USDT") {
		t.Errorf("detail must follow the requested order: %q", r.detail)
	}
}

func TestCheckFunding_MissingSymbolTimesOut(t *testing.T) {
	// ETH never arrives and the stream stays open: the check must wait for the
	// timeout, then fail and name ETH (and only ETH).
	rows := append(otherRows(10), fundingRow("BTC/USDT:USDT", "0.0001", 8))
	ex := &fakeFunding{rows: rows}

	r := checkFunding(ex, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}, 50*time.Millisecond, 5)

	if r.ok {
		t.Fatalf("ETH has no row, must fail: %+v", r)
	}
	if !strings.Contains(r.detail, "missing_symbols=ETH/USDT:USDT") || !strings.Contains(r.detail, "before timeout") {
		t.Errorf("detail must name the missing symbol and the timeout: %q", r.detail)
	}
	if !strings.Contains(r.detail, "BTC/USDT:USDT rate=0.0001 interval=8h") {
		t.Errorf("detail should still report the symbol that was seen: %q", r.detail)
	}
}

func TestCheckFunding_StreamClosesBeforeAllSymbolsSeen(t *testing.T) {
	ex := &fakeFunding{rows: otherRows(3), closeAfter: true}

	r := checkFunding(ex, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}, time.Second, 5)

	if r.ok {
		t.Fatalf("no wanted symbol was seen, must fail: %+v", r)
	}
	if !strings.Contains(r.detail, "missing_symbols=BTC/USDT:USDT,ETH/USDT:USDT") || !strings.Contains(r.detail, "channel closed") {
		t.Errorf("detail must name both symbols and the closed stream: %q", r.detail)
	}
}

func TestCheckFunding_NoRowsAtAll(t *testing.T) {
	ex := &fakeFunding{}

	r := checkFunding(ex, []string{"BTC/USDT:USDT"}, 50*time.Millisecond, 5)

	if r.ok || !strings.Contains(r.detail, "missing_symbols=BTC/USDT:USDT") {
		t.Fatalf("an empty stream must fail naming the symbol: %+v", r)
	}
}

func TestCheckFunding_UnknownIntervalIsReportedNotGuessed(t *testing.T) {
	ex := &fakeFunding{rows: []domain.FundingRate{fundingRow("BTC/USDT:USDT", "0.0001", 0)}}

	r := checkFunding(ex, []string{"BTC/USDT:USDT"}, time.Second, 5)

	if !r.ok || !strings.Contains(r.detail, "interval=unknown") {
		t.Fatalf("got %+v", r)
	}
}

func TestCheckFunding_LatestRowForASymbolWins(t *testing.T) {
	ex := &fakeFunding{rows: []domain.FundingRate{
		fundingRow("BTC/USDT:USDT", "0.0001", 8),
		fundingRow("BTC/USDT:USDT", "0.0003", 8),
		fundingRow("ETH/USDT:USDT", "0.0002", 8),
	}}

	r := checkFunding(ex, []string{"BTC/USDT:USDT", "ETH/USDT:USDT"}, time.Second, 5)

	if !r.ok || !strings.Contains(r.detail, "BTC/USDT:USDT rate=0.0003") {
		t.Fatalf("got %+v", r)
	}
}

func TestCheckFunding_ErrorFromExchange(t *testing.T) {
	ex := &fakeFunding{err: context.DeadlineExceeded}

	for _, wanted := range [][]string{nil, {"BTC/USDT:USDT"}} {
		if r := checkFunding(ex, wanted, time.Second, 5); r.ok {
			t.Errorf("wanted=%v: exchange error must fail, got %+v", wanted, r)
		}
	}
}

// Without requested symbols the check is what it was before: it reads the
// first sample rows and passes whichever symbols they are for.
func TestCheckFunding_WithoutSymbolsReadsFirstRows(t *testing.T) {
	ex := &fakeFunding{rows: otherRows(20)}

	r := checkFunding(ex, nil, time.Second, 5)

	if !r.ok || !strings.HasPrefix(r.detail, "rows=5 symbols=") {
		t.Fatalf("got %+v", r)
	}
}

func TestCheckFunding_WithoutSymbolsStillFailsOnNoData(t *testing.T) {
	if r := checkFunding(&fakeFunding{closeAfter: true}, nil, time.Second, 5); r.ok || r.detail != "channel closed without data" {
		t.Errorf("closed stream: %+v", r)
	}
	if r := checkFunding(&fakeFunding{}, nil, 50*time.Millisecond, 5); r.ok || r.detail != "no rows before timeout" {
		t.Errorf("silent stream: %+v", r)
	}
}

func TestFlagWasSet(t *testing.T) {
	newSet := func() *flag.FlagSet {
		fs := flag.NewFlagSet("probe", flag.ContinueOnError)
		fs.String("symbols", "BTC/USDT:USDT", "")
		return fs
	}

	fs := newSet()
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if flagWasSet(fs, "symbols") {
		t.Error("default value must not count as set")
	}

	fs = newSet()
	if err := fs.Parse([]string{"-symbols", "BTC/USDT:USDT"}); err != nil {
		t.Fatal(err)
	}
	if !flagWasSet(fs, "symbols") {
		t.Error("passing the default value explicitly must count as set")
	}
}
