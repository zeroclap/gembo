package api

// The lists of opportunities are read a page at a time by a client that wants
// every row (issue #231): the list grows with the square of the venues, and
// would not fit in a reply some day. A page is a fixed order of the pairs, so
// that a row that is stored through the whole read is on one page and only
// one; ranking is the client's, and the unpaged list is still ranked here.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/marketapi"
	redistore "github.com/zeroclap/gembo/internal/store/redis"
)

// pageReply is a reply of a list route, with the cursor of the next page.
type pageReply struct {
	Data []struct {
		Key     string `json:"key"`
		Funding *struct {
			Recommended bool `json:"recommended"`
		} `json:"funding"`
	} `json:"data"`
	Next *string `json:"next"`
}

func (p pageReply) keys() []string {
	out := []string{}
	for _, row := range p.Data {
		out = append(out, row.Key)
	}
	return out
}

func getPage(t *testing.T, h http.Handler, target string) (pageReply, int) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newAuthRequest(http.MethodGet, target, nil))
	var p pageReply
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("%s: %v: %s", target, err, rec.Body.String())
		}
		if p.Data == nil {
			t.Fatalf("%s: data is null, want a list: %s", target, rec.Body.String())
		}
	}
	return p, rec.Code
}

// pagesOf reads a list route by pages of limit rows, and returns the pages.
func pagesOf(t *testing.T, h http.Handler, route string, limit int, extra url.Values) []pageReply {
	t.Helper()
	var pages []pageReply
	after := ""
	for len(pages) <= 100 {
		q := url.Values{"limit": {fmt.Sprint(limit)}}
		for k, v := range extra {
			q[k] = v
		}
		if after != "" {
			q.Set("after", after)
		}
		p, code := getPage(t, h, route+"?"+q.Encode())
		if code != http.StatusOK {
			t.Fatalf("%s?%s: status %d", route, q.Encode(), code)
		}
		if len(p.Data) > limit {
			t.Fatalf("a page of %d rows, limit %d", len(p.Data), limit)
		}
		pages = append(pages, p)
		if p.Next == nil {
			return pages
		}
		if *p.Next == "" {
			t.Fatal("next is empty: it is left out on the last page")
		}
		after = *p.Next
	}
	t.Fatal("no last page")
	return nil
}

func pageStore() *mockStore {
	const (
		btc = "BTC/USDT:USDT"
		eth = "ETH/USDT:USDT"
		sol = "SOL/USDT:USDT"
	)
	return &mockStore{arbitrages: []domain.Arbitrage{
		// Three rows with the same APR, to see what a tie keeps.
		contractFundingOpp(sol, "gate", "okx", "10", "9", "0.01", time.Second),
		contractFundingOpp(btc, "bybit", "okx", "10", "9", "0.01", time.Second),
		contractFundingOpp(eth, "bybit", "okx", "10", "9", "0.01", time.Second),
		contractFundingOpp(btc, "gate", "okx", "30", "29", "0.01", time.Second),
		contractFundingOpp(eth, "bybit", "gate", "20", "19", "-0.01", time.Second), // not recommended: the open spread is negative
		contractSpreadOpp(btc, "bybit", "okx", "0.3", "0.1", time.Second),
		contractSpreadOpp(eth, "bybit", "okx", "0.4", "0.2", time.Second),
		contractSpreadOpp(sol, "gate", "okx", "0.3", "0.2", time.Second),
	}}
}

