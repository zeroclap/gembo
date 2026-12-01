package venuetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
)

// The validators are the integration tests' definition of "correct". These
// tests hand them doctored responses, one fault at a time, and require each to
// be rejected with a message that names that fault, and the unmodified response
// to be accepted. They need no network.

const testExchange = "venue"

func ptrFloat(f float64) *float64 { return &f }
func ptrString(s string) *string  { return &s }
func ptrBool(b bool) *bool        { return &b }

func assertErrContains(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want substring %q", err.Error(), want)
	}
}

func validMarket() ccxt.MarketInterface {
	return ccxt.MarketInterface{
		Id:           ptrString("BTC_USDT"),
		Symbol:       ptrString("BTC/USDT:USDT"),
		BaseCurrency: ptrString("BTC"),
		Settle:       ptrString("USDT"),
		Active:       ptrBool(true),
		Swap:         ptrBool(true),
		Linear:       ptrBool(true),
		Taker:        ptrFloat(0.0005),
		Maker:        ptrFloat(0.0002),
		ContractSize: ptrFloat(0.0001),
	}
}

func TestValidateMarket(t *testing.T) {
	now := time.Now().UTC()
	tests := []struct {
		name    string
		mutate  func(*ccxt.MarketInterface)
		wantErr string
	}{
		{name: "valid", mutate: func(*ccxt.MarketInterface) {}},
		{name: "missing symbol", mutate: func(m *ccxt.MarketInterface) { m.Symbol = nil }, wantErr: "missing symbol"},
		{name: "missing native id", mutate: func(m *ccxt.MarketInterface) { m.Id = nil }, wantErr: "missing native id"},
		{name: "empty native id", mutate: func(m *ccxt.MarketInterface) { m.Id = ptrString("") }, wantErr: "missing native id"},
		{name: "not perpetual", mutate: func(m *ccxt.MarketInterface) { m.Swap = ptrBool(false) }, wantErr: "expected perpetual market type"},
		{name: "not linear", mutate: func(m *ccxt.MarketInterface) { m.Linear = ptrBool(false) }, wantErr: "expected a linear contract"},
		{name: "linear unknown", mutate: func(m *ccxt.MarketInterface) { m.Linear = nil }, wantErr: "expected a linear contract"},
		{name: "zero contract size", mutate: func(m *ccxt.MarketInterface) { m.ContractSize = ptrFloat(0) }, wantErr: "contract size must be positive"},
		{name: "missing contract size", mutate: func(m *ccxt.MarketInterface) { m.ContractSize = nil }, wantErr: "contract size must be positive"},
		{name: "missing taker fee", mutate: func(m *ccxt.MarketInterface) { m.Taker = nil }, wantErr: "missing taker/maker fee"},
		{name: "missing maker fee", mutate: func(m *ccxt.MarketInterface) { m.Maker = nil }, wantErr: "missing taker/maker fee"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := validMarket()
			tt.mutate(&raw)
			mapped := ccxtutil.MapMarket(raw, testExchange, now)
			assertErrContains(t, ValidateMarket(raw, mapped), tt.wantErr)
		})
	}
}

func validTicker() ccxt.Ticker {
	ts := time.Now().UTC().UnixMilli()
	return ccxt.Ticker{
		Symbol:    ptrString("BTC/USDT:USDT"),
		Timestamp: &ts,
		Bid:       ptrFloat(50000),
		Ask:       ptrFloat(50001),
		Last:      ptrFloat(50000.5),
	}
}

// A price stream carries no book and may carry no timestamp: a response with no
// bid or ask is the normal shape, and one with no last price is the broken one.
func TestValidatePrice(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ccxt.Ticker)
		wantErr string
	}{
		{name: "valid, no book", mutate: func(tk *ccxt.Ticker) { tk.Bid, tk.Ask = nil, nil }},
		{name: "valid, with book", mutate: func(*ccxt.Ticker) {}},
		// Gate's price stream has no timestamp at all; the book stream's is the
		// quote's, so its absence here is the normal shape.
		{name: "valid, no timestamp", mutate: func(tk *ccxt.Ticker) { tk.Timestamp = nil }},
		{name: "missing symbol", mutate: func(tk *ccxt.Ticker) { tk.Symbol = nil }, wantErr: "missing symbol"},
		{name: "zero last price", mutate: func(tk *ccxt.Ticker) { tk.Last = ptrFloat(0) }, wantErr: "last price must be positive"},
		{name: "missing last price", mutate: func(tk *ccxt.Ticker) { tk.Last = nil }, wantErr: "last price must be positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := validTicker()
			tt.mutate(&raw)
			mapped := ccxtutil.MapTicker(raw, testExchange, time.Now().UTC())
			assertErrContains(t, ValidatePrice(raw, mapped), tt.wantErr)
		})
	}
}

