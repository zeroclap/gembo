package whitebit

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	ccxtpro "github.com/ccxt/ccxt/go/v4/pro"

	"github.com/zeroclap/gembo/internal/exchanges/base/privatetest"
)

const historyRoute = "GET whitebit.com/api/v4/public/funding-history/BTC_PERP"

var historyStart = time.Unix(1_796_688_000, 0).UTC()

// historyClient is a client of a fake venue holding seven settlements of BTC, 8 h
// apart. It answers as WhiteBIT does: the rows from startDate through endDate, in
// seconds, newest first, and at most limit of them, the newest ones; it
// ignores until_timestamp.
func historyClient(t *testing.T) (*Client, *privatetest.Venue) {
	t.Helper()
	type row struct {
		Time   string `json:"fundingTime"`
		Rate   string `json:"fundingRate"`
		Market string `json:"market"`
	}
	var held []row
	for i := range 7 {
		at := historyStart.Add(time.Duration(i) * 8 * time.Hour).Unix()
		held = append(held, row{strconv.FormatInt(at, 10), "0.0000" + strconv.Itoa(i+1), "BTC_PERP"})
	}

	v := venue(t, listed("BTC_PERP", nil))
	v.Handle(historyRoute, func(r privatetest.Request) (int, string) {
		from, _ := strconv.ParseInt(r.Query.Get("startDate"), 10, 64)
		to := int64(1) << 62
		if r.Query.Has("endDate") {
			to, _ = strconv.ParseInt(r.Query.Get("endDate"), 10, 64)
		}
		limit, _ := strconv.Atoi(r.Query.Get("limit"))
		var page []row
		for _, h := range held {
			if at, _ := strconv.ParseInt(h.Time, 10, 64); at >= from && at <= to {
				page = append(page, h)
			}
		}
		slices.Reverse(page)
		return 200, privatetest.Encode(t, append([]row{}, page[:min(limit, len(page))]...))
	})

	c := New(discardLogger())
	// The history instance is built on the first read.
	c.configure = func(api *ccxtpro.Whitebit) { v.Install(api) }
	c.historyPage = 3
	return c, v
}

// A window holding more than a page is read from its end back, with each end
// sent as endDate in seconds, which until_timestamp would not do.
func TestFundingSettlementsReadsMoreThanOnePage(t *testing.T) {
	c, v := historyClient(t)
	since, until := historyStart, historyStart.Add(49*time.Hour)

	got, err := c.FundingSettlements(context.Background(), btc, since, until)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 {
		t.Fatalf("got %d settlements %v, want the 7 held", len(got), got)
	}
	for i, s := range got {
		if want := historyStart.Add(time.Duration(i) * 8 * time.Hour); !s.SettledAt.Equal(want) {
			t.Errorf("settlement %d at %s, want %s (oldest first)", i, s.SettledAt, want)
		}
		if want := "0.0000" + strconv.Itoa(i+1); s.Rate.String() != want {
			t.Errorf("settlement %d rate %s, want %s", i, s.Rate, want)
		}
		if s.ExchangeID != exchangeID || s.Symbol != btc {
			t.Errorf("settlement %d is %s %s", i, s.ExchangeID, s.Symbol)
		}
	}

	sent := v.Sent(historyRoute)
	if len(sent) != 3 {
		t.Fatalf("%d requests, want 3 pages of at most 3 rows", len(sent))
	}
	at := func(h int) string { return strconv.FormatInt(historyStart.Add(time.Duration(h)*time.Hour).Unix(), 10) }
	wantEnds := []string{at(49), strconv.FormatInt(historyStart.Add(32*time.Hour).Unix()-1, 10), strconv.FormatInt(historyStart.Add(8*time.Hour).Unix()-1, 10)}
	for i, r := range sent {
		q := r.Query
		if q.Get("startDate") != at(0) || q.Get("limit") != "3" || q.Get("endDate") != wantEnds[i] || q.Has("until_timestamp") {
			t.Errorf("request %d = %v, want startDate %s, endDate %s, limit 3", i, q, at(0), wantEnds[i])
		}
	}
}

// An empty window is empty, and a contract the venue does not list is an error
// and never "nothing paid".
func TestFundingSettlementsEdges(t *testing.T) {
	c, _ := historyClient(t)

	none, err := c.FundingSettlements(context.Background(), btc, historyStart.Add(time.Second), historyStart.Add(2*time.Second))
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("an empty window = %#v, %v, want an empty slice", none, err)
	}
	if _, err := c.FundingSettlements(context.Background(), "NOSUCH/USDT:USDT", historyStart, historyStart.Add(time.Hour)); err == nil {
		t.Error("an unlisted contract: no error")
	}
	if _, err := c.FundingSettlements(context.Background(), btc, historyStart.Add(time.Hour), historyStart); err == nil {
		t.Error("a window that ends before it starts: no error")
	}
}

// The venue answers a request it refuses with HTTP 200 and success false, which
// must not read as no settlements.
func TestFundingSettlementsFailsOnARefusedRequest(t *testing.T) {
	c, v := historyClient(t)
	v.Reply(historyRoute, 200, `{"success":false,"message":{"limit":["limit must be less than or equal to 100"]},"params":[]}`)
	if _, err := c.FundingSettlements(context.Background(), btc, historyStart, historyStart.Add(time.Hour)); err == nil {
		t.Error("a refused request: no error")
	}
}
