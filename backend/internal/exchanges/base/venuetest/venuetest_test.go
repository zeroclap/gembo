package venuetest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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
		Precision:    ccxt.Precision{Amount: ptrFloat(1)},
		// A Gate crypto contract that trades normally: an empty contract_type says
		// crypto, and the status fields say trading and not pre-market.
		Info: map[string]any{"contract_type": "", "status": "trading", "in_delisting": false, "is_pre_market": false},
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
		{name: "zero amount step", mutate: func(m *ccxt.MarketInterface) { m.Precision.Amount = ptrFloat(0) }, wantErr: "amount step must be positive"},
		{name: "missing amount step", mutate: func(m *ccxt.MarketInterface) { m.Precision.Amount = nil }, wantErr: "amount step must be positive"},
		{name: "missing taker fee", mutate: func(m *ccxt.MarketInterface) { m.Taker = nil }, wantErr: "missing taker/maker fee"},
		{name: "missing maker fee", mutate: func(m *ccxt.MarketInterface) { m.Maker = nil }, wantErr: "missing taker/maker fee"},
		{name: "no category field", mutate: func(m *ccxt.MarketInterface) { m.Info = map[string]any{} }, wantErr: "asset class is unknown"},
		{name: "unmapped category", mutate: func(m *ccxt.MarketInterface) { m.Info = map[string]any{"contract_type": "bonds"} }, wantErr: "asset class is unknown"},
		{name: "pre-market", mutate: func(m *ccxt.MarketInterface) { m.Info = gateInfo("trading", false, true) }, wantErr: `trading status is "pre_market"`},
		{name: "delisting", mutate: func(m *ccxt.MarketInterface) { m.Info = gateInfo("trading", true, false) }, wantErr: `trading status is "not_trading"`},
		{name: "delisted", mutate: func(m *ccxt.MarketInterface) { m.Info = gateInfo("delisted", false, false) }, wantErr: `trading status is "not_trading"`},
		{name: "new status value", mutate: func(m *ccxt.MarketInterface) { m.Info = gateInfo("paused", false, false) }, wantErr: `trading status is ""`},
		{name: "no pre-market field", mutate: func(m *ccxt.MarketInterface) {
			m.Info = map[string]any{"contract_type": "", "status": "trading", "in_delisting": false}
		}, wantErr: "ccxtutil.TradingStatusOf does not map"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := validMarket()
			tt.mutate(&raw)
			mapped := ccxtutil.MapMarket(raw, "gate", now)
			assertErrContains(t, ValidateMarket(raw, mapped), tt.wantErr)
		})
	}
}

// gateInfo is what Gate sends for a crypto contract in the given state.
func gateInfo(status string, inDelisting, preMarket bool) map[string]any {
	return map[string]any{"contract_type": "", "status": status, "in_delisting": inDelisting, "is_pre_market": preMarket}
}

type fakeReporter struct{ logs, errs []string }