// A book stream is judged on its book and timestamp only: it carries no last
// price, so none is required.
func TestValidateBidAsk(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ccxt.Ticker)
		wantErr string
	}{
		{name: "valid, no last price", mutate: func(tk *ccxt.Ticker) { tk.Last = nil }},
		{name: "missing symbol", mutate: func(tk *ccxt.Ticker) { tk.Symbol = nil }, wantErr: "missing symbol"},
		{name: "missing timestamp", mutate: func(tk *ccxt.Ticker) { tk.Timestamp = nil }, wantErr: "missing exchange timestamp"},
		{name: "zero bid", mutate: func(tk *ccxt.Ticker) { tk.Bid = ptrFloat(0) }, wantErr: "bid must be positive"},
		{name: "zero ask", mutate: func(tk *ccxt.Ticker) { tk.Ask = ptrFloat(0) }, wantErr: "ask must be positive"},
		{name: "crossed quote", mutate: func(tk *ccxt.Ticker) { tk.Bid = ptrFloat(50002) }, wantErr: "crossed quote"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := validTicker()
			tt.mutate(&raw)
			mapped := ccxtutil.MapBidAsk(raw, testExchange, time.Now().UTC())
			assertErrContains(t, ValidateBidAsk(raw, mapped), tt.wantErr)
		})
	}
}

func TestValidateMerged(t *testing.T) {
	valid := func() domain.Ticker {
		return domain.Ticker{
			ExchangeID: testExchange,
			Symbol:     "BTC/USDT:USDT",
			Price:      decimal.NewFromInt(50000),
			Bid:        decimal.NewFromInt(50000),
			Ask:        decimal.NewFromInt(50001),
			SourceTime: time.Now().UTC(),
		}
	}
	tests := []struct {
		name    string
		mutate  func(*domain.Ticker)
		wantErr string
	}{
		{name: "valid", mutate: func(*domain.Ticker) {}},
		{name: "missing symbol", mutate: func(tk *domain.Ticker) { tk.Symbol = "" }, wantErr: "missing symbol"},
		{name: "missing source time", mutate: func(tk *domain.Ticker) { tk.SourceTime = time.Time{} }, wantErr: "missing source time"},
		// The shapes the baseline saw as a venue's first emission (issue #1):
		// Binance had bid=0 ask=0 with a price, Gate had a book with price=0.
		{name: "partial: price only", mutate: func(tk *domain.Ticker) { tk.Bid, tk.Ask = decimal.Zero, decimal.Zero }, wantErr: "bid must be positive"},
		{name: "partial: book only", mutate: func(tk *domain.Ticker) { tk.Price = decimal.Zero }, wantErr: "last price must be positive"},
		{name: "zero ask", mutate: func(tk *domain.Ticker) { tk.Ask = decimal.Zero }, wantErr: "ask must be positive"},
		{name: "crossed quote", mutate: func(tk *domain.Ticker) { tk.Bid = decimal.NewFromInt(50002) }, wantErr: "crossed quote"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tk := valid()
			tt.mutate(&tk)
			assertErrContains(t, ValidateMerged(tk), tt.wantErr)
		})
	}
}

func validFundingRate(now time.Time) ccxt.FundingRate {
	next := float64(now.Add(4 * time.Hour).UnixMilli())
	return ccxt.FundingRate{
		Symbol:           ptrString("BTC/USDT:USDT"),
		FundingRate:      ptrFloat(0.0001),
		FundingTimestamp: &next,
		Interval:         ptrString("8h"),
	}
}

