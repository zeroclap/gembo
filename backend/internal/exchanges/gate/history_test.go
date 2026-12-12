package gate

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

// The fake venue holds 7 settlements and answers as Gate does: the newest rows
// of the range, newest first, with times in seconds.
func TestFundingSettlementsPagesThroughTheWindow(t *testing.T) {
	const route = "GET api.gateio.ws/api/v4/futures/usdt/funding_rate"
	start := time.Unix(1_796_688_000, 0).UTC()
	var held []int64 // oldest first, in seconds
	for i := range 7 {
		held = append(held, start.Add(time.Duration(i)*8*time.Hour).Unix())
	}

	v := privatetest.New(t)
	contracts := privatetest.Encode(t, privatetest.RawMarkets(t, "testdata/fixtures/markets.json"))
	v.Reply("GET api.gateio.ws/api/v4/futures/usdt/contracts", 200, contracts)
	v.Reply("GET api.gateio.ws/api/v4/futures/btc/contracts", 200, `[]`)
	v.Reply("GET api.gateio.ws/api/v4/spot/currencies", 200, `[]`)
	v.Handle(route, func(r privatetest.Request) (int, string) {
		from, _ := strconv.ParseInt(r.Query.Get("from"), 10, 64)
		to, _ := strconv.ParseInt(r.Query.Get("to"), 10, 64)
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		page := []any{}
		for _, at := range slices.Backward(held) {
			if at >= from && at <= to && len(page) < limit {
				page = append(page, map[string]any{"r": "0.0001", "t": at})
			}
		}
		return 200, privatetest.Encode(t, page)
	})

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	v.Install(c.api)
	// The history instance is built on the first read.
	c.configure = func(api *ccxtpro.Gate) { v.Install(api) }
	c.historyPage = 3
	until := time.Unix(held[len(held)-1], 0).UTC()

	got, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", start, until)
	if err != nil {
		t.Fatal(err)
	}
	var at []int64
	for _, s := range got {
		at = append(at, s.SettledAt.Unix())
		if s.Rate.String() != "0.0001" || s.Symbol != "BTC/USDT:USDT" || s.ExchangeID != "gate" {
			t.Errorf("settlement %+v", s)
		}
	}
	if !slices.Equal(at, held) {
		t.Errorf("settled at %v, want %v", at, held)
	}

	first := v.Sent(route)[0].Query
	for key, want := range map[string]string{
		"contract": "BTC_USDT", "limit": "3",
		"from": strconv.FormatInt(start.Unix(), 10),
		"to":   strconv.FormatInt(until.Unix(), 10),
	} {
		if first.Get(key) != want {
			t.Errorf("first request: %s = %q, want %q", key, first.Get(key), want)
		}
	}
}