func (*fakeReporter) Helper() {}
func (r *fakeReporter) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}
func (r *fakeReporter) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// Only active USDT perpetuals count: a delisted or inverse contract may have any
// category without costing a pairing.
func TestCheckAssetClasses(t *testing.T) {
	market := func(id string, mutate func(*ccxt.MarketInterface), contractType any) ccxt.MarketInterface {
		m := validMarket()
		m.Id = ptrString(id)
		m.Info = map[string]any{"contract_type": contractType}
		if mutate != nil {
			mutate(&m)
		}
		return m
	}
	t.Run("every contract has a class", func(t *testing.T) {
		var r fakeReporter
		CheckAssetClasses(&r, "gate", []ccxt.MarketInterface{market("BTC_USDT", nil, ""), market("AAPL_USDT", nil, "stocks")})
		if len(r.errs) != 0 {
			t.Errorf("unexpected failure: %v", r.errs)
		}
		if len(r.logs) != 1 || !strings.Contains(r.logs[0], "1 crypto, 1 tradfi, 0 unknown") {
			t.Errorf("log = %v, want the split 1 crypto, 1 tradfi, 0 unknown", r.logs)
		}
	})
	t.Run("a new category fails and names the contract", func(t *testing.T) {
		var r fakeReporter
		CheckAssetClasses(&r, "gate", []ccxt.MarketInterface{market("BTC_USDT", nil, ""), market("T10Y_USDT", nil, "bonds")})
		if len(r.errs) != 1 || !strings.Contains(r.errs[0], "T10Y_USDT") || !strings.Contains(r.errs[0], "1 active USDT perpetuals") {
			t.Errorf("errors = %v, want one naming T10Y_USDT", r.errs)
		}
	})
	t.Run("contracts that cannot be paired are not counted", func(t *testing.T) {
		var r fakeReporter
		raw := []ccxt.MarketInterface{
			market("BTC_USDT", nil, ""),
			market("OLD_USDT", func(m *ccxt.MarketInterface) { m.Active = ptrBool(false) }, "bonds"),
			market("INV_USD", func(m *ccxt.MarketInterface) { m.Linear = ptrBool(false) }, "bonds"),
			market("DATED_USDT", func(m *ccxt.MarketInterface) { m.Swap = ptrBool(false) }, "bonds"),
			market("BTC_USDC", func(m *ccxt.MarketInterface) { m.Settle = ptrString("USDC") }, "bonds"),
		}
		CheckAssetClasses(&r, "gate", raw)
		if len(r.errs) != 0 {
			t.Errorf("unexpected failure: %v", r.errs)
		}
	})
	t.Run("a venue with no mapping fails every contract", func(t *testing.T) {
		var r fakeReporter
		CheckAssetClasses(&r, "nosuch", []ccxt.MarketInterface{market("BTC-USDT", nil, "")})
		if len(r.errs) != 1 {
			t.Errorf("errors = %v, want one", r.errs)
		}
	})
}