func TestValidateFundingRate(t *testing.T) {
	now := time.Now().UTC()
	past := float64(now.Add(-4 * time.Hour).UnixMilli())
	tests := []struct {
		name    string
		mutate  func(*ccxt.FundingRate)
		wantErr string
	}{
		{name: "valid", mutate: func(*ccxt.FundingRate) {}},
		{name: "valid negative rate", mutate: func(fr *ccxt.FundingRate) { fr.FundingRate = ptrFloat(-0.0003) }},
		{name: "missing symbol", mutate: func(fr *ccxt.FundingRate) { fr.Symbol = nil }, wantErr: "missing symbol"},
		{name: "unknown interval: nil", mutate: func(fr *ccxt.FundingRate) { fr.Interval = nil }, wantErr: "unknown funding interval"},
		// IntervalFromString only knows 1h..24h; any other spelling maps to 0
		// and must be reported as unknown, with the raw value in the message.
		{name: "unknown interval: unparsed format", mutate: func(fr *ccxt.FundingRate) { fr.Interval = ptrString("28800s") }, wantErr: `raw interval="28800s"`},
		{name: "no next funding time", mutate: func(fr *ccxt.FundingRate) { fr.FundingTimestamp = nil }, wantErr: "is not after now"},
		{name: "next funding time in the past", mutate: func(fr *ccxt.FundingRate) { fr.FundingTimestamp = &past }, wantErr: "is not after now"},
		{name: "rate exceeds sanity bound", mutate: func(fr *ccxt.FundingRate) { fr.FundingRate = ptrFloat(0.5) }, wantErr: "exceeds sanity bound"},
		{name: "negative rate exceeds sanity bound", mutate: func(fr *ccxt.FundingRate) { fr.FundingRate = ptrFloat(-0.5) }, wantErr: "exceeds sanity bound"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := validFundingRate(now)
			tt.mutate(&raw)
			mapped := ccxtutil.MapFundingRate(raw, testExchange, now)
			assertErrContains(t, ValidateFundingRate(raw, mapped, now), tt.wantErr)
		})
	}
}

// A venue whose rate call reports no interval is judged on everything else;
// the full validator still rejects the same row for it.
func TestValidateFundingRateValueIgnoresTheInterval(t *testing.T) {
	now := time.Now().UTC()
	raw := validFundingRate(now)
	raw.Interval = nil
	mapped := ccxtutil.MapFundingRate(raw, testExchange, now)

	assertErrContains(t, ValidateFundingRateValue(mapped, now), "")
	assertErrContains(t, ValidateFundingRate(raw, mapped, now), "unknown funding interval")

	past := float64(now.Add(-time.Hour).UnixMilli())
	raw.FundingTimestamp = &past
	assertErrContains(t, ValidateFundingRateValue(ccxtutil.MapFundingRate(raw, testExchange, now), now), "is not after now")

	raw = validFundingRate(now)
	raw.FundingRate = ptrFloat(0.5)
	assertErrContains(t, ValidateFundingRateValue(ccxtutil.MapFundingRate(raw, testExchange, now), now), "exceeds sanity bound")

	raw.Symbol = nil
	assertErrContains(t, ValidateFundingRateValue(ccxtutil.MapFundingRate(raw, testExchange, now), now), "missing symbol")
}

// fakeTB is a TB whose failure state the test controls.
type fakeTB struct {
	testing.TB
	failed bool
	logs   []string
	fatals []string
}

func (f *fakeTB) Helper()      {}
func (f *fakeTB) Failed() bool { return f.failed }
func (f *fakeTB) Logf(format string, args ...any) {
	f.logs = append(f.logs, fmt.Sprintf(format, args...))
}
func (f *fakeTB) Fatalf(format string, args ...any) {
	f.fatals = append(f.fatals, fmt.Sprintf(format, args...))
}

func TestWriteFixture(t *testing.T) {
	// WriteFixture writes relative to the working directory, like the
	// per-venue tests that call it.
	t.Chdir(t.TempDir())
	want := filepath.Join("testdata", "fixtures", "tickers.json")

	t.Run("a failed test records nothing", func(t *testing.T) {
		tb := &fakeTB{failed: true}
		WriteFixture(tb, "tickers.json", map[string]int{"a": 1})
		if _, err := os.Stat(want); !os.IsNotExist(err) {
			t.Fatalf("fixture written although the test had failed (stat err=%v)", err)
		}
		if len(tb.logs) != 1 || !strings.Contains(tb.logs[0], "not recorded") {
			t.Fatalf("the skipped recording must be logged, got %q", tb.logs)
		}
	})

	t.Run("a passing test records the response", func(t *testing.T) {
		tb := &fakeTB{}
		WriteFixture(tb, "tickers.json", map[string]int{"a": 1})
		if len(tb.fatals) != 0 {
			t.Fatalf("unexpected failure: %v", tb.fatals)
		}
		b, err := os.ReadFile(want)
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		if got := string(b); got != "{\n  \"a\": 1\n}\n" {
			t.Fatalf("fixture = %q", got)
		}
	})
}

