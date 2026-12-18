package aster

import (
	"context"
	"strconv"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const historyRoute = "GET fapi.asterdex.com/fapi/v3/fundingRate"

var historyStart = time.Unix(1_796_688_000, 0).UTC()

// recordedVenue is a fake Aster that lists the recorded BTC and ETH markets,
// which CCXT loads through its own parser as in production.
func recordedVenue(t *testing.T) *privatetest.Venue {
	t.Helper()
	v := privatetest.New(t)
	v.Reply("GET sapi.asterdex.com/api/v3/exchangeInfo", 200, `{"symbols":[]}`)
	v.Reply("GET fapi.asterdex.com/fapi/v3/exchangeInfo", 200, privatetest.Encode(t, map[string]any{
		"symbols": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	}))
	return v
}

// historyClient is a client of a fake venue holding four settlements of BTC and
// ETH, 8 h apart, each a millisecond later than the one before (Aster's times
// carry a few ms of lateness). It answers as Aster's documentation says: the
// oldest rows from startTime on, oldest first, at most limit of them, and the
// newest limit rows when no start is given.
func historyClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	type row struct {
		Symbol string `json:"symbol"`
		Time   int64  `json:"fundingTime"`
		Rate   string `json:"fundingRate"`
	}
	held := map[string][]row{}
	for _, contract := range []string{"BTCUSDT", "ETHUSDT"} {
		for i := range 4 {
			at := historyStart.Add(time.Duration(i)*8*time.Hour).UnixMilli() + int64(i)
			held[contract] = append(held[contract], row{contract, at, "0.0001" + strconv.Itoa(i)})
		}
	}

	v := recordedVenue(t)
	v.Handle(historyRoute, func(r privatetest.Request) (int, string) {
		from, _ := strconv.ParseInt(r.Query.Get("startTime"), 10, 64)
		to, _ := strconv.ParseInt(r.Query.Get("endTime"), 10, 64)
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		page := []row{}
		for _, h := range held[r.Query.Get("symbol")] {
			if h.Time >= from && h.Time <= to {
				page = append(page, h)
			}
		}
		if !r.Query.Has("startTime") {
			return 200, privatetest.Encode(t, page[max(0, len(page)-limit):])
		}
		return 200, privatetest.Encode(t, page[:min(limit, len(page))])
	})

	c := New(discardLogger())
	v.Install(c.api)
	// The history instance is built on the first read.
	c.configure = func(api *ccxtpro.Aster) { v.Install(api) }
	c.historyPage = 3
	return c, v
}

// A window holding more than a page is read whole: the page that ends in the
// middle is followed by one that starts at its last time, which holds that row
// again, and the row counts once.
func TestFundingSettlementsReadsMoreThanOnePage(t *testing.T) {
	c, v := historyClient(t)
	since, until := historyStart, historyStart.Add(25*time.Hour)

	got, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", since, until)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d settlements %v, want the 4 held", len(got), got)
	}
	for i, s := range got {
		if want := historyStart.Add(time.Duration(i) * 8 * time.Hour); !s.SettledAt.Equal(want) {
			t.Errorf("settlement %d at %s, want %s (whole seconds, oldest first)", i, s.SettledAt, want)
		}
		if want := "0.0001" + strconv.Itoa(i); s.Rate.String() != want[:0]+decimalOf(want) {
			t.Errorf("settlement %d rate %s, want %s", i, s.Rate, want)
		}
		if s.ExchangeID != exchangeID || s.Symbol != "BTC/USDT:USDT" {
			t.Errorf("settlement %d is %s %s", i, s.ExchangeID, s.Symbol)
		}
	}

	sent := v.Sent(historyRoute)
	if len(sent) != 2 {
		t.Fatalf("%d requests, want 2 pages of at most 3 rows", len(sent))
	}
	first := sent[0].Query
	if first.Get("symbol") != "BTCUSDT" || first.Get("limit") != "3" ||
		first.Get("startTime") != strconv.FormatInt(historyStart.UnixMilli(), 10) ||
		first.Get("endTime") != strconv.FormatInt(until.Unix()*1000+999, 10) {
		t.Errorf("first request = %v, want BTCUSDT, 3 rows, from the start through the end of the last second", first)
	}
}

func decimalOf(s string) string {
	// "0.00010" is the same rate as "0.0001".
	for len(s) > 1 && s[len(s)-1] == '0' {
		s = s[:len(s)-1]
	}
	return s
}

// Only the contract asked for is read, an empty window is empty, and a contract
// the venue does not list is an error and never "nothing paid".
func TestFundingSettlementsOfOneContractAndEdges(t *testing.T) {
	c, _ := historyClient(t)

	eth, err := c.FundingSettlements(context.Background(), "ETH/USDT:USDT", historyStart, historyStart.Add(9*time.Hour))
	if err != nil || len(eth) != 2 || eth[0].Symbol != "ETH/USDT:USDT" {
		t.Errorf("ETH over 9 h = %v, %v, want its 2 settlements", eth, err)
	}

	none, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", historyStart.Add(time.Second), historyStart.Add(2*time.Second))
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("an empty window = %#v, %v, want an empty slice", none, err)
	}

	if _, err := c.FundingSettlements(context.Background(), "NOSUCH/USDT:USDT", historyStart, historyStart.Add(time.Hour)); err == nil {
		t.Error("an unlisted contract: no error")
	}
	if _, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", historyStart.Add(time.Hour), historyStart); err == nil {
		t.Error("a window that ends before it starts: no error")
	}
}

// A venue that stopped honouring the start of the window would send the same
// page for ever; the read ends with an error and not a loop.
func TestFundingSettlementsStopsOnAVenueThatIgnoresTheStart(t *testing.T) {
	c, v := historyClient(t)
	v.Handle(historyRoute, func(r privatetest.Request) (int, string) {
		return 200, `[{"symbol":"BTCUSDT","fundingTime":1796688000001,"fundingRate":"0.0001"},` +
			`{"symbol":"BTCUSDT","fundingTime":1796716800002,"fundingRate":"0.0001"},` +
			`{"symbol":"BTCUSDT","fundingTime":1796745600003,"fundingRate":"0.0001"}]`
	})
	_, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", historyStart.Add(10*time.Hour), historyStart.Add(30*time.Hour))
	if err == nil {
		t.Error("a venue that ignores the start: no error")
	}
}