// Unlike the asset class, the status of every USDT perpetual counts, active or
// not: CCXT's active flag is what the status replaces.
func TestCheckTradingStatuses(t *testing.T) {
	market := func(id string, info map[string]any, mutate func(*ccxt.MarketInterface)) ccxt.MarketInterface {
		m := validMarket()
		m.Id = ptrString(id)
		m.Info = info
		if mutate != nil {
			mutate(&m)
		}
		return m
	}
	t.Run("every contract has a status", func(t *testing.T) {
		var r fakeReporter
		raw := []ccxt.MarketInterface{
			market("BTC_USDT", gateInfo("trading", false, false), nil),
			market("BP_USDT", gateInfo("trading", false, true), nil),
			market("OLD_USDT", gateInfo("delisted", false, false), func(m *ccxt.MarketInterface) { m.Active = ptrBool(false) }),
		}
		CheckTradingStatuses(&r, "gate", raw)
		if len(r.errs) != 0 {
			t.Errorf("unexpected failure: %v", r.errs)
		}
		if len(r.logs) != 1 || !strings.Contains(r.logs[0], "1 trading, 1 pre-market, 1 not trading, 0 unknown") {
			t.Errorf("log = %v, want the split 1 trading, 1 pre-market, 1 not trading, 0 unknown", r.logs)
		}
	})
	t.Run("a new status fails and names the contract", func(t *testing.T) {
		var r fakeReporter
		raw := []ccxt.MarketInterface{
			market("BTC_USDT", gateInfo("trading", false, false), nil),
			market("ODD_USDT", gateInfo("paused", false, false), nil),
			// An inactive contract counts: it may be the pre-market one.
			market("ODD2_USDT", gateInfo("halted", false, false), func(m *ccxt.MarketInterface) { m.Active = ptrBool(false) }),
		}
		CheckTradingStatuses(&r, "gate", raw)
		if len(r.errs) != 1 || !strings.Contains(r.errs[0], "ODD_USDT") || !strings.Contains(r.errs[0], "ODD2_USDT") || !strings.Contains(r.errs[0], "2 USDT perpetuals") {
			t.Errorf("errors = %v, want one naming ODD_USDT and ODD2_USDT", r.errs)
		}
	})
	t.Run("contracts that cannot be paired are not counted", func(t *testing.T) {
		var r fakeReporter
		odd := gateInfo("paused", false, false)
		raw := []ccxt.MarketInterface{
			market("BTC_USDT", gateInfo("trading", false, false), nil),
			market("INV_USD", odd, func(m *ccxt.MarketInterface) { m.Linear = ptrBool(false) }),
			market("DATED_USDT", odd, func(m *ccxt.MarketInterface) { m.Swap = ptrBool(false) }),
			market("BTC_USDC", odd, func(m *ccxt.MarketInterface) { m.Settle = ptrString("USDC") }),
		}
		CheckTradingStatuses(&r, "gate", raw)
		if len(r.errs) != 0 {
			t.Errorf("unexpected failure: %v", r.errs)
		}
	})
	t.Run("a venue that reports no ordinary contract fails", func(t *testing.T) {
		var r fakeReporter
		// Every contract reads as pre-market: the mapping looks at the wrong field.
		CheckTradingStatuses(&r, "gate", []ccxt.MarketInterface{market("BTC_USDT", gateInfo("trading", false, true), nil)})
		if len(r.errs) != 1 || !strings.Contains(r.errs[0], `no USDT perpetual maps to "trading"`) {
			t.Errorf("errors = %v, want one saying no contract trades", r.errs)
		}
	})
	t.Run("a venue with no mapping fails every contract", func(t *testing.T) {
		var r fakeReporter
		CheckTradingStatuses(&r, "nosuch", []ccxt.MarketInterface{market("BTC-USDT", gateInfo("trading", false, false), nil)})
		if len(r.errs) != 2 {
			t.Errorf("errors = %v, want two (nothing trades, one unknown)", r.errs)
		}
	})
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

// A price stream is judged on its price only: a response with no bid or ask is
// the normal shape, and one with no last price is the broken one.
func TestValidatePrice(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ccxt.Ticker)
		wantErr string
	}{
		{name: "valid, no book", mutate: func(tk *ccxt.Ticker) { tk.Bid, tk.Ask = nil, nil }},
		{name: "valid, with book", mutate: func(*ccxt.Ticker) {}},
		// A quote's age is the book stream's, so the price stream is not
		// required to carry a timestamp.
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

// A single stream carries the whole quote, so it is judged on all of it.
func TestValidateTicker(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ccxt.Ticker)
		wantErr string
	}{
		{name: "valid", mutate: func(*ccxt.Ticker) {}},
		{name: "missing symbol", mutate: func(tk *ccxt.Ticker) { tk.Symbol = nil }, wantErr: "missing symbol"},
		{name: "missing timestamp", mutate: func(tk *ccxt.Ticker) { tk.Timestamp = nil }, wantErr: "missing exchange timestamp"},
		{name: "zero timestamp", mutate: func(tk *ccxt.Ticker) { zero := int64(0); tk.Timestamp = &zero }, wantErr: "missing exchange timestamp"},
		{name: "missing last price", mutate: func(tk *ccxt.Ticker) { tk.Last = nil }, wantErr: "last price must be positive"},
		{name: "missing bid", mutate: func(tk *ccxt.Ticker) { tk.Bid = nil }, wantErr: "bid must be positive"},
		{name: "zero ask", mutate: func(tk *ccxt.Ticker) { tk.Ask = ptrFloat(0) }, wantErr: "ask must be positive"},
		{name: "crossed quote", mutate: func(tk *ccxt.Ticker) { tk.Bid = ptrFloat(50002) }, wantErr: "crossed quote"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := validTicker()
			tt.mutate(&raw)
			mapped := ccxtutil.MapTicker(raw, testExchange, time.Now().UTC())
			assertErrContains(t, ValidateTicker(raw, mapped), tt.wantErr)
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

// ---- recorder ---------------------------------------------------------------

// fakeTB is a TB that keeps what it was failed with.
type fakeTB struct{ fatals []string }

func (f *fakeTB) Helper() {}
func (f *fakeTB) Fatalf(format string, args ...any) {
	f.fatals = append(f.fatals, fmt.Sprintf(format, args...))
}

// fakeRun stands in for *testing.M: a test run with a fixed outcome.
type fakeRun int

func (r fakeRun) Run() int { return int(r) }

// recorderWith returns a recorder for a two-file recording that has observed the
// named files.
func recorderWith(t *testing.T, observed ...string) *Recorder {
	t.Helper()
	r := NewRecorder("markets.json", "tickers.json")
	for _, name := range observed {
		tb := &fakeTB{}
		r.Add(tb, name, map[string]string{"run": "new"})
		if len(tb.fatals) != 0 {
			t.Fatalf("add %s: %v", name, tb.fatals)
		}
	}
	return r
}

// oldRecording moves to a temp dir, as a venue's tests run in its package
// directory, and writes a previous recording there.
func oldRecording(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(fixtureDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"markets.json", "tickers.json"} {
		if err := os.WriteFile(filepath.Join(fixtureDir, name), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// recordingContents is every file in the fixture directory, by name.
func recordingContents(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(fixtureDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(b)
	}
	return out
}

func TestRunAndRecordReplacesTheWholeRecordingAfterAPassingRun(t *testing.T) {
	oldRecording(t)

	if code := RunAndRecord(fakeRun(0), recorderWith(t, "markets.json", "tickers.json")); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	const want = "{\n  \"run\": \"new\"\n}\n"
	got := recordingContents(t)
	if len(got) != 2 || got["markets.json"] != want || got["tickers.json"] != want {
		t.Fatalf("recording = %q, want both files replaced and nothing else left", got)
	}
}

func TestRunAndRecordCreatesAFirstRecording(t *testing.T) {
	t.Chdir(t.TempDir())

	if code := RunAndRecord(fakeRun(0), recorderWith(t, "markets.json", "tickers.json")); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	if got := recordingContents(t); len(got) != 2 {
		t.Fatalf("recording = %q, want the two files", got)
	}
}

// A recording is never a mix of two runs: whatever keeps one file from being
// replaced keeps all of them.
func TestRecorderLeavesTheRecordingAloneUnlessTheWholeRunSucceeded(t *testing.T) {
	tests := []struct {
		name     string
		exitCode int
		observed []string
		wantErr  string
	}{
		{name: "a test failed after both files were observed", exitCode: 1,
			observed: []string{"markets.json", "tickers.json"}, wantErr: "the test run failed"},
		{name: "a narrowed run observed only one file",
			observed: []string{"markets.json"}, wantErr: "did not observe tickers.json"},
		{name: "nothing observed", wantErr: "did not observe markets.json, tickers.json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldRecording(t)
			r := recorderWith(t, tt.observed...)

			err := r.Save(tt.exitCode)

			if !errors.Is(err, ErrNotRecorded) {
				t.Fatalf("err = %v, want ErrNotRecorded", err)
			}
			assertErrContains(t, err, tt.wantErr)
			if code := RunAndRecord(fakeRun(tt.exitCode), r); code != tt.exitCode {
				t.Errorf("exit code = %d, want the run's own %d", code, tt.exitCode)
			}
			if got := recordingContents(t); len(got) != 2 || got["markets.json"] != "old" || got["tickers.json"] != "old" {
				t.Fatalf("recording = %q, want the old one untouched", got)
			}
		})
	}
}

func TestRunAndRecordFailsTheRunWhenTheRecordingCannotBeWritten(t *testing.T) {
	t.Chdir(t.TempDir())
	// A file where the testdata directory has to be.
	if err := os.WriteFile("testdata", nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if code := RunAndRecord(fakeRun(0), recorderWith(t, "markets.json", "tickers.json")); code != 1 {
		t.Fatalf("exit code = %d, want 1: a lost recording must not look like success", code)
	}
}

func TestRecorderKeepsTheOldRecordingWhenOneFileCannotBeStaged(t *testing.T) {
	oldRecording(t)
	// A directory in the way of the second file's staging path.
	if err := os.Mkdir(filepath.Join(fixtureDir, "tickers.json.tmp"), 0o755); err != nil {
		t.Fatal(err)
	}

	err := recorderWith(t, "markets.json", "tickers.json").Save(0)

	if err == nil || errors.Is(err, ErrNotRecorded) {
		t.Fatalf("err = %v, want a write failure", err)
	}
	for _, name := range []string{"markets.json", "tickers.json"} {
		b, readErr := os.ReadFile(filepath.Join(fixtureDir, name))
		if readErr != nil || string(b) != "old" {
			t.Errorf("%s = %q (err %v), want the old content", name, b, readErr)
		}
	}
}

func TestRecorderRejectsAFileThatIsNotPartOfTheRecording(t *testing.T) {
	tb := &fakeTB{}

	NewRecorder("markets.json").Add(tb, "market.json", 1)

	if len(tb.fatals) != 1 || !strings.Contains(tb.fatals[0], "market.json is not one of") {
		t.Fatalf("fatals = %q, want one naming the unknown file", tb.fatals)
	}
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

// A stream that goes silent never returns from its watch call, so the window
// has to end the observation from outside. The clock is synctest's.
func TestObserveStopsAtDeadlineWhileTheWatchCallIsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release) // lets the abandoned call return before the bubble ends
		const window = 30 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), window)
		defer cancel()
		start := time.Now()

		obs := Observe(ctx, []string{"BTC/USDT:USDT"}, 1,
			func() (ccxt.Tickers, error) { <-release; return ccxt.Tickers{}, nil }, validatePrice)

		if got := time.Since(start); got != window {
			t.Fatalf("Observe returned after %s, want the %s window", got, window)
		}
		if obs.LastErr != nil {
			t.Errorf("LastErr = %v, want nil: the watch call itself never failed", obs.LastErr)
		}
	})
}