// ---- observation helpers ----------------------------------------------------

func tickersOf(symbol string, last float64) ccxt.Tickers {
	return ccxt.Tickers{Tickers: map[string]ccxt.Ticker{symbol: {Symbol: ptrString(symbol), Last: ptrFloat(last)}}}
}

func validatePrice(raw ccxt.Ticker) (string, error) {
	mapped := ccxtutil.MapTicker(raw, testExchange, time.Now().UTC())
	return mapped.Symbol, ValidatePrice(raw, mapped)
}

func TestObserveCountsValidUpdatesAndKeepsTheFirst(t *testing.T) {
	calls := 0
	watch := func() (ccxt.Tickers, error) {
		calls++
		return tickersOf("BTC/USDT:USDT", float64(100+calls)), nil
	}
	obs := Observe(context.Background(), []string{"BTC/USDT:USDT"}, 3, watch, validatePrice)

	if obs.Valid["BTC/USDT:USDT"] != 3 || calls != 3 {
		t.Fatalf("valid=%d calls=%d, want 3 and 3: it must stop as soon as the minimum is met", obs.Valid["BTC/USDT:USDT"], calls)
	}
	if got := *obs.First["BTC/USDT:USDT"].Last; got != 101 {
		t.Fatalf("first recorded last = %v, want 101 (the first valid update, not a later one)", got)
	}
	if len(obs.Shortfalls("tickers", []string{"BTC/USDT:USDT"}, 3, time.Second)) != 0 {
		t.Fatal("no shortfall expected")
	}
}

// A watch call that returns the same cached ticker again is not a new update.
func TestObserveCountsEachExchangeTimestampOnce(t *testing.T) {
	const btc = "BTC/USDT:USDT"
	ts := func(ms int64) ccxt.Tickers {
		return ccxt.Tickers{Tickers: map[string]ccxt.Ticker{btc: {Symbol: ptrString(btc), Last: ptrFloat(100), Timestamp: &ms}}}
	}
	// The same quote three times, then two newer ones.
	script := []ccxt.Tickers{ts(1000), ts(1000), ts(1000), ts(2000), ts(3000)}
	calls := 0
	watch := func() (ccxt.Tickers, error) {
		r := script[calls]
		calls++
		return r, nil
	}
	obs := Observe(context.Background(), []string{btc}, 3, watch, validatePrice)

	if obs.Valid[btc] != 3 || calls != 5 {
		t.Fatalf("valid=%d after %d calls, want 3 distinct updates after 5 calls", obs.Valid[btc], calls)
	}
}

func TestObserveIgnoresUnwantedSymbolsAndReportsInvalidOnes(t *testing.T) {
	n := 0
	watch := func() (ccxt.Tickers, error) {
		n++
		all := tickersOf("DOGE/USDT:USDT", 1) // not wanted: must be ignored, valid or not
		bad := tickersOf("BTC/USDT:USDT", 0)  // wanted but last price 0
		if n > 1 {
			bad = tickersOf("BTC/USDT:USDT", 5)
		}
		all.Tickers["BTC/USDT:USDT"] = bad.Tickers["BTC/USDT:USDT"]
		return all, nil
	}
	obs := Observe(context.Background(), []string{"BTC/USDT:USDT"}, 1, watch, validatePrice)

	if len(obs.Invalid) != 1 || !strings.Contains(obs.Invalid[0].Error(), "last price must be positive") {
		t.Fatalf("invalid = %v, want exactly the doctored first update", obs.Invalid)
	}
	if _, ok := obs.Valid["DOGE/USDT:USDT"]; ok {
		t.Fatal("an unwanted symbol must not be counted")
	}
}

