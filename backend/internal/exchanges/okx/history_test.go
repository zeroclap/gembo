package okx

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

// The fake venue holds 7 settlements and answers as OKX does: newest first, the
// newest rows before "after", but the oldest rows newer than "before" when that
// is the only bound.
func TestFundingSettlementsPagesThroughTheWindow(t *testing.T) {
	const route = "GET www.okx.com/api/v5/public/funding-rate-history"
	start := time.Unix(1_796_688_000, 0).UTC()
	var held []int64 // oldest first, in milliseconds
	for i := range 7 {
		held = append(held, start.Add(time.Duration(i)*8*time.Hour).UnixMilli())
	}

	v := privatetest.New(t)
	v.Reply("GET www.okx.com/api/v5/public/instruments", 200, privatetest.Encode(t, map[string]any{
		"code": "0", "msg": "", "data": privatetest.RawMarkets(t, "testdata/fixtures/markets.json"),
	}))
	v.Handle(route, func(r privatetest.Request) (int, string) {
		before, _ := strconv.ParseInt(r.Query.Get("before"), 10, 64)
		after, err := strconv.ParseInt(r.Query.Get("after"), 10, 64)
		onlyBefore := err != nil
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		var in []int64
		for _, at := range held {
			if at > before && (onlyBefore || at < after) {
				in = append(in, at)
			}
		}
		if len(in) > limit {
			if onlyBefore {
				in = in[:limit]
			} else {
				in = in[len(in)-limit:]
			}
		}
		data := []any{}
		for _, at := range slices.Backward(in) {
			data = append(data, map[string]any{
				"instId": "BTC-USDT-SWAP", "instType": "SWAP",
				"fundingRate": "0.0009", "realizedRate": "0.0001",
				"fundingTime": strconv.FormatInt(at, 10),
			})
		}
		return 200, privatetest.Encode(t, map[string]any{"code": "0", "msg": "", "data": data})
	})

	c := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	v.Install(c.api)
	// The history instance is built on the first read.
	c.configure = func(api *ccxtpro.Okx) { v.Install(api) }
	c.historyPage = 3
	until := time.UnixMilli(held[len(held)-1]).UTC()

	got, err := c.FundingSettlements(context.Background(), "BTC/USDT:USDT", start, until)
	if err != nil {
		t.Fatal(err)
	}
	var at []int64
	for _, s := range got {
		at = append(at, s.SettledAt.UnixMilli())
		// What was paid, not what was announced.
		if s.Rate.String() != "0.0001" || s.Symbol != "BTC/USDT:USDT" || s.ExchangeID != "okx" {
			t.Errorf("settlement %+v", s)
		}
	}
	if !slices.Equal(at, held) {
		t.Errorf("settled at %v, want %v", at, held)
	}

	first := v.Sent(route)[0].Query
	for key, want := range map[string]string{
		"instId": "BTC-USDT-SWAP", "limit": "3",
		"before": strconv.FormatInt(start.UnixMilli()-1, 10),
		"after":  strconv.FormatInt(until.UnixMilli()+1000, 10),
	} {
		if first.Get(key) != want {
			t.Errorf("first request: %s = %q, want %q", key, first.Get(key), want)
		}
	}
}
