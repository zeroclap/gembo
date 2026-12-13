package binance

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const historyRoute = "GET fapi.binance.com/fapi/v1/fundingRate"

var historyStart = time.Unix(1_796_688_000, 0).UTC()

// historyClient is a client of a fake venue holding settlements of BTC, ETH and
// a contract that is not in the market list, at the same times.
func historyClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	return historyClientOf(t, false, "BTCUSDT", "ETHUSDT", "NEWUSDT")
}

// historyClientOf is a client of a fake venue holding a settlement of each
// contract, given in Binance's order, at four times, their times a few
// milliseconds late. It answers as Binance does: the oldest rows of the range,
// oldest first, and the newest of them where no start is given. With
// oldestOnly it gives the oldest rows then too.
func historyClientOf(t *testing.T, oldestOnly bool, contracts ...string) (*Client, *privatetest.Venue) {
	t.Helper()
	type row struct {
		Symbol string `json:"symbol"`
		Time   int64  `json:"fundingTime"`
		Rate   string `json:"fundingRate"`
		Type   string `json:"rateType"`
	}
	var held []row
	for i := range 4 {
		at := historyStart.Add(time.Duration(i)*8*time.Hour).UnixMilli() + int64(i)
		for _, contract := range contracts {
			held = append(held, row{contract, at, "0.0001", "Regular"})
		}
	}

	v := privatetest.New(t)
	v.Reply("GET fapi.binance.com/fapi/v1/exchangeInfo", 200, privatetest.Encode(t, map[string]any{
		"timezone": "UTC", "serverTime": 1700000000000,
		"symbols": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	}))
	v.Handle(historyRoute, func(r privatetest.Request) (int, string) {
		from, _ := strconv.ParseInt(r.Query.Get("startTime"), 10, 64)
		to, _ := strconv.ParseInt(r.Query.Get("endTime"), 10, 64)
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		page := []row{}
		for _, h := range held {
			one := r.Query.Get("symbol")
			if h.Time >= from && h.Time <= to && (one == "" || one == h.Symbol) {
				page = append(page, h)
			}
		}
		if !r.Query.Has("startTime") && !oldestOnly {
			return 200, privatetest.Encode(t, page[max(0, len(page)-limit):])
		}
		return 200, privatetest.Encode(t, page[:min(limit, len(page))])
	})

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	v.Install(c.api)
	// The history instance is built on the first read.
	c.configure = func(api *ccxtpro.Binance) { v.Install(api) }
	c.historyPage = 3
	return c, v
}

func TestFundingSettlementsPagesThroughTheWindow(t *testing.T) {
	c, v := historyClient(t)
	until := historyStart.Add(24 * time.Hour)

	got, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", historyStart, until)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, s := range got {
		lines = append(lines, fmt.Sprintf("%s %s %s", s.Symbol, s.SettledAt.Sub(historyStart), s.Rate))
	}
	want := []string{
		"BTC/USDT:USDT 0s 0.0001", "BTC/USDT:USDT 8h0m0s 0.0001",
		"BTC/USDT:USDT 16h0m0s 0.0001", "BTC/USDT:USDT 24h0m0s 0.0001",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("got %v, want %v", lines, want)
	}

	first := v.Sent(historyRoute)[0].Query
	for key, want := range map[string]string{
		"symbol": "BTCUSDT", "limit": "3",
		"startTime": strconv.FormatInt(historyStart.UnixMilli(), 10),
		"endTime":   strconv.FormatInt(until.UnixMilli()+999, 10),
	} {
		if first.Get(key) != want {
			t.Errorf("first request: %s = %q, want %q", key, first.Get(key), want)
		}
	}
}

// Without a symbol Binance answers for every contract. Three rows share each
// time, so a page of 4 ends among the rows of one; a contract the adapter does
// not know is left out.
func TestAllFundingSettlements(t *testing.T) {
	c, v := historyClient(t)
	c.historyPage = 4

	got, err := c.AllFundingSettlements(context.Background(), historyStart, historyStart.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for i, s := range got {
		count[s.Symbol]++
		if i > 0 && s.SettledAt.Before(got[i-1].SettledAt) {
			t.Errorf("settlements out of order at %d", i)
		}
	}
	if len(got) != 8 || count["BTC/USDT:USDT"] != 4 || count["ETH/USDT:USDT"] != 4 {
		t.Errorf("got %d settlements, %v, want 4 each of BTC and ETH", len(got), count)
	}
	for _, r := range v.Sent(historyRoute) {
		if r.Query.Has("symbol") {
			t.Errorf("a request for every contract named one: %v", r.Query)
		}
	}
}

// A time with a page of rows or more cannot be got past by a later start. It is
// read from both ends: ETH is past the oldest page here, and BTC short of the
// newest.
func TestAllFundingSettlementsPastATimeThatFillsAPage(t *testing.T) {
	c, v := historyClientOf(t, false, "AAAUSDT", "BTCUSDT", "CCCUSDT", "DDDUSDT", "ETHUSDT")
	c.historyPage = 4

	got, err := c.AllFundingSettlements(context.Background(), historyStart, historyStart.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, s := range got {
		count[s.Symbol]++
	}
	if len(got) != 8 || count["BTC/USDT:USDT"] != 4 || count["ETH/USDT:USDT"] != 4 {
		t.Errorf("got %d settlements, %v, want 4 each of BTC and ETH", len(got), count)
	}

	var fromTheEnd []string
	for _, r := range v.Sent(historyRoute) {
		if !r.Query.Has("startTime") {
			fromTheEnd = append(fromTheEnd, r.Query.Get("endTime")+" limit "+r.Query.Get("limit"))
		}
	}
	var want []string
	for i := range 4 {
		at := historyStart.Add(time.Duration(i)*8*time.Hour).UnixMilli() + int64(i)
		want = append(want, strconv.FormatInt(at, 10)+" limit 3")
	}
	if !slices.Equal(fromTheEnd, want) {
		t.Errorf("requests with no start = %v, want %v", fromTheEnd, want)
	}
}

// When the two ends of a time do not meet, or Binance stops answering with the
// newest rows where no start is given, the read fails: a partial one would be
// stored as the other contracts having paid nothing.
func TestAllFundingSettlementsFailsOnATimeItCannotReadWhole(t *testing.T) {
	five := []string{"AAAUSDT", "BTCUSDT", "CCCUSDT", "DDDUSDT", "ETHUSDT"}
	for name, tc := range map[string]struct {
		page       int
		oldestOnly bool
	}{
		"more rows than two pages hold": {page: 3},
		"the oldest rows both times":    {page: 4, oldestOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := historyClientOf(t, tc.oldestOnly, five...)
			c.historyPage = tc.page
			got, err := c.AllFundingSettlements(context.Background(), historyStart, historyStart.Add(24*time.Hour))
			if err == nil || !strings.Contains(err.Error(), "so some may be in neither") || got != nil {
				t.Errorf("%d settlements, error = %v, want none and the reason", len(got), err)
			}
		})
	}
}
