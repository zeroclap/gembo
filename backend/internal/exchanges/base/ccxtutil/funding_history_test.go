package ccxtutil

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
)

// base is a settlement time: a whole second, in milliseconds.
const historyBase = int64(1_796_688_000_000)

func historyRow(symbol string, atMs int64, info map[string]any) ccxt.FundingRateHistory {
	return ccxt.FundingRateHistory{Symbol: &symbol, Timestamp: &atMs, Info: info}
}

func bybitRow(symbol string, atMs int64, rate string) ccxt.FundingRateHistory {
	return historyRow(symbol, atMs, map[string]any{"fundingRate": rate})
}

func window(since, until int64) HistoryWindow { return HistoryWindow{SinceMs: since, UntilMs: until} }

func TestNewHistoryWindow(t *testing.T) {
	since := time.UnixMilli(historyBase + 400)
	got, err := NewHistoryWindow(since, since.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// Both ends are whole seconds, the last one to its last millisecond.
	want := window(historyBase, historyBase+3_600_999)
	if got != want {
		t.Errorf("window = %+v, want %+v", got, want)
	}

	for name, ends := range map[string][2]time.Time{
		"no since":     {{}, since},
		"no until":     {since, {}},
		"until before": {since, since.Add(-time.Second)},
	} {
		if _, err := NewHistoryWindow(ends[0], ends[1]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// fakeHistory answers a page as a venue does: the rows of a range, cut to the
// page size at one end or the other.
type fakeHistory struct {
	rows  []ccxt.FundingRateHistory // oldest first
	pages int
}

func (f *fakeHistory) between(since, until int64) []ccxt.FundingRateHistory {
	f.pages++
	var out []ccxt.FundingRateHistory
	for _, row := range f.rows {
		if *row.Timestamp >= since && *row.Timestamp <= until {
			out = append(out, row)
		}
	}
	return out
}

func (f *fakeHistory) newest(since, until int64, n int) []ccxt.FundingRateHistory {
	got := f.between(since, until)
	return got[max(0, len(got)-n):]
}

func (f *fakeHistory) oldest(since, until int64, n int) []ccxt.FundingRateHistory {
	got := f.between(since, until)
	return got[:min(n, len(got))]
}

// settlements of each symbol, every hour from historyBase.
func hourly(n int, symbols ...string) []ccxt.FundingRateHistory {
	var rows []ccxt.FundingRateHistory
	for i := range n {
		for _, s := range symbols {
			rows = append(rows, bybitRow(s, historyBase+int64(i)*3_600_000, "0.0001"))
		}
	}
	return rows
}

func mapped(t *testing.T, rows []ccxt.FundingRateHistory, w HistoryWindow) []string {
	t.Helper()
	got, err := MapFundingHistory(rows, "bybit", w)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range got {
		out = append(out, fmt.Sprintf("%s@%d", s.Symbol, (s.SettledAt.UnixMilli()-historyBase)/3_600_000))
	}
	return out
}

func TestReadNewestFirstReadsTheWholeWindow(t *testing.T) {
	all := hourly(12, "A/USDT:USDT")
	// The window leaves out the first and the last settlement.
	w := window(historyBase+3_600_000, historyBase+10*3_600_000+999)
	want := mapped(t, all, w)
	if len(want) != 10 {
		t.Fatalf("the window holds %d settlements, want 10", len(want))
	}

	// 5 and 10 end on a full page, so one more is asked for.
	for size, pages := range map[int]int{2: 6, 3: 4, 5: 3, 10: 1, 100: 1} {
		f := &fakeHistory{rows: all}
		rows, err := ReadNewestFirst(context.Background(), w, size, func(until int64) ([]ccxt.FundingRateHistory, error) {
			return f.newest(w.SinceMs, until, size), nil
		})
		if err != nil {
			t.Fatalf("page size %d: %v", size, err)
		}
		if got := mapped(t, rows, w); !slices.Equal(got, want) {
			t.Errorf("page size %d: got %v, want %v", size, got, want)
		}
		// A page that reaches since needs no further one.
		if f.pages > pages {
			t.Errorf("page size %d: %d pages, want at most %d", size, f.pages, pages)
		}
	}
}

// A venue that stops honouring the end of the window answers with the newest
// rows every time.
func TestReadNewestFirstDoesNotLoop(t *testing.T) {
	f := &fakeHistory{rows: hourly(12, "A/USDT:USDT")}
	w := window(historyBase, historyBase+11*3_600_000+999)
	_, err := ReadNewestFirst(context.Background(), w, 3, func(int64) ([]ccxt.FundingRateHistory, error) {
		return f.newest(w.SinceMs, w.UntilMs, 3), nil
	})
	if err == nil {
		t.Fatal("a venue that ignores the end of the window was accepted")
	}
}

// A settlement paid between two requests moves every row along by one, so the
// next page begins with the row the one before ended with.
func TestReadNumberedPagesTakesARowReadTwice(t *testing.T) {
	all := hourly(12, "A/USDT:USDT")
	w := window(historyBase, historyBase+11*3_600_000+999)
	var order PageOrder
	rows, err := ReadNumberedPages(context.Background(), w, &order, func(pageNo int) ([]ccxt.FundingRateHistory, error) {
		// Pages of 5, newest first: before page 2 the newest row is one later.
		newest := slices.Clone(all[:11])
		if pageNo > 1 {
			newest = slices.Clone(all)
		}
		slices.Reverse(newest)
		from := min((pageNo-1)*5, len(newest))
		return newest[from:min(from+5, len(newest))], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The row paid meanwhile is for the next read; the others are all there, once.
	if got, want := mapped(t, rows, w), mapped(t, all[:11], w); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestReadNumberedPagesStopsOnErrorAndCancel(t *testing.T) {
	w := window(historyBase, historyBase+999)
	failed := errors.New("venue down")
	page := func(int) ([]ccxt.FundingRateHistory, error) { return nil, failed }
	if _, err := ReadNumberedPages(context.Background(), w, &PageOrder{}, page); !errors.Is(err, failed) {
		t.Errorf("error = %v, want the page's", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadNumberedPages(cancelled, w, &PageOrder{}, page); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// Rows of several contracts share a time, and a page can end among them.
func TestReadOldestFirstReadsTheWholeWindow(t *testing.T) {
	all := hourly(6, "A/USDT:USDT", "B/USDT:USDT", "C/USDT:USDT")
	w := window(historyBase, historyBase+5*3_600_000+999)
	want := mapped(t, all, w)
	if len(want) != 18 {
		t.Fatalf("the window holds %d settlements, want 18", len(want))
	}

	for _, size := range []int{4, 5, 6, 7, 18, 100} {
		f := &fakeHistory{rows: all}
		rows, err := ReadOldestFirst(context.Background(), w, size, func(since int64) ([]ccxt.FundingRateHistory, error) {
			return f.oldest(since, w.UntilMs, size), nil
		}, noInstant(t))
		if err != nil {
			t.Fatalf("page size %d: %v", size, err)
		}
		if got := mapped(t, rows, w); !slices.Equal(got, want) {
			t.Errorf("page size %d: got %v, want %v", size, got, want)
		}
	}
}

// noInstant is for reads in which no time fills a page.
func noInstant(t *testing.T) func(int64, []ccxt.FundingRateHistory) ([]ccxt.FundingRateHistory, error) {
	return func(at int64, _ []ccxt.FundingRateHistory) ([]ccxt.FundingRateHistory, error) {
		t.Errorf("the rows of %d were asked for", at)
		return nil, errors.New("not expected")
	}
}

// A time whose rows fill a page is asked for whole, and reading goes on after it.
func TestReadOldestFirstGetsPastATimeThatFillsAPage(t *testing.T) {
	all := hourly(4, "A/USDT:USDT", "B/USDT:USDT", "C/USDT:USDT")
	// The window ends on the last time, which fills a page too.
	w := window(historyBase, historyBase+3*3_600_000)
	want := mapped(t, all, w)
	if len(want) != 12 {
		t.Fatalf("the window holds %d settlements, want 12", len(want))
	}

	for _, size := range []int{1, 2, 3} {
		f := &fakeHistory{rows: all}
		var asked []int64
		rows, err := ReadOldestFirst(context.Background(), w, size, func(since int64) ([]ccxt.FundingRateHistory, error) {
			return f.oldest(since, w.UntilMs, size), nil
		}, func(at int64, page []ccxt.FundingRateHistory) ([]ccxt.FundingRateHistory, error) {
			if len(page) != size || *page[0].Timestamp != at {
				t.Errorf("page size %d: asked for %d with a page of %d rows from %d", size, at, len(page), *page[0].Timestamp)
			}
			asked = append(asked, (at-historyBase)/3_600_000)
			return f.between(at, at), nil
		})
		if err != nil {
			t.Fatalf("page size %d: %v", size, err)
		}
		if got := mapped(t, rows, w); !slices.Equal(got, want) {
			t.Errorf("page size %d: got %v, want %v", size, got, want)
		}
		if !slices.Equal(asked, []int64{0, 1, 2, 3}) {
			t.Errorf("page size %d: asked for the times %v, want each once", size, asked)
		}
	}
}

// Without the whole time there is nothing to go on from: rows would be lost.
func TestReadOldestFirstFailsWhenATimeCannotBeReadWhole(t *testing.T) {
	f := &fakeHistory{rows: hourly(3, "A/USDT:USDT", "B/USDT:USDT", "C/USDT:USDT")}
	w := window(historyBase, historyBase+2*3_600_000+999)
	partial := errors.New("some rows may be missing")
	rows, err := ReadOldestFirst(context.Background(), w, 3, func(since int64) ([]ccxt.FundingRateHistory, error) {
		return f.oldest(since, w.UntilMs, 3), nil
	}, func(int64, []ccxt.FundingRateHistory) ([]ccxt.FundingRateHistory, error) {
		return nil, partial
	})
	if !errors.Is(err, partial) || rows != nil {
		t.Errorf("rows = %d, error = %v, want none and the instant's error", len(rows), err)
	}
}

// A venue that stops honouring the start of the window answers with the oldest
// rows every time.
func TestReadOldestFirstDoesNotLoop(t *testing.T) {
	f := &fakeHistory{rows: hourly(12, "A/USDT:USDT")}
	w := window(historyBase, historyBase+11*3_600_000+999)
	_, err := ReadOldestFirst(context.Background(), w, 3, func(int64) ([]ccxt.FundingRateHistory, error) {
		return f.oldest(w.SinceMs, w.UntilMs, 3), nil
	}, noInstant(t))
	if err == nil {
		t.Fatal("a venue that ignores the start of the window was accepted")
	}
}

func TestPagingStopsOnErrorAndCancel(t *testing.T) {
	w := window(historyBase, historyBase+999)
	failed := errors.New("venue down")
	page := func(int64) ([]ccxt.FundingRateHistory, error) { return nil, failed }
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	oldestFirst := func(ctx context.Context, w HistoryWindow, size int,
		page func(int64) ([]ccxt.FundingRateHistory, error),
	) ([]ccxt.FundingRateHistory, error) {
		return ReadOldestFirst(ctx, w, size, page, noInstant(t))
	}
	for name, read := range map[string]func(context.Context, HistoryWindow, int, func(int64) ([]ccxt.FundingRateHistory, error)) ([]ccxt.FundingRateHistory, error){
		"newest first": ReadNewestFirst, "oldest first": oldestFirst,
	} {
		if _, err := read(context.Background(), w, 10, page); !errors.Is(err, failed) {
			t.Errorf("%s: error = %v, want the page's", name, err)
		}
		if _, err := read(cancelled, w, 10, page); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: error = %v, want context.Canceled", name, err)
		}
	}
}

func TestMapFundingHistoryReadsEachVenuesPaidRate(t *testing.T) {
	w := window(historyBase, historyBase+999)
	for venue, info := range map[string]map[string]any{
		"aster":    {"fundingRate": "0.00012345"},
		"binance":  {"fundingRate": "0.00012345", "rateType": "Regular"},
		"bitget":   {"fundingRate": "0.00012345"},
		"bybit":    {"fundingRate": "0.00012345"},
		"gate":     {"r": "0.00012345"},
		"htx":      {"funding_rate": "0.00012345", "funding_fee_type": "normal"},
		"kucoin":   {"fundingRate": "1.2345E-4"},
		"whitebit": {"fundingRate": "0.00012345", "rateCalculatedTime": "1797840000"},
		// OKX states the rate it announced and the rate it paid.
		"okx": {"fundingRate": "0.00099", "realizedRate": "0.00012345"},
	} {
		got, err := MapFundingHistory([]ccxt.FundingRateHistory{historyRow("BTC/USDT:USDT", historyBase, info)}, venue, w)
		if err != nil {
			t.Fatalf("%s: %v", venue, err)
		}
		if len(got) != 1 || got[0].Rate.String() != "0.00012345" || got[0].ExchangeID != venue ||
			got[0].Symbol != "BTC/USDT:USDT" || !got[0].SettledAt.Equal(time.UnixMilli(historyBase)) {
			t.Errorf("%s: got %+v", venue, got)
		}
		if !HasFundingHistory(venue) {
			t.Errorf("HasFundingHistory(%q) = false", venue)
		}
	}
}

// Binance's times carry milliseconds, which differ between two reads of one
// settlement in nothing but the venue's own clock.
// KuCoin sends its rates as JSON numbers, which CCXT keeps in three forms
// (checked against CCXT 4.5.92 on 2026-12-18). Each must read as the venue
// wrote it.
func TestMapFundingHistoryReadsARateInEveryFormCCXTKeeps(t *testing.T) {
	w := window(historyBase, historyBase+999)
	for _, tt := range []struct {
		stated any
		want   string
	}{
		{"9.3E-5", "0.000093"},
		{"-1.0E-4", "-0.0001"},
		{float64(0.0012), "0.0012"},
		{float64(-0.003), "-0.003"},
		{int64(0), "0"},
	} {
		got, err := MapFundingHistory([]ccxt.FundingRateHistory{historyRow("BTC/USDT:USDT", historyBase, map[string]any{"fundingRate": tt.stated})}, "kucoin", w)
		if err != nil {
			t.Errorf("%#v: %v", tt.stated, err)
			continue
		}
		if len(got) != 1 || got[0].Rate.String() != tt.want {
			t.Errorf("%#v: got %+v, want %s", tt.stated, got, tt.want)
		}
	}
	for _, bad := range []any{nil, "", "n/a", true} {
		if _, err := MapFundingHistory([]ccxt.FundingRateHistory{historyRow("BTC/USDT:USDT", historyBase, map[string]any{"fundingRate": bad})}, "kucoin", w); err == nil {
			t.Errorf("%#v: no error, want one: a row that states no rate is not nothing paid", bad)
		}
	}
}

func TestMapFundingHistoryOrdersAndDeduplicates(t *testing.T) {
	const eth, btc = "ETH/USDT:USDT", "BTC/USDT:USDT"
	regular := func(symbol string, at int64, rate string) ccxt.FundingRateHistory {
		return historyRow(symbol, at, map[string]any{"fundingRate": rate, "rateType": "Regular"})
	}
	special := func(symbol string, at int64, rate string) ccxt.FundingRateHistory {
		return historyRow(symbol, at, map[string]any{"fundingRate": rate, "rateType": "Special"})
	}
	rows := []ccxt.FundingRateHistory{
		regular(eth, historyBase+3_600_002, "0.0002"),
		regular(btc, historyBase+3_600_000, "0.0003"),
		regular(eth, historyBase+13, "0.0001"),
		regular(eth, historyBase+13, "0.0001"), // the same row from the page before
		regular(btc, historyBase+7, "-0.0001"),
		// Binance's extra payment for a dividend, at the second of the regular
		// one, adds to it. One a second later is its own settlement.
		special(btc, historyBase+500, "-0.0007"),
		special(btc, historyBase+1001, "-0.0009"),
		regular(eth, historyBase-1, "1"),         // before the window
		regular(eth, historyBase+7_200_000, "1"), // after it
	}

	got, err := MapFundingHistory(rows, "binance", window(historyBase, historyBase+3_600_999))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, s := range got {
		if s.SettledAt.Nanosecond() != 0 || s.SettledAt.Location() != time.UTC {
			t.Errorf("settled_at %s is not a whole second in UTC", s.SettledAt)
		}
		lines = append(lines, fmt.Sprintf("%d %s %s", s.SettledAt.Unix()-historyBase/1000, s.Symbol, s.Rate))
	}
	want := []string{
		"0 " + btc + " -0.0008",
		"0 " + eth + " 0.0001",
		"1 " + btc + " -0.0009",
		"3600 " + btc + " 0.0003",
		"3600 " + eth + " 0.0002",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestMapFundingHistoryRefusesWhatItCannotRead(t *testing.T) {
	w := window(historyBase, historyBase+999)
	symbol, empty, at := "BTC/USDT:USDT", "", historyBase
	info := map[string]any{"fundingRate": "0.0001"}

	for name, row := range map[string]ccxt.FundingRateHistory{
		"no rate":           historyRow(symbol, at, map[string]any{}),
		"empty rate":        historyRow(symbol, at, map[string]any{"fundingRate": ""}),
		"rate not a number": historyRow(symbol, at, map[string]any{"fundingRate": "n/a"}),
		"no time":           {Symbol: &symbol, Info: info},
		"no symbol":         {Symbol: &empty, Timestamp: &at, Info: info},
	} {
		if _, err := MapFundingHistory([]ccxt.FundingRateHistory{row}, "bybit", w); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// OKX's announced rate does not stand in for the paid one.
	row := historyRow(symbol, at, info)
	if _, err := MapFundingHistory([]ccxt.FundingRateHistory{row}, "okx", w); err == nil {
		t.Error("okx: a row without realizedRate was accepted")
	}
	if _, err := MapFundingHistory(nil, "nosuch", w); err == nil || HasFundingHistory("nosuch") {
		t.Error("a venue with no mapping was accepted")
	}
}

func TestMapFundingHistoryOfNothingIsEmptyNotNil(t *testing.T) {
	got, err := MapFundingHistory(nil, "bybit", window(historyBase, historyBase+999))
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("got %#v, %v, want an empty slice", got, err)
	}
}