// The order of the pairs, and not of the APR, is the order of the pages; and the
// pages are the whole list, each row once.
func TestOpportunitiesByPagesAreInTheOrderOfThePairs(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), pageStore())
	byPair := []string{
		"funding|BTC/USDT:USDT|bybit|okx",
		"funding|BTC/USDT:USDT|gate|okx",
		"funding|ETH/USDT:USDT|bybit|gate",
		"funding|ETH/USDT:USDT|bybit|okx",
		"funding|SOL/USDT:USDT|gate|okx",
	}
	for limit := 1; limit <= len(byPair)+1; limit++ {
		var got []string
		pages := pagesOf(t, h, "/v1/arbitrage/funding", limit, nil)
		for i, p := range pages {
			got = append(got, p.keys()...)
			if last := i == len(pages)-1; last != (p.Next == nil) {
				t.Errorf("limit %d: page %d of %d has next = %v", limit, i+1, len(pages), p.Next)
			}
		}
		if !slices.Equal(got, byPair) {
			t.Errorf("limit %d: the pages hold %v, want %v", limit, got, byPair)
		}
		if want := (len(byPair) + limit - 1) / limit; len(pages) != want {
			t.Errorf("limit %d: %d pages, want %d", limit, len(pages), want)
		}
	}

	spread := []string{"spread|BTC/USDT:USDT|bybit|okx", "spread|ETH/USDT:USDT|bybit|okx", "spread|SOL/USDT:USDT|gate|okx"}
	var got []string
	for _, p := range pagesOf(t, h, "/v1/arbitrage/spread", 2, nil) {
		got = append(got, p.keys()...)
	}
	if !slices.Equal(got, spread) {
		t.Errorf("spread pages hold %v, want %v", got, spread)
	}
}

// The list that is not read by pages is as it was: every row, ranked, with no
// cursor, and a tie keeps the order of the pairs.
func TestTheUnpagedListIsRankedAndHasNoCursor(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), pageStore())
	for route, want := range map[string][]string{
		"/v1/arbitrage/funding": {
			"funding|BTC/USDT:USDT|gate|okx",   // 30
			"funding|ETH/USDT:USDT|bybit|gate", // 20
			"funding|BTC/USDT:USDT|bybit|okx",  // 10, the three that tie in the order of their pairs
			"funding|ETH/USDT:USDT|bybit|okx",
			"funding|SOL/USDT:USDT|gate|okx",
		},
		"/v1/arbitrage/spread": {"spread|ETH/USDT:USDT|bybit|okx", "spread|SOL/USDT:USDT|gate|okx", "spread|BTC/USDT:USDT|bybit|okx"},
	} {
		p, code := getPage(t, h, route)
		if code != http.StatusOK || !slices.Equal(p.keys(), want) || p.Next != nil {
			t.Errorf("%s: status %d, rows %v, next %v; want %v and no next", route, code, p.keys(), p.Next, want)
		}
	}
}

// A symbol and a limit go together: the pages of one symbol.
func TestOpportunitiesOfOneSymbolByPages(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), pageStore())
	var got []string
	for _, p := range pagesOf(t, h, "/v1/arbitrage/funding", 1, url.Values{"symbol": {"ETH/USDT:USDT"}}) {
		got = append(got, p.keys()...)
	}
	if want := []string{"funding|ETH/USDT:USDT|bybit|gate", "funding|ETH/USDT:USDT|bybit|okx"}; !slices.Equal(got, want) {
		t.Errorf("rows = %v, want %v", got, want)
	}
}

// A page carries the recommendation as the whole list does.
func TestOpportunitiesByPagesAreAnnotated(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), pageStore())
	recommended := map[string]bool{}
	for _, p := range pagesOf(t, h, "/v1/arbitrage/funding", 2, nil) {
		for _, row := range p.Data {
			recommended[row.Key] = row.Funding != nil && row.Funding.Recommended
		}
	}
	if len(recommended) != 5 || recommended["funding|ETH/USDT:USDT|bybit|gate"] || !recommended["funding|BTC/USDT:USDT|gate|okx"] {
		t.Errorf("recommended = %v, want all but the pair whose open spread is negative", recommended)
	}
}

// A request that makes no sense is refused, and nothing is read for it.
func TestOpportunityPageRequestsAreChecked(t *testing.T) {
	h := newTestHandler(newMockPositionStore(), pageStore())
	for name, query := range map[string]string{
		"no rows":                      "limit=0",
		"a negative limit":             "limit=-1",
		"more than a page may hold":    fmt.Sprintf("limit=%d", marketapi.MaxOpportunityPage+1),
		"a limit that is not a number": "limit=many",
		"an empty limit":               "limit=",
		"a fraction":                   "limit=1.5",
		"a cursor without a limit":     "after=BTC%2FUSDT%3AUSDT%7Cfunding%7Cbybit%7Cokx",
		"an empty cursor":              "limit=5&after=",
	} {
		for _, route := range []string{"/v1/arbitrage/funding", "/v1/arbitrage/spread"} {
			t.Run(name+route, func(t *testing.T) {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, newAuthRequest(http.MethodGet, route+"?"+query, nil))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
				}
				if resp := decodeResponse(t, rec); resp.Error == nil || resp.Error.Code != "bad_request" {
					t.Errorf("error %+v, want bad_request", resp.Error)
				}
			})
		}
	}

	// The largest page is allowed.
	if _, code := getPage(t, h, fmt.Sprintf("/v1/arbitrage/funding?limit=%d", marketapi.MaxOpportunityPage)); code != http.StatusOK {
		t.Errorf("a page of %d rows: status %d, want 200", marketapi.MaxOpportunityPage, code)
	}
}