// callTimes runs Observe for a 30 s window against a watch call that returns
// results(n) on its n-th call, and reports when each call was made.
func callTimes(t *testing.T, results func(n int) (ccxt.Tickers, error)) (at []time.Duration, obs *Observation, took time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		start := time.Now()
		obs = Observe(ctx, []string{"BTC/USDT:USDT"}, 1, func() (ccxt.Tickers, error) {
			at = append(at, time.Since(start))
			return results(len(at))
		}, validatePrice)
		took = time.Since(start)
	})
	return at, obs, took
}

func TestObserveBacksOffBetweenFailedCalls(t *testing.T) {
	at, _, took := callTimes(t, func(int) (ccxt.Tickers, error) {
		return ccxt.Tickers{}, &ccxt.Error{Type: "NetworkError"}
	})

	want := []time.Duration{0}
	for backoff, next := ccxtutil.InitialBackoff, time.Duration(0); ; backoff = ccxtutil.NextBackoff(backoff, ccxtutil.MaxBackoff) {
		if next += backoff; next >= 30*time.Second {
			break
		}
		want = append(want, next)
	}
	if !slices.Equal(at, want) {
		t.Fatalf("calls at %v, want %v", at, want)
	}
	if took != 30*time.Second {
		t.Errorf("Observe returned after %s, want the 30s window even mid-backoff", took)
	}
}

