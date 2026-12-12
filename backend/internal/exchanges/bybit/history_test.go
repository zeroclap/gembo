package bybit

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

// The fake venue holds 7 settlements and answers as Bybit does: the newest rows
// of the range, newest first.
func TestFundingSettlementsPagesThroughTheWindow(t *testing.T) {
	const route = "GET api.bybit.com/v5/market/funding/history"
	start := time.Unix(1_796_688_000, 0).UTC()
	var held []int64 // oldest first, in milliseconds
	for i := range 7 {
		held = append(held, start.Add(time.Duration(i)*8*time.Hour).UnixMilli())
	}

	v := privatetest.New(t)
	v.Reply("GET api.bybit.com/v5/market/instruments-info", 200, privatetest.Encode(t, map[string]any{
		"retCode": 0, "retMsg": "OK", "time": 1700000000000,
		"result": map[string]any{
			"category": "linear", "nextPageCursor": "",
			"list": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
		},
	}))
	v.Handle(route, func(r privatetest.Request) (int, string) {
		from, _ := strconv.ParseInt(r.Query.Get("startTime"), 10, 64)
		to, _ := strconv.ParseInt(r.Query.Get("endTime"), 10, 64)
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		list := []any{}
		for _, at := range slices.Backward(held) {
			if at >= from && at <= to && len(list) < limit {
				list = append(list, map[string]any{
					"symbol": "BTCUSDT", "fundingRate": "0.0001",
					"fundingRateTimestamp": strconv.FormatInt(at, 10),
				})
			}
		}
		return 200, privatetest.Encode(t, map[string]any{
			"retCode": 0, "retMsg": "OK", "time": 1700000000000,
			"result": map[string]any{"category": "linear", "list": list},
		})
	})

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	v.Install(c.api)
	// The history instance is built on the first read.
	c.configure = func(api *ccxtpro.Bybit) { v.Install(api) }
	c.historyPage = 3
	until := time.UnixMilli(held[len(held)-1]).UTC()

	got, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", start, until)
	if err != nil {
		t.Fatal(err)
	}
	var at []int64
	for _, s := range got {
		at = append(at, s.SettledAt.UnixMilli())
		if s.Rate.String() != "0.0001" || s.Symbol != "BTC/USDT:USDT" || s.ExchangeID != "bybit" {
			t.Errorf("settlement %+v", s)
		}
	}
	if !slices.Equal(at, held) {
		t.Errorf("settled at %v, want %v", at, held)
	}

	sent := v.Sent(route)
	if len(sent) != 3 {
		t.Fatalf("%d pages asked for, want 3", len(sent))
	}
	first := sent[0].Query
	for key, want := range map[string]string{
		"category": "linear", "symbol": "BTCUSDT", "limit": "3",
		"startTime": strconv.FormatInt(start.UnixMilli(), 10),
		"endTime":   strconv.FormatInt(until.UnixMilli()+999, 10),
	} {
		if first.Get(key) != want {
			t.Errorf("first request: %s = %q, want %q", key, first.Get(key), want)
		}
	}
}