func TestObserveRemembersWatchErrorsAndStopsAtDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	watch := func() (ccxt.Tickers, error) {
		time.Sleep(5 * time.Millisecond)
		return ccxt.Tickers{}, errors.New("websocket closed")
	}
	obs := Observe(ctx, []string{"BTC/USDT:USDT"}, 1, watch, validatePrice)

	short := obs.Shortfalls("ticker stream", []string{"BTC/USDT:USDT"}, 1, 50*time.Millisecond)
	if len(short) != 1 || !strings.Contains(short[0], "websocket closed") || !strings.Contains(short[0], "got 0 valid updates") {
		t.Fatalf("shortfalls = %q, want one naming the watch error", short)
	}
}

func merged(symbol string, price, bid, ask int64, withTime bool) domain.Ticker {
	tk := domain.Ticker{
		Symbol: symbol,
		Price:  decimal.NewFromInt(price),
		Bid:    decimal.NewFromInt(bid),
		Ask:    decimal.NewFromInt(ask),
	}
	if withTime {
		tk.SourceTime = time.Now().UTC()
	}
	return tk
}

func feed(ts ...domain.Ticker) <-chan domain.Ticker {
	ch := make(chan domain.Ticker, len(ts))
	for _, tk := range ts {
		ch <- tk
	}
	close(ch)
	return ch
}

func TestObserveMergedAcceptsPartialStartThenCompleteQuotes(t *testing.T) {
	const btc = "BTC/USDT:USDT"
	ch := feed(
		merged(btc, 100, 0, 0, false),   // price stream first: no book yet (Binance's first ticker)
		merged(btc, 100, 99, 101, true), // book arrives
		merged(btc, 100, 99, 101, true),
	)
	obs := ObserveMerged(context.Background(), ch, []string{btc}, 2)

	if obs.Valid[btc] != 2 || obs.Partial[btc] != 1 || len(obs.Regressions) != 0 {
		t.Fatalf("valid=%d partial=%d regressions=%v, want 2/1/none", obs.Valid[btc], obs.Partial[btc], obs.Regressions)
	}
	if got := obs.Shortfalls([]string{btc}, 2, time.Second); len(got) != 0 {
		t.Fatalf("unexpected shortfall %q", got)
	}
}

func TestObserveMergedFlagsALostQuote(t *testing.T) {
	const btc = "BTC/USDT:USDT"
	ch := feed(
		merged(btc, 100, 99, 101, true),
		merged(btc, 100, 0, 0, true), // a later ticker update wiped the held bid/ask
	)
	obs := ObserveMerged(context.Background(), ch, []string{btc}, 5)

	if len(obs.Regressions) != 1 || !strings.Contains(obs.Regressions[0].Error(), "after 1 complete quotes") {
		t.Fatalf("regressions = %v, want one naming the quotes already seen", obs.Regressions)
	}
	if got := obs.Shortfalls([]string{btc}, 5, time.Second); len(got) != 1 || !strings.Contains(got[0], "got 1 complete quotes") {
		t.Fatalf("shortfalls = %q, want the one missing the minimum", got)
	}
}

func TestObserveMergedStopsWhenTheChannelClosesOrTheDeadlinePasses(t *testing.T) {
	const btc = "BTC/USDT:USDT"
	if obs := ObserveMerged(context.Background(), feed(), []string{btc}, 1); obs.Valid[btc] != 0 {
		t.Fatal("a closed, empty channel yields nothing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	open := make(chan domain.Ticker)
	if obs := ObserveMerged(ctx, open, []string{btc}, 1); obs.Valid[btc] != 0 {
		t.Fatal("a silent feed yields nothing at the deadline")
	}
}

func TestIntervalCoverageCountsUnknownAsTheProductDoes(t *testing.T) {
	rates := []domain.FundingRate{
		{Symbol: "B/USDT:USDT", IntervalHours: 8},
		{Symbol: "A/USDT:USDT", IntervalHours: 0},
		{Symbol: "C/USDT:USDT", IntervalHours: 4},
		{Symbol: "D/USDT:USDT", IntervalHours: 0},
	}
	known, unknown, syms := IntervalCoverage(rates)
	if known != 2 || unknown != 2 || strings.Join(syms, ",") != "A/USDT:USDT,D/USDT:USDT" {
		t.Fatalf("known=%d unknown=%d symbols=%v", known, unknown, syms)
	}
}