func TestObserveResetsTheBackoffAfterASuccessfulCall(t *testing.T) {
	at, obs, _ := callTimes(t, func(n int) (ccxt.Tickers, error) {
		switch n {
		case 1, 2, 4:
			return ccxt.Tickers{}, errors.New("websocket closed")
		case 3:
			return ccxt.Tickers{}, nil // connected again, nothing wanted yet
		default:
			return tickersOf("BTC/USDT:USDT", 100), nil
		}
	})

	if len(at) != 5 || obs.Valid["BTC/USDT:USDT"] != 1 {
		t.Fatalf("calls at %v, valid=%d, want 5 calls ending in one valid update", at, obs.Valid["BTC/USDT:USDT"])
	}
	if got := at[4] - at[3]; got != ccxtutil.InitialBackoff {
		t.Fatalf("wait after the first error following a success = %s, want %s", got, ccxtutil.InitialBackoff)
	}
}

// The adapters give up on an error that retrying cannot fix, and so must the
// tests, naming it.
func TestObserveStopsOnAnErrorThatIsNotRetryable(t *testing.T) {
	bad := &ccxt.Error{Type: "BadSymbol"}

	at, obs, took := callTimes(t, func(int) (ccxt.Tickers, error) { return ccxt.Tickers{}, bad })

	if len(at) != 1 || took != 0 {
		t.Fatalf("calls at %v, returned after %s, want one call and an immediate return", at, took)
	}
	if !errors.Is(obs.LastErr, bad) {
		t.Fatalf("LastErr = %v, want the watch error", obs.LastErr)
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
		merged(btc, 0, 99, 101, true),   // book stream first: no price yet
		merged(btc, 100, 99, 101, true), // price arrives
		merged(btc, 100, 99, 101, true),
	)
	obs := ObserveMerged(context.Background(), ch, []string{btc}, 2)

	if obs.Valid[btc] != 2 || obs.Partial[btc] != 1 || len(obs.Regressions) != 0 || len(obs.Unquoted) != 0 {
		t.Fatalf("valid=%d partial=%d regressions=%v unquoted=%v, want 2/1/none/none", obs.Valid[btc], obs.Partial[btc], obs.Regressions, obs.Unquoted)
	}
	if got := obs.Shortfalls([]string{btc}, 2, time.Second); len(got) != 0 {
		t.Fatalf("unexpected shortfall %q", got)
	}
}