// A page is far smaller than what a client reads of a reply: with the most rows
// a request may ask for, of the size of a live row.
func TestAPageOfTheMostRowsIsSmall(t *testing.T) {
	rows := make([]domain.Arbitrage, 0, marketapi.MaxOpportunityPage+10)
	for i := 0; i < marketapi.MaxOpportunityPage+10; i++ {
		rows = append(rows, contractFundingOpp(fmt.Sprintf("C%05d/USDT:USDT", i), "bybit", "okx", "10", "9", "0.01", time.Second))
	}
	h := newTestHandler(newMockPositionStore(), &mockStore{arbitrages: rows})
	n := replyLength(h, fmt.Sprintf("/v1/arbitrage/funding?limit=%d", marketapi.MaxOpportunityPage))
	if n <= 0 || n > gemboReplyLimit/2 {
		t.Errorf("a page of %d rows is %d bytes, want well under the %d that gembo reads of a reply", marketapi.MaxOpportunityPage, n, gemboReplyLimit)
	}
}

// The real store answers the list routes as the fake that the tests above use
// does: the same rows, in the same order, with the same cursors. A Redis is
// needed, and the test skips where there is none.
func TestOpportunitiesFromRedisAreServedAsFromTheFake(t *testing.T) {
	rc := goredis.NewClient(&goredis.Options{Addr: "localhost:6379", DB: 13})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := rc.Ping(ctx).Err(); err != nil {
		_ = rc.Close()
		t.Skipf("skipping: redis unavailable: %v", err)
	}
	t.Cleanup(func() {
		_ = rc.FlushDB(context.Background()).Err()
		_ = rc.Close()
	})
	if err := rc.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("clear the test database: %v", err)
	}

	fake := pageStore()
	real := redistore.New(rc)
	for _, a := range fake.arbitrages {
		if err := real.SetArbitrage(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	fromFake := newTestHandler(newMockPositionStore(), fake)
	fromRedis := newTestHandler(newMockPositionStore(), &mockStore{})
	fromRedis.store = real

	for _, target := range []string{
		"/v1/arbitrage/funding",
		"/v1/arbitrage/spread",
		"/v1/arbitrage/funding?symbol=ETH%2FUSDT%3AUSDT",
		"/v1/arbitrage/spread?symbol=BTC%2FUSDT%3AUSDT",
		"/v1/arbitrage/funding?symbol=DOGE%2FUSDT%3AUSDT",
	} {
		want, _ := getPage(t, fromFake, target)
		got, _ := getPage(t, fromRedis, target)
		if !slices.Equal(got.keys(), want.keys()) {
			t.Errorf("%s: Redis serves %v, the fake %v", target, got.keys(), want.keys())
		}
	}
	for _, route := range []string{"/v1/arbitrage/funding", "/v1/arbitrage/spread"} {
		for limit := 1; limit <= 3; limit++ {
			want := pagesOf(t, fromFake, route, limit, nil)
			got := pagesOf(t, fromRedis, route, limit, nil)
			if len(got) != len(want) {
				t.Fatalf("%s limit %d: %d pages from Redis, %d from the fake", route, limit, len(got), len(want))
			}
			for i := range got {
				if !slices.Equal(got[i].keys(), want[i].keys()) || (got[i].Next == nil) != (want[i].Next == nil) ||
					(got[i].Next != nil && *got[i].Next != *want[i].Next) {
					t.Errorf("%s limit %d page %d: Redis %v next %v, the fake %v next %v",
						route, limit, i+1, got[i].keys(), got[i].Next, want[i].keys(), want[i].Next)
				}
			}
		}
	}
}
