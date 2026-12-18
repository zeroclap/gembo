package kucoin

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

// The fake venue holds 250 settlements and answers as KuCoin does: the newest
// 100 rows of the range, newest first, with times in milliseconds, whatever
// limit is asked for.
func TestFundingSettlementsPagesThroughTheWindow(t *testing.T) {
	const route = "GET api-futures.kucoin.com/api/v1/contract/funding-rates"
	start := time.Unix(1_796_688_000, 0).UTC()
	var held []int64 // oldest first, in milliseconds
	for i := range 250 {
		held = append(held, start.Add(time.Duration(i)*8*time.Hour).UnixMilli())
	}

	v := privatetest.New(t)
	contracts := privatetest.Encode(t, map[string]any{
		"code": "200000",
		"data": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	})
	v.Reply("GET api-futures.kucoin.com/api/v1/contracts/active", 200, contracts)
	v.Handle(route, func(r privatetest.Request) (int, string) {
		from, _ := strconv.ParseInt(r.Query.Get("from"), 10, 64)
		to, _ := strconv.ParseInt(r.Query.Get("to"), 10, 64)
		page := []string{}
		for _, at := range slices.Backward(held) {
			if at >= from && at <= to && len(page) < historyPage {
				// As KuCoin writes it: 0.0001 is 1.0E-4.
				page = append(page, fmt.Sprintf(`{"symbol":%q,"fundingRate":1.0E-4,"timepoint":%d}`, r.Query.Get("symbol"), at))
			}
		}
		return 200, `{"code":"200000","data":[` + strings.Join(page, ",") + `]}`
	})

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	// The history instance is built on the first read.
	c.configure = func(api *ccxtpro.Kucoinfutures) { v.Install(api) }
	until := time.UnixMilli(held[len(held)-1]).UTC()

	got, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", start, until)
	if err != nil {
		t.Fatal(err)
	}
	var at []int64
	for _, s := range got {
		at = append(at, s.SettledAt.UnixMilli())
		if s.Rate.String() != "0.0001" || s.Symbol != "BTC/USDT:USDT" || s.ExchangeID != "kucoin" {
			t.Errorf("settlement %+v", s)
		}
	}
	if !slices.Equal(at, held) {
		t.Errorf("settled at %d times from %v to %v, want %d", len(at), at[0], at[len(at)-1], len(held))
	}

	sent := v.Sent(route)
	if len(sent) != 3 {
		t.Errorf("%d requests, want 3 pages of up to 100", len(sent))
	}
	first := sent[0].Query
	for key, want := range map[string]string{
		"symbol": "XBTUSDTM",
		"from":   strconv.FormatInt(start.UnixMilli(), 10),
		"to":     strconv.FormatInt(until.UnixMilli()+999, 10),
	} {
		if first.Get(key) != want {
			t.Errorf("first request: %s = %q, want %q", key, first.Get(key), want)
		}
	}
}