// The baseline's bid=0 ask=0 first ticker: a price published before the book.
func TestObserveMergedFlagsAnEmissionWithoutABook(t *testing.T) {
	const btc = "BTC/USDT:USDT"
	ch := feed(
		merged(btc, 100, 0, 0, false),
		merged(btc, 100, 99, 101, true),
	)
	obs := ObserveMerged(context.Background(), ch, []string{btc}, 1)

	if len(obs.Unquoted) != 1 || !strings.Contains(obs.Unquoted[0].Error(), "bid must be positive") {
		t.Fatalf("unquoted = %v, want one naming the zero bid", obs.Unquoted)
	}
	if obs.Valid[btc] != 1 || obs.Partial[btc] != 0 {
		t.Fatalf("valid=%d partial=%d, want 1/0", obs.Valid[btc], obs.Partial[btc])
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

func TestDroppedIntervalsNamesOnlyReportedAndUnmapped(t *testing.T) {
	rows := map[string]ccxt.FundingRate{
		"READ/USDT:USDT":   {Interval: ptrString("8h"), Info: map[string]any{"interval": float64(28800)}},
		"LOST/USDT:USDT":   {Interval: ptrString("90000000"), Info: map[string]any{"interval": float64(90000)}},
		"SILENT/USDT:USDT": {Info: map[string]any{}},
		"EMPTY/USDT:USDT":  {Info: map[string]any{"interval": ""}},
		"NULL/USDT:USDT":   {Info: map[string]any{"interval": nil}},
		"NOINFO/USDT:USDT": {},
	}
	got := DroppedIntervals(rows,
		func(raw ccxt.FundingRate) string { return InfoValue(raw, "interval") },
		func(raw ccxt.FundingRate) domain.FundingRate {
			return ccxtutil.MapFundingRate(raw, testExchange, time.Now())
		})
	if want := "LOST/USDT:USDT (90000)"; strings.Join(got, ",") != want {
		t.Fatalf("dropped = %v, want [%s]", got, want)
	}
}

func TestValidateFundingHistory(t *testing.T) {
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	until := since.Add(48 * time.Hour)
	const symbol = "BTC/USDT:USDT"
	valid := func() []domain.FundingSettlement {
		var rows []domain.FundingSettlement
		for at := since; !at.After(until); at = at.Add(8 * time.Hour) {
			rows = append(rows, domain.FundingSettlement{
				ExchangeID: "bybit", Symbol: symbol, SettledAt: at, Rate: decimal.RequireFromString("0.0001"),
			})
		}
		return rows
	}
	if err := ValidateFundingHistory(valid(), "bybit", symbol, since, until); err != nil {
		t.Fatalf("a whole history was refused: %v", err)
	}

	for name, doctor := range map[string]func([]domain.FundingSettlement) []domain.FundingSettlement{
		"nothing":        func([]domain.FundingSettlement) []domain.FundingSettlement { return nil },
		"another symbol": func(r []domain.FundingSettlement) []domain.FundingSettlement { r[2].Symbol = "ETH/USDT:USDT"; return r },
		"another venue":  func(r []domain.FundingSettlement) []domain.FundingSettlement { r[2].ExchangeID = "okx"; return r },
		"milliseconds": func(r []domain.FundingSettlement) []domain.FundingSettlement {
			r[2].SettledAt = r[2].SettledAt.Add(time.Millisecond)
			return r
		},
		"outside": func(r []domain.FundingSettlement) []domain.FundingSettlement {
			r[0].SettledAt = since.Add(-time.Second)
			return r
		},
		"newest first": func(r []domain.FundingSettlement) []domain.FundingSettlement { slices.Reverse(r); return r },
		"twice":        func(r []domain.FundingSettlement) []domain.FundingSettlement { return slices.Insert(r, 1, r[0]) },
		"rate off scale": func(r []domain.FundingSettlement) []domain.FundingSettlement {
			r[2].Rate = decimal.NewFromInt(1)
			return r
		},
		"a hole":           func(r []domain.FundingSettlement) []domain.FundingSettlement { return slices.Delete(r, 2, 3) },
		"cut at the start": func(r []domain.FundingSettlement) []domain.FundingSettlement { return r[2:] },
		"cut at the end":   func(r []domain.FundingSettlement) []domain.FundingSettlement { return r[:len(r)-2] },
	} {
		if err := ValidateFundingHistory(doctor(valid()), "bybit", symbol, since, until); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
